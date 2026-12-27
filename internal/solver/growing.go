package solver

import (
	"fmt"
	"slices"

	"github.com/escalier-lang/escalier/internal/graph"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// A growing alias is one whose own recursion can wrap a type argument again at every step, as
// `type S<T> = {v: T, next: S<{v: T}>}` does. Unfolding `S<number>` reaches `S<{v: number}>` and
// then `S<{v: {v: number}}>`, so a comparison that walks it never meets the same pair twice and the
// seen-set has nothing to close on.
//
// This file decides such a comparison by proving it once for every argument. Take
// `S<number> <: A<number>` for `type A<T> = {v: T, next: A<{v: T}> | null}`:
//
//  1. Replace the arguments with placeholders, one per distinct argument. The goal becomes
//     `S<$0> <: A<$0>`, which reads "for every $0".
//  2. Assume that goal and unfold it once. `v` needs `$0 <: $0`, which holds.
//  3. `next` needs `S<{v: $0}> <: A<{v: $0}> | null`. Its arguments are replaced the same way, so
//     it is again a goal about every $0, and the seen-set closes on it once it repeats.
//
// A placeholder is a skolem, which is a subtype of nothing but itself. A step that succeeds
// therefore succeeds for any type put in the placeholder's place, which is the same reasoning that
// checks the body of a generic function once.
//
// The converse does not hold. `S<5> <: A<number>` becomes `S<$0> <: A<$1>`, which fails even though
// the original might not. A failed proof decides nothing, and the caller goes on to compare the
// types as written.

// provesForEveryArgument reports whether sub <: super holds whatever types its alias arguments are.
// A false result says only that no such proof was found. It attempts a proof only when all of these
// hold:
//
//   - both sides name an alias at their top level, and at least one of those aliases is growing;
//   - the current path is not already unfolding a growing alias;
//   - neither side holds a type variable or a lifetime outside an alias argument.
//
// The proof leaves no bound behind and records nothing in the caller's seen-set.
func (c *Context) provesForEveryArgument(sub, super soltype.Type, mutCtx bool) bool {
	// One attempt per path keeps the cost of a failed proof from being paid at every lap of the
	// walk that follows it.
	if c.generalizing || c.knotting || c.growingUnfolds > 0 || !c.comparesGrowingAliases(sub, super) {
		return false
	}
	seen := newSeenPairs()
	goalSub, goalSuper, ok := c.generalizeGoal(sub, super, seen)
	if !ok {
		return false
	}

	outerCutoffs, queued := c.unwrapCutoffs, len(c.pendingRigidLts)
	p := newProbe(c, c.probe)
	c.probe = p
	c.generalizing = true
	errs := c.constrain(goalSub, goalSuper, seen, mutCtx)
	c.generalizing = false
	// A bound or a queued lifetime check is a condition on the result, and discarding the probe
	// would drop it. Such a proof is not unconditional, so it counts as not found.
	conditional := p.mutatedBounds() || len(p.ltEntries) > 0 || len(c.pendingRigidLts) > queued
	c.probe = p.parent
	p.Discard()
	c.pendingRigidLts = c.pendingRigidLts[:queued]
	c.unwrapCutoffs = outerCutoffs
	return len(errs) == 0 && !conditional
}

// withoutGeneralizing runs f with generalizing cleared and restores it afterwards.
func (c *Context) withoutGeneralizing(f func()) {
	outer := c.generalizing
	c.generalizing = false
	defer func() { c.generalizing = outer }()
	f()
}

// comparesGrowingAliases reports whether both sides name an alias at their top level and at least
// one of those aliases is growing.
func (c *Context) comparesGrowingAliases(sub, super soltype.Type) bool {
	named := func(*soltype.AliasType) bool { return true }
	if !anyTopLevelAlias(sub, named) || !anyTopLevelAlias(super, named) {
		return false
	}
	growing := func(ref *soltype.AliasType) bool { return c.isGrowingAlias(ref.Name) }
	return anyTopLevelAlias(sub, growing) || anyTopLevelAlias(super, growing)
}

// anyTopLevelAlias reports whether pred accepts an alias reference at the top level of t. That is t
// itself when it is a reference, and the references among its members when it is a union or an
// intersection.
func anyTopLevelAlias(t soltype.Type, pred func(*soltype.AliasType) bool) bool {
	var members []soltype.Type
	switch t := t.(type) {
	case *soltype.AliasType:
		return pred(t)
	case *soltype.UnionType:
		members = t.Types
	case *soltype.IntersectionType:
		members = t.Types
	}
	return slices.ContainsFunc(members, func(m soltype.Type) bool { return anyTopLevelAlias(m, pred) })
}

// generalizeGoal replaces every alias argument in sub and super with a placeholder. Structurally
// equal arguments share one, so `S<number>` and `A<number>` become `S<$0>` and `A<$0>`. Placeholders
// are numbered from $0 in the order the arguments are met, so two goals that differ only in their
// arguments give equal results. A side that already has that form comes back unchanged.
//
// It returns ok=false when what is left outside the arguments holds a type variable, a borrow, a
// lifetime argument or a placeholder.
func (c *Context) generalizeGoal(sub, super soltype.Type, seen *seenPairs) (goalSub, goalSuper soltype.Type, ok bool) {
	g := &argGeneralizer{c: c, seen: seen, placeholders: map[soltype.Type]*soltype.SkolemType{}}
	goalSub = sub.Accept(g, soltype.Positive)
	goalSuper = super.Accept(g, soltype.Positive)
	return goalSub, goalSuper, !g.blocked
}

// argGeneralizer is the rewriting visitor behind generalizeGoal. placeholders is keyed by an
// argument's structural representative. blocked is set at a node generalizeGoal declines.
type argGeneralizer struct {
	c            *Context
	seen         *seenPairs
	placeholders map[soltype.Type]*soltype.SkolemType
	blocked      bool
}

func (g *argGeneralizer) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.TypeVarType, *soltype.RefType, *soltype.SkolemType:
		g.blocked = true
		return soltype.EnterResult{SkipChildren: true}
	case *soltype.AliasType:
		if len(t.LifetimeArgs) > 0 {
			g.blocked = true
		}
		if g.blocked || len(t.TypeArgs) == 0 {
			return soltype.EnterResult{SkipChildren: true}
		}
		args := make([]soltype.Type, len(t.TypeArgs))
		changed := false
		for i, arg := range t.TypeArgs {
			args[i] = g.placeholderFor(arg)
			changed = changed || args[i] != arg
		}
		if !changed {
			return soltype.EnterResult{SkipChildren: true}
		}
		return soltype.EnterResult{
			Type:         &soltype.AliasType{Name: t.Name, TypeArgs: args, Defaults: t.Defaults},
			SkipChildren: true,
		}
	}
	return soltype.EnterResult{}
}

