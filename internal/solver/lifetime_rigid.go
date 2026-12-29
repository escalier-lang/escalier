package solver

import (
	"fmt"
	"maps"
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// rigidLtCheck is one super signature's lifetime binder waiting for checkRigidLifetimes.
// params are the binder's parameters and fresh the lifetimes skolemizeFuncBinder instantiated
// them with, in the same order. inst is that instantiation, with the binder dropped. site is
// the node the diagnostic points at and mark the lifetime counter at the start of that node's
// inference, both filled in by siteRigidLifetimeChecks.
// mark is -1 while unknown, and the check then judges no relation to a lifetime outside the
// binder.
type rigidLtCheck struct {
	params []*soltype.LifetimeParam
	fresh  []*soltype.LifetimeVar
	inst   *soltype.FuncType
	site   ast.Node
	mark   int
}

// checkRigidLifetimes reports each queued binder whose sub required something of a quantified
// lifetime that the signature's caller cannot be held to. The caller chooses each lifetime,
// so the sub has to work for every choice, and the fresh lifetimes the check instantiated the
// binder with show what it required instead. A relation between two of them, or from one of
// them to a lifetime outside the binder, has to follow from the declared bounds. Any other
// relation is allowed only with a lifetime the sub minted itself, one minted at or after the
// site's mark, since the sub is free to narrow its own lifetimes to the caller's choice. A
// relation to an earlier lifetime, one the sub shares with its surroundings, and a forcing
// to 'static the bounds do not declare are each reported once per site and message. So is a
// borrow at a quantified lifetime that escapesBinder finds outside the signature.
//
// It runs once the enclosing component has solved, when the outlives graph the fresh lifetimes
// sit in is complete, and reads one graph for every check queued. A check with no site, queued
// by a constraint run that committed outside the checker's wrapper, reports nothing. A trial
// under a probe evaluates its own checks before the probe rolls them back, through
// trialUnderProbeSeen.
//
// The check is deferred where a rigid type parameter is not because a type constraint fails
// on the spot, `Skolem <: number` with both sides in hand, while constrainLt only records an
// edge. A violation is a property of the graph's transitive closure. Checking
// `fn (q) { return seed }` against `fn <'a>(q: &'a T) -> &'a T` records
// `seed's lifetime : return var` and `return var : 'a`, each fine alone, and the edge that
// completes such a chain often does not touch 'a and may land later in the component. Judging
// each edge as it is recorded would close the graph on every edge, which is this check run
// once. A lifetime skolem would still have to allow edges to the sub's own inner lifetimes,
// and the violation then surfaces on a later edge from one of those, which is the closure again.
func (c *checker) checkRigidLifetimes() {
	pending := c.ctx.pendingRigidLts
	c.ctx.pendingRigidLts = nil
	if len(pending) == 0 {
		return
	}
	graph := buildLtBoundSet(occOf(rigidLifetimes(pending)))
	type diagnostic struct {
		site ast.Node
		text string
	}
	reported := set.NewSet[diagnostic]()
	for _, p := range pending {
		if p.site == nil {
			continue
		}
		var err SolverError
		if requires, ok := p.violation(graph); ok {
			err = &LifetimeBinderNotSatisfiedError{Name: requires.name, Requires: requires.text, Node: p.site}
		} else if c.ctx.escapesBinder(p, graph) {
			err = &CallbackBorrowEscapeError{Node: p.site}
		} else {
			continue
		}
		d := diagnostic{p.site, err.Message()}
		if reported.Contains(d) {
			continue
		}
		reported.Add(d)
		c.report(err)
	}
}

// escapesBinder reports whether a borrow at one of p's lifetimes reaches a type variable of the
// signature that is not the signature's own. Such a variable is chosen once, for every call of
// the function, so no borrow a single call passes in can be part of it. Passing
// `fn id<A>(x: A) -> A` as `f: fn (x: &T) -> U` binds `U` to a borrow of `x`, which is one.
// graph is the outlives graph seeded from p's lifetimes.
func (c *Context) escapesBinder(p *rigidLtCheck, graph *ltBoundSet) bool {
	col := &varLifetimeCollector{
		ctx:               c,
		lifetimeCollector: lifetimeCollector{out: set.NewSet[*soltype.LifetimeVar]()},
		seen:              set.NewSet[*soltype.TypeVarType](),
	}
	p.inst.Accept(col, soltype.Positive)
	for _, held := range col.order {
		for i, lv := range p.fresh {
			if graph.repOf(held.ID) == graph.repOf(lv.ID) {
				return true
			}
			_, static := p.declaredOutlives(graph, i)
			if !static && graph.implies(lv.ID, held.ID) {
				return true
			}
		}
	}
	return false
}

// varLifetimeCollector is a lifetimeCollector that records only the lifetimes the lower bounds
// of the visited type's variables hold. A borrow of a value type is left out, since reading it
// copies the value.
type varLifetimeCollector struct {
	lifetimeCollector
	ctx  *Context
	seen set.Set[*soltype.TypeVarType]
	// depth counts the variables whose bounds are being visited.
	depth int
}

func (v *varLifetimeCollector) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	if tv, ok := t.(*soltype.TypeVarType); ok {
		if !v.seen.Contains(tv) {
			v.seen.Add(tv)
			v.depth++
			for _, b := range tv.LowerBounds {
				b.Accept(v, soltype.Positive)
			}
			v.depth--
		}
		return soltype.EnterResult{Type: t, SkipChildren: true}
	}
	if v.depth == 0 {
		return soltype.EnterResult{}
	}
	if ref, ok := t.(*soltype.RefType); ok && v.ctx.lowersCopy(ref.Inner, set.NewSet[*soltype.TypeVarType]()) {
		return soltype.EnterResult{Type: t, SkipChildren: true}
	}
	return v.lifetimeCollector.EnterType(t, pol)
}