func (g *argGeneralizer) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

func (g *argGeneralizer) placeholderFor(arg soltype.Type) soltype.Type {
	rep := g.c.structuralRep(arg, g.seen)
	if s, ok := g.placeholders[rep]; ok {
		return s
	}
	s := g.c.argPlaceholder(len(g.placeholders))
	g.placeholders[rep] = s
	return s
}

// argPlaceholder returns the i-th placeholder generalizeGoal hands out, the same skolem on every
// call. Its name starts with `$` and a digit, which no source name does.
func (c *Context) argPlaceholder(i int) *soltype.SkolemType {
	for len(c.argPlaceholders) <= i {
		c.argPlaceholders = append(c.argPlaceholders, c.freshSkolem(fmt.Sprintf("$%d", len(c.argPlaceholders))))
	}
	return c.argPlaceholders[i]
}

// typeParamSlot names the index-th type parameter of an alias.
type typeParamSlot struct {
	alias string
	index int
}

// isGrowingAlias reports whether unfolding the alias can reach a recursion that wraps a type
// argument at every step. It reads the answer off a graph over the type parameters of every alias
// the body reaches. A reference `R<…, arg, …>` in the body of an alias gives an edge from each
// parameter that arg mentions to the parameter of R that arg fills, and the edge is growing when arg
// is more than that parameter alone. The alias is growing when some cycle holds a growing edge.
//
// The answer errs towards true, since an argument such as `T | null` stops changing after one step.
//
// A reachable alias with no resolved body adds no edges. Its body can only add a cycle once it is
// filled in, so a true answer stands and is memoized, and a false one is asked again next time. An
// unregistered alias also adds no edges, and expandAlias gives it no body to unfold.
func (c *Context) isGrowingAlias(name string) bool {
	if growing, done := c.growingAliases[name]; done {
		return growing
	}
	g := &paramFlow{edges: map[typeParamSlot][]paramEdge{}}
	bodyPending := false
	visited := set.FromSlice([]string{name})
	for pending := []string{name}; len(pending) > 0; {
		alias := pending[0]
		pending = pending[1:]
		def, ok := c.aliasDef(alias)
		if !ok {
			continue
		}
		if def.Body == nil {
			bodyPending = true
			continue
		}
		g.enter(alias, def)
		def.Body.Accept(g, soltype.Positive)
		for _, ref := range g.refs {
			if !visited.Contains(ref) {
				visited.Add(ref)
				pending = append(pending, ref)
			}
		}
	}
	growing := g.hasGrowingCycle()
	if bodyPending && !growing {
		return false
	}
	if c.growingAliases == nil {
		c.growingAliases = map[string]bool{}
	}
	c.growingAliases[name] = growing
	return growing
}