// lowersCopy reports whether reading a value of type t copies it, taking a type variable as the
// join of its lower bounds. A variable with none does not copy. seen holds the variables being
// read, which ends a cycle of bounds.
func (c *Context) lowersCopy(t soltype.Type, seen set.Set[*soltype.TypeVarType]) bool {
	v, ok := t.(*soltype.TypeVarType)
	if !ok || v.Rigid != nil {
		return c.alwaysCopies(t, 0)
	}
	if seen.Contains(v) {
		return true
	}
	seen.Add(v)
	return len(v.LowerBounds) > 0 && !slices.ContainsFunc(v.LowerBounds, func(b soltype.Type) bool {
		return !c.lowersCopy(b, seen)
	})
}

// label returns how a message names the check's i-th lifetime: its source name, or the
// parameters that borrow at it when the source left it out.
func (p *rigidLtCheck) label(i int) string {
	if !p.params[i].Elided {
		return p.params[i].Name
	}
	for j, param := range p.inst.Params {
		col := &inputLifetimeCollector{}
		param.Type.Accept(col, soltype.Negative)
		if slices.Contains(col.lts, soltype.Lifetime(p.fresh[i])) {
			return "the lifetime of `" + soltype.ParamName(param, j) + "`"
		}
	}
	return "the lifetime of the returned function"
}

// rigidLifetimes returns every fresh lifetime the checks hold, the variables a graph over
// them is seeded from.
func rigidLifetimes(checks []*rigidLtCheck) []*soltype.LifetimeVar {
	var out []*soltype.LifetimeVar
	for _, p := range checks {
		out = append(out, p.fresh...)
	}
	return out
}

// rigidRequirement is what a sub required of one quantified lifetime: the lifetime's source
// name and the requirement in the message's words.
type rigidRequirement struct {
	name string
	text string
}

// violation returns the first requirement the sub put on one of the check's lifetimes that the
// binder does not declare, in parameter order, or ok=false when the sub works for every choice.
// graph is the outlives graph seeded from the check's lifetimes, read by representative so a
// lifetime condensed into a component with a declared bound counts as that bound.
func (p *rigidLtCheck) violation(graph *ltBoundSet) (rigidRequirement, bool) {
	own := set.NewSet[int]()
	for _, lv := range p.fresh {
		own.Add(graph.repOf(lv.ID))
	}
	for i, lv := range p.fresh {
		name := p.label(i)
		declared, declaredStatic := p.declaredOutlives(graph, i)
		if declaredStatic {
			// Every choice of a lifetime declared to outlive 'static is 'static, so nothing
			// the sub requires of it narrows the caller's choice.
			continue
		}
		rep := graph.repOf(lv.ID)
		if graph.static.Contains(rep) {
			return rigidRequirement{name, name + " to be 'static"}, true
		}
		for j, other := range p.fresh {
			if j == i || declared.Contains(graph.repOf(other.ID)) {
				continue
			}
			if graph.implies(lv.ID, other.ID) {
				return rigidRequirement{name, fmt.Sprintf("%s to outlive %s, which the signature does not declare", name, p.label(j))}, true
			}
		}
		if p.mark < 0 {
			continue
		}
		// Sorted so the first violation found, and with it the message, is the same on every run.
		for _, id := range slices.Sorted(maps.Keys(graph.rep)) {
			if id >= p.mark || own.Contains(graph.repOf(id)) {
				continue
			}
			if graph.implies(lv.ID, id) && !declared.Contains(graph.repOf(id)) {
				return rigidRequirement{name, name + " to outlive a lifetime the signature does not quantify"}, true
			}
			if graph.implies(id, lv.ID) {
				return rigidRequirement{name, name + " to be outlived by a lifetime the signature does not quantify"}, true
			}
		}
	}
	return rigidRequirement{}, false
}

// declaredOutlives returns the representatives in graph of the lifetimes the binder declares
// parameter i to outlive, closed through the siblings it names, so `<'a: 'b, 'b: 'c, 'c>`
// puts 'c in 'a's set and `<'b: 'a>` on a method puts the class's 'a in 'b's. static reports
// a declared bound on 'static, which the set does not hold since 'static is no variable. A
// bound naming a sibling is read as that sibling's fresh lifetime, the one the graph holds.
func (p *rigidLtCheck) declaredOutlives(graph *ltBoundSet, i int) (reach set.Set[int], static bool) {
	fresh := map[*soltype.LifetimeVar]*soltype.LifetimeVar{}
	index := map[*soltype.LifetimeVar]int{}
	for j, lp := range p.params {
		fresh[lp.Var] = p.fresh[j]
		index[p.fresh[j]] = j
	}
	asFresh := func(lt soltype.Lifetime) soltype.Lifetime {
		if lv, ok := lt.(*soltype.LifetimeVar); ok {
			if f, sibling := fresh[lv]; sibling {
				return f
			}
		}
		return lt
	}
	reach = set.NewSet[int]()
	seen := set.NewSet[soltype.Lifetime]()
	var work []soltype.Lifetime
	for _, b := range p.params[i].Bounds {
		work = append(work, asFresh(b))
	}
	for len(work) > 0 {
		next := work[len(work)-1]
		work = work[:len(work)-1]
		if seen.Contains(next) {
			continue
		}
		seen.Add(next)
		nv, isVar := next.(*soltype.LifetimeVar)
		if !isVar {
			static = static || next == soltype.Static
			continue
		}
		reach.Add(graph.repOf(nv.ID))
		if j, sibling := index[nv]; sibling {
			for _, b := range p.params[j].Bounds {
				work = append(work, asFresh(b))
			}
		}
	}
	return reach, static
}