// paramEdge is one edge of the graph isGrowingAlias describes.
type paramEdge struct {
	to      typeParamSlot
	growing bool
}

// paramFlow is the visitor that collects the graph isGrowingAlias describes, one alias body at a
// time. enter names the body about to be walked, and refs holds the aliases that body names.
type paramFlow struct {
	params map[*soltype.TypeVarType]typeParamSlot
	refs   []string
	slots  []typeParamSlot
	edges  map[typeParamSlot][]paramEdge
}

func (g *paramFlow) enter(alias string, def *AliasDef) {
	g.params = map[*soltype.TypeVarType]typeParamSlot{}
	g.refs = nil
	for i, p := range def.TypeParams {
		slot := typeParamSlot{alias: alias, index: i}
		g.params[p.Var] = slot
		g.slots = append(g.slots, slot)
	}
}

func (g *paramFlow) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	ref, ok := t.(*soltype.AliasType)
	if !ok {
		return soltype.EnterResult{}
	}
	g.refs = append(g.refs, ref.Name)
	for i, arg := range ref.TypeArgs {
		for _, v := range typeVarsIn(arg) {
			if from, isParam := g.params[v]; isParam {
				g.edges[from] = append(g.edges[from], paramEdge{
					to:      typeParamSlot{alias: ref.Name, index: i},
					growing: arg != soltype.Type(v),
				})
			}
		}
	}
	return soltype.EnterResult{}
}

func (g *paramFlow) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// hasGrowingCycle reports whether some growing edge starts and ends in one strongly connected
// component, which is when a cycle runs through it.
func (g *paramFlow) hasGrowingCycle() bool {
	successors := func(s typeParamSlot) []typeParamSlot {
		out := make([]typeParamSlot, len(g.edges[s]))
		for i, e := range g.edges[s] {
			out[i] = e.to
		}
		return out
	}
	component := map[typeParamSlot]int{}
	for i, slots := range graph.StronglyConnectedComponents(g.slots, successors) {
		for _, s := range slots {
			component[s] = i
		}
	}
	for from, edges := range g.edges {
		for _, e := range edges {
			if e.growing && component[from] == component[e.to] {
				return true
			}
		}
	}
	return false
}
