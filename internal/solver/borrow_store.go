package solver

import (
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// A call stores one argument's borrow into another when the two share a lifetime and that
// lifetime sits inside the second parameter's referent. In
//
//	declare fn store<'a, 'b>(target: &'b mut {peer: &'a mut B}, item: &'a mut B)
//
// item's 'a reappears at target's peer field, so whatever item borrows must outlive
// target.peer. At `store(&mut a, &mut b)` the call passes the borrow of b to `a.peer`, the
// same place `val a = {peer: &mut b}` puts it.
//
// Sharing a lifetime at both parameters' outermost position is not a store. In
// `fn f<'a>(x: &'a mut B, y: &'a mut B)` neither referent is reachable through the other. So
// the search skips a target's own outer lifetime and looks inside its referent. The source
// side has no such exemption. Any lifetime its type mentions names data the callee holds.
//
// A signature that only reads through the shared lifetime is treated as one that writes,
// since the two are spelled alike. That can record an alias the call never forms. The opposite
// reading would miss an alias the call does form.
//
// A method call stores through its explicit parameters and through its `self` receiver.
// freezeClassBody coalesces each member's signature into the class body, and a lifetime
// written at two borrows survives that pass, so the two sides still share a variable at the
// call site. memberValue strips the receiver off the signature it hands the call, so the
// receiver's own type comes from the side table memberValue fills.
//
// `a.peers.push(&mut b)`, the container case this exists for, needs one more piece: an `Array`
// type with a method surface, which the stdlib ingestion milestone brings. The same call
// against a hand-written class records the store today. Only a class works, since only a class
// body puts its own lifetime parameters in scope for the member signatures that declare the
// store.
type storeEdge struct {
	// `arg` is the position of the argument whose borrow the call stores.
	arg int
	// `target` is the position the borrow is stored into.
	target int
	// `path` is the field path within the target's referent where the borrow lands, so
	// `&'b mut {peer: &'a mut B}` gives [peer]. A store position the walk reaches but
	// cannot name, such as a tuple element or a class type argument, keeps the path of
	// its container.
	path []placeSeg
	// `direct` records that the shared lifetime is the argument's OWN borrow lifetime, so what
	// lands in the target is the argument's referent. `item: &'a mut B` is direct: passing
	// `&mut b` stores b itself. A lifetime nested inside the argument is not: a receiver
	// typed `mut Holder<'a>` shares 'a from inside, so what lands in the target is whatever
	// the receiver holds rather than the receiver. The passEvent a store emits carries it to the
	// dataflow pass.
	direct bool
}

// callStoreEdges returns the store effects fn declares, one per (argument, target, path).
//
// A target must be a mutable borrow. A shared borrow takes no write, and an owned parameter
// is moved into the callee, so the caller cannot read what the callee writes there. A source
// must be a borrow too, since an owned argument is moved, which the move rules check.
//
// self is the receiver of the method being called, or nil for a plain call. A borrowed
// receiver is classified the way a parameter is. As a target it is what a `&mut self` method
// writes an argument into. As a source it is what a method drains, since a signature sharing
// the receiver's lifetime with a `&mut` parameter's referent says the callee may write the
// receiver's data out there. A consuming `self` or `mut self` receiver is moved into the call,
// so it is neither, the same as an owned parameter.
//
// Each side is classified by type kind before any type is walked, so a call over owned
// arguments costs one pass over the parameter list and walks no type at all. Every position
// that is walked is walked once.
//
// A walk that exhausts either allowance saw only part of its type, so a shared lifetime may
// sit past where it stopped. Such a pair takes a store at the whole target rather than
// none, since dropping the edge would drop the alias a borrow written there forms.
func callStoreEdges(ctx *Context, fn *soltype.FuncType, self *soltype.FuncParam) []storeEdge {
	var sources, targets []int
	classify := func(i int, t soltype.Type) {
		ref, isRef := t.(*soltype.RefType)
		if !isRef || ref.Lt == nil {
			return
		}
		sources = append(sources, i)
		if ref.Mut {
			targets = append(targets, i)
		}
	}
	if self != nil {
		classify(selfIndex, self.Type)
	}
	for i, p := range fn.Params {
		classify(i, p.Type)
	}
	if !storeIsPossible(sources, targets) {
		return nil
	}
	sourceLts := map[int][]*soltype.LifetimeVar{}
	sourceTruncated := map[int]bool{}
	for _, i := range sources {
		sourceLts[i], sourceTruncated[i] = lifetimeVarsIn(ctx, storeSourceType(fn, self, i))
	}

	var out []storeEdge
	for _, j := range targets {
		dst := storeTargetType(fn, self, j)
		sites, targetTruncated := lifetimeSites(ctx, dst.Inner)
		if len(sites) == 0 && !targetTruncated {
			continue
		}
		for _, i := range sources {
			if i == j {
				continue
			}
			// An unnamed path is the widest position the recorder can name, and every field
			// read through the target follows it. This function's doc comment says why a
			// truncated walk takes a store rather than none. It is recorded direct, which
			// reports the argument's own locals rather than only what its edges reach, the
			// wider of the two readings.
			if targetTruncated || sourceTruncated[i] {
				out = append(out, storeEdge{arg: i, target: j, direct: true})
				continue
			}
			src, isRef := storeSourceType(fn, self, i).(*soltype.RefType)
			for _, lv := range sourceLts[i] {
				direct := isRef && src.Lt == soltype.Lifetime(lv)
				for _, path := range sites[lv] {
					out = append(out, storeEdge{arg: i, target: j, path: path, direct: direct})
				}
			}
		}
	}
	return out
}

// returnEdge is one position of a call's result that holds what an argument borrows, as the
// signature spells it by sharing a lifetime or a type variable between the argument and the
// return type. In
//
//	declare fn pick<'a>(p: &'a {x: number}) -> &'a {x: number}
//
// the result of `pick(&q)` holds the borrow of q at the empty path.
type returnEdge struct {
	// `arg` is the position of the argument, selfIndex for a method call's receiver.
	arg int
	// `path` is the field path within the result where the borrow lands. A position the walk
	// cannot name keeps the path of its container, as storeEdge.path does.
	path []placeSeg
	// `direct` records that what the two share covers the argument's OWN borrow, so the result
	// holds that borrow, as storeEdge.direct describes for a store. The shared part is then the
	// borrow's lifetime or a type variable the borrow is the type argument of. An edge whose `direct` is false passes only what the argument's referent holds.
	direct bool
}

// callReturnEdges returns the edges from each argument of fn, and from the receiver `self`
// when it is not nil, to the positions of the return type that a lifetime or a type variable
// of the argument flows into. lifetimeFlowsInto and typeVarFlowsInto decide which do.
//
// Every lifetime a source position's type mentions counts, the way callStoreEdges reads a
// source. When a walk of the position or of the return type exhausts its allowance, a position
// that mentions a lifetime takes a `direct` edge at the whole result.
//
// A type variable stands for a type argument, which can be a borrow or hold one. In
//
//	declare fn wrap<T>(v: T) -> {held: T}
//
// the result of `wrap(&q)` holds the borrow of q at `held`. A type variable whose value can
// hold no borrow, as canHoldBorrow decides, takes no edge.
func callReturnEdges(ctx *Context, fn *soltype.FuncType, self *soltype.FuncParam) []returnEdge {
	if fn.Ret == nil {
		return nil
	}

	ret := carriersIn(ctx, fn.Ret, nil, false)
	writesLifetime := len(ret.lts) > 0 || ret.truncated

	// The return type of a function without a return annotation is a variable, and its lower
	// bounds are the types the body returns. For `fn mk(x) { return {a: x} }` the bound is what
	// says the argument lands at `a`. Each bound is walked on its own, so a recursive type that
	// one argument put there does not mark the return type itself truncated.
	for _, site := range slices.Clone(ret.tvs) {
		for _, lb := range site.v.LowerBounds {
			bound := carriersIn(ctx, lb, site.path, true)
			ret.lts = append(ret.lts, bound.lts...)
			ret.tvs = append(ret.tvs, bound.tvs...)
		}
	}
	if len(ret.lts) == 0 && len(ret.tvs) == 0 && !ret.truncated {
		return nil
	}

	var out []returnEdge
	// `own` is the type of one argument the position receives, whose borrow lifetime is the
	// argument's own.
	add := func(i int, t, own soltype.Type) {
		src := carriersIn(ctx, t, nil, false)
		if (src.truncated && writesLifetime) || (ret.truncated && len(src.lts) > 0) {
			out = append(out, returnEdge{arg: i, direct: true})
			return
		}

		ref, isRef := own.(*soltype.RefType)
		seenLts := set.NewSet[*soltype.LifetimeVar]()
		for _, from := range src.lts {
			if seenLts.Contains(from.v) {
				continue
			}
			seenLts.Add(from.v)

			direct := isRef && ref.Lt == soltype.Lifetime(from.v)
			for _, to := range ret.lts {
				// A body-carrying function shares no variable between a parameter and its
				// return. Instantiating it gives the return's lifetime the parameter's as a
				// lower bound, so the result of `fn pick(p: &{x: number}) -> &{x: number}`
				// relates to p only through that bound.
				if lifetimeFlowsInto(from.v, to.v) {
					out = append(out, returnEdge{arg: i, path: to.path, direct: direct})
				}
			}
		}

		for _, from := range src.tvs {
			if !canHoldBorrow(ctx, from.v) {
				continue
			}
			for _, to := range ret.tvs {
				// A type variable outside a borrow covers the argument's own borrow, as T does
				// in `wrap(&q)` above. One inside a borrow, as in `v: &T`, covers only the
				// referent.
				if typeVarFlowsInto(from.v, to.v) {
					out = append(out, returnEdge{arg: i, path: to.path, direct: !from.inBorrow})
				}
			}
		}
	}

	if self != nil {
		add(selfIndex, self.Type, self.Type)
	}
	for i, p := range fn.Params {
		own := p.Type
		// A rest parameter receives each argument as an element of its array.
		if p.Rest {
			if elem, ok := ctx.restSlotElem(p.Type); ok {
				own = elem
			}
		}
		add(i, p.Type, own)
	}
	return out
}

// carriers holds the variables of a type that a borrow can reach a call's result through, each
// in the order the walk reaches it. truncated is as walkLifetimes describes.
type carriers struct {
	lts       []carrierSite[*soltype.LifetimeVar]
	tvs       []carrierSite[*soltype.TypeVarType]
	truncated bool
}

// carrierSite is one occurrence of the variable `v` in a type, at the field path `path`.
// `inBorrow` records that a type variable occurs inside a borrow's referent.
type carrierSite[V any] struct {
	v        V
	path     []placeSeg
	inBorrow bool
}

// carriersIn returns the lifetime variables and type variables that occur in t, at paths that
// extend base. `throughBounds` also walks the lower bounds of each type variable, at the
// variable's own path.
//
// When the walk exhausts an allowance, the result comes from a second walk that reports what
// an alias's arguments hold at the alias's own path. An alias body names no type variable but
// its parameters, so that walk misses none of the variables an expansion holds.
func carriersIn(ctx *Context, t soltype.Type, base []placeSeg, throughBounds bool) carriers {
	collect := func(expandAliases bool) carriers {
		var found carriers
		w := newLifetimeWalk(ctx, func(lv *soltype.LifetimeVar, path []placeSeg) {
			found.lts = append(found.lts, carrierSite[*soltype.LifetimeVar]{v: lv, path: path})
		})
		w.aliasArgsOnly = !expandAliases
		w.visitVar = func(tv *soltype.TypeVarType, path []placeSeg) {
			found.tvs = append(found.tvs, carrierSite[*soltype.TypeVarType]{v: tv, path: path, inBorrow: w.borrowDepth > 0})
			if throughBounds {
				for _, lb := range tv.LowerBounds {
					w.walk(lb, path)
				}
			}
		}
		w.walk(t, base)
		found.truncated = w.truncated
		return found
	}

	found := collect(true)
	if found.truncated {
		found = collect(false)
		found.truncated = true
	}
	return found
}

// canHoldBorrow reports whether a value of type t can be a borrow, a function, or a value that
// holds one. A function counts because a closure borrows what it captures. A type variable can
// when one of its lower bounds can, or when it has none yet, since its value is then unknown.
func canHoldBorrow(ctx *Context, t soltype.Type) bool {
	f := &borrowHolderFinder{ctx: ctx, vars: set.NewSet[*soltype.TypeVarType](), aliases: set.NewSet[string]()}
	t.Accept(f, soltype.Positive)
	return f.found
}

// borrowHolderFinder is the visitor behind canHoldBorrow. `vars` and `aliases` hold the type
// variables and the alias names already entered. An alias body is walked once per name, since
// the arguments of each reference are walked as its children.
type borrowHolderFinder struct {
	ctx     *Context
	vars    set.Set[*soltype.TypeVarType]
	aliases set.Set[string]
	found   bool
}

func (f *borrowHolderFinder) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.RefType, *soltype.FuncType, *soltype.FunctionTopType, *soltype.UnknownType, *soltype.SkolemType:
		f.found = true
	case *soltype.ClassType:
		f.found = f.found || len(t.LifetimeArgs) > 0
	case *soltype.TypeVarType:
		if f.vars.Contains(t) {
			break
		}
		f.vars.Add(t)
		if len(t.LowerBounds) == 0 {
			f.found = true
		}
		for _, lb := range t.LowerBounds {
			if !f.found {
				lb.Accept(f, pol)
			}
		}
	case *soltype.AliasType:
		if !f.found && !f.aliases.Contains(t.Name) {
			f.aliases.Add(t.Name)
			f.ctx.expandAlias(t).Accept(f, pol)
		}
	}
	return soltype.EnterResult{SkipChildren: f.found}
}

func (f *borrowHolderFinder) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// typeVarFlowsInto reports whether a value of type `from` can reach a position of type `to`
// through subtype bounds between type variables. constrain records `v <: w` on one side only,
// as an upper bound of v or a lower bound of w. So the answer is yes when a variable reached
// from `from` through upper bounds is also reached from `to` through lower bounds. The two
// being one variable is the shortest such case.
func typeVarFlowsInto(from, to *soltype.TypeVarType) bool {
	above := reachableVars(from, func(v *soltype.TypeVarType) []soltype.Type { return v.UpperBounds })
	below := reachableVars(to, func(v *soltype.TypeVarType) []soltype.Type { return v.LowerBounds })
	for v := range above {
		if below.Contains(v) {
			return true
		}
	}
	return false
}

// reachableVars returns `start` and every type variable reached from it by following the
// variables among the bounds that `bounds` returns.
func reachableVars(start *soltype.TypeVarType, bounds func(*soltype.TypeVarType) []soltype.Type) set.Set[*soltype.TypeVarType] {
	seen := set.NewSet[*soltype.TypeVarType]()
	stack := []*soltype.TypeVarType{start}
	for len(stack) > 0 {
		v := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen.Contains(v) {
			continue
		}
		seen.Add(v)
		for _, b := range bounds(v) {
			if bv, ok := b.(*soltype.TypeVarType); ok {
				stack = append(stack, bv)
			}
		}
	}
	return seen
}

// lifetimeFlowsInto reports whether data of lifetime `from` can reach a borrow of lifetime
// `to`. It can when the two are one variable, or when `from` is among the lower bounds of `to`,
// directly or through other lifetime variables.
func lifetimeFlowsInto(from, to *soltype.LifetimeVar) bool {
	seen := set.NewSet[*soltype.LifetimeVar]()
	stack := []*soltype.LifetimeVar{to}
	for len(stack) > 0 {
		lv := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if lv == from {
			return true
		}
		if seen.Contains(lv) {
			continue
		}
		seen.Add(lv)
		for _, lb := range lv.LowerBounds {
			if v, ok := lb.(*soltype.LifetimeVar); ok {
				stack = append(stack, v)
			}
		}
	}
	return false
}

// selfIndex is the store position of a method call's receiver, which sits outside the
// argument list. Every other position indexes the arguments directly.
const selfIndex = -1

// storeSourceType returns the type at source position i, whose lifetimes name the data the
// call may write into a target.
func storeSourceType(fn *soltype.FuncType, self *soltype.FuncParam, i int) soltype.Type {
	if i == selfIndex {
		return self.Type
	}
	return fn.Params[i].Type
}

// storeTargetType returns the referent-carrying type at target position j.
func storeTargetType(fn *soltype.FuncType, self *soltype.FuncParam, j int) *soltype.RefType {
	if j == selfIndex {
		return self.Type.(*soltype.RefType)
	}
	return fn.Params[j].Type.(*soltype.RefType)
}

// storeIsPossible reports whether some source could store into some target. It rules out the
// two shapes that declare no store before any type is walked: no target or no source at all,
// and a lone borrow parameter that is both, since a position never stores into itself.
func storeIsPossible(sources, targets []int) bool {
	if len(sources) == 0 || len(targets) == 0 {
		return false
	}
	for _, i := range sources {
		for _, j := range targets {
			if i != j {
				return true
			}
		}
	}
	return false
}

// lifetimeSites maps each lifetime variable occurring in t to the field paths within t it
// occurs at. Reading the map by lifetime is what lets one walk of a target's referent answer
// for every source lifetime.
func lifetimeSites(ctx *Context, t soltype.Type) (map[*soltype.LifetimeVar][][]placeSeg, bool) {
	sites := map[*soltype.LifetimeVar][][]placeSeg{}
	truncated := walkLifetimes(ctx, t, func(lv *soltype.LifetimeVar, path []placeSeg) {
		sites[lv] = append(sites[lv], path)
	})
	return sites, truncated
}

// lifetimeVarsIn returns the lifetime variables occurring anywhere in t, deduped by identity
// and ordered as the walk reaches them. That order keeps a signature's store edges stable
// across runs.
func lifetimeVarsIn(ctx *Context, t soltype.Type) ([]*soltype.LifetimeVar, bool) {
	var out []*soltype.LifetimeVar
	seen := set.NewSet[*soltype.LifetimeVar]()
	truncated := walkLifetimes(ctx, t, func(lv *soltype.LifetimeVar, _ []placeSeg) {
		if seen.Contains(lv) {
			return
		}
		seen.Add(lv)
		out = append(out, lv)
	})
	return out, truncated
}

// walkLifetimes calls visit once per lifetime-variable occurrence in t, passing the field
// path within t at which it occurs. truncated reports that an allowance ran out before the
// walk reached every node, so the occurrences visit saw are a subset of what t holds.
func walkLifetimes(
	ctx *Context, t soltype.Type, visit func(*soltype.LifetimeVar, []placeSeg),
) (truncated bool) {
	w := newLifetimeWalk(ctx, visit)
	w.walk(t, nil)
	return w.truncated
}

// newLifetimeWalk returns a walk with its full allowances that calls visit for each lifetime
// variable.
func newLifetimeWalk(ctx *Context, visit func(*soltype.LifetimeVar, []placeSeg)) *lifetimeWalk {
	return &lifetimeWalk{
		ctx:            ctx,
		visit:          visit,
		onPath:         set.NewSet[soltype.Type](),
		nodesLeft:      maxLifetimeWalkNodes,
		aliasDepthLeft: maxAliasExpansionDepth,
	}
}

// maxLifetimeWalkNodes bounds how many type nodes one walk visits. Alias expansion is what
// makes the bound necessary. A chain of aliases that each name the next one twice describes
// exponentially many field paths, and walking them all takes minutes at a depth a signature
// could plausibly reach. Running out marks the walk truncated, which callStoreEdges reads as
// a store at the whole target.
const maxLifetimeWalkNodes = 1024

// maxAliasExpansionDepth bounds how many alias expansions one root-to-node chain may stack.
// A recursive alias such as `type List<T> = {head: T, tail: List<T>}` expands forever
// otherwise. Each expansion substitutes into a fresh body, which the identity-keyed onPath set
// cannot recognize as the one already being walked. Bounding the depth rather than refusing a
// repeated alias NAME is what keeps a re-nesting like `W<W<&'a mut B>>` correct: its two
// levels are different types and the inner one holds the borrow.
//
// Running out marks the walk truncated, the same as running out of the node allowance.
const maxAliasExpansionDepth = 8

// lifetimeWalk reports where each lifetime variable occurs in a type, as a field path from
// the type's root. The soltype visitor cannot drive it. That visitor rewrites a type bottom-up
// and hands each node no record of the fields traversed to reach it, and the path is the whole
// point here.
//
// Three limits keep the walk finite and cheap:
//
//   - onPath holds the types on the current root-to-node chain, so a type that refers to
//     itself terminates while a type reached at two different field paths still yields both.
//   - aliasDepthLeft bounds the alias expansions on that chain, which onPath cannot. See
//     maxAliasExpansionDepth.
//   - nodesLeft caps the total nodes visited. See maxLifetimeWalkNodes.
type lifetimeWalk struct {
	ctx   *Context
	visit func(*soltype.LifetimeVar, []placeSeg)
	// visitVar is called for each type variable, or is nil when the caller reads only lifetimes.
	visitVar func(*soltype.TypeVarType, []placeSeg)
	// borrowDepth counts the borrows around the node being walked.
	borrowDepth int
	// aliasArgsOnly attributes an alias's arguments to its own path instead of expanding it.
	aliasArgsOnly bool
	onPath        set.Set[soltype.Type]
	// nodesLeft is the node allowance remaining for the WHOLE walk, counted down from
	// maxLifetimeWalkNodes. It is never restored, so every branch spends one shared pool.
	nodesLeft int
	// aliasDepthLeft is the alias expansions remaining on the CURRENT root-to-node chain,
	// counted down from maxAliasExpansionDepth and restored on the way back up.
	aliasDepthLeft int
	// truncated records that one of the two allowances ran out, so the walk stopped before
	// reaching every node. Its caller reads this to tell "t holds no more occurrences" apart
	// from "the walk stopped looking", which decide a store differently.
	truncated bool
}

// walk descends t, extending base by a segment at each named field. Only the kinds that can
// hold a borrow reachable by a field path are descended:
//
//   - A borrow reports its own lifetime at base, then descends its referent, so a borrow of a
//     borrow is reached.
//   - An object descends each named property at base plus that name. A member that names no
//     field of its own descends at base, attributing what it holds to the enclosing object.
//     walkObjElem says which members those are.
//   - A tuple element, an array element, a class type or lifetime argument, and a promise or
//     generator payload descend at base unchanged. None of them contributes a name, since the
//     place model has no index segment and neither a class argument nor a payload is
//     addressable as a field. So `&'c mut Box<&'a mut B>` stores at the whole Box, which is
//     where a class holding a borrowed element lands, and so does the `&'c mut Holder<'a>` a
//     class lifetime parameter spells.
//   - A union or intersection descends each member at base, since a borrow any member holds is
//     reachable through the whole.
//   - An alias descends its expansion at base. An alias is transparent, so `Holder<'a>` is
//     searched the way the object it names is.
//   - A type variable is reported at base. The walk itself does not descend its bounds.
//
// Any other kind stops the walk there, so the call reads as storing nothing through it. That
// silence is deliberate, unlike the truncation an allowance causes: the kind holds no
// field-addressable borrow.
func (w *lifetimeWalk) walk(t soltype.Type, base []placeSeg) {
	if t == nil || w.onPath.Contains(t) {
		return
	}
	if w.nodesLeft <= 0 {
		w.truncated = true
		return
	}
	w.nodesLeft--
	w.onPath.Add(t)
	defer w.onPath.Remove(t)

	switch t := t.(type) {
	case *soltype.RefType:
		if lv, ok := t.Lt.(*soltype.LifetimeVar); ok {
			w.visit(lv, base)
		}
		w.borrowDepth++
		w.walk(t.Inner, base)
		w.borrowDepth--
	case *soltype.TypeVarType:
		if w.visitVar != nil {
			w.visitVar(t, base)
		}
	case *soltype.ObjectType:
		for _, elem := range t.Elems {
			prop, isProp := elem.(*soltype.PropertyElem)
			if !isProp {
				w.walkObjElem(elem, base)
				continue
			}
			w.walk(prop.Type, appendPath(base, []placeSeg{fieldSeg(prop.Name)}))
		}
	case *soltype.TupleType:
		for _, elem := range t.Elems {
			w.walk(elem, base)
		}
	case *soltype.GeneratorType:
		w.walk(t.Yield, base)
		w.walk(t.Ret, base)
		w.walk(t.Next, base)
	case *soltype.ClassType:
		for _, arg := range t.TypeArgs {
			w.walk(arg, base)
		}
		for _, arg := range t.LifetimeArgs {
			if lv, ok := arg.(*soltype.LifetimeVar); ok {
				w.visit(lv, base)
			}
		}
	case *soltype.UnionType:
		for _, member := range t.Types {
			w.walk(member, base)
		}
	case *soltype.IntersectionType:
		for _, member := range t.Types {
			w.walk(member, base)
		}
	case *soltype.AliasType:
		w.walkAlias(t, base)
	}
}

// walkAlias descends an alias reference. A registered alias with a body is walked through its
// expansion alone. expandAlias substitutes the reference's type and lifetime arguments into
// the body, so the expansion already carries each argument at the field path it really sits
// at. Walking the arguments here as well would report a second occurrence at the container's
// path. An alias with no expansion — unregistered, bodyless, or reached with the chain's alias
// depth spent — has its arguments attributed to base instead of being dropped.
func (w *lifetimeWalk) walkAlias(t *soltype.AliasType, base []placeSeg) {
	if w.ctx != nil && !w.aliasArgsOnly {
		if def, ok := w.ctx.aliasDef(t.Name); ok && def.Body != nil {
			if w.aliasDepthLeft <= 0 {
				// The expansion this would have walked holds occurrences the caller does not
				// get to see, so say the walk stopped short rather than reading the
				// reference's own arguments as all the alias contributes.
				w.truncated = true
				return
			}
			w.aliasDepthLeft--
			defer func() { w.aliasDepthLeft++ }()
			w.walk(w.ctx.expandAlias(t), base)
			return
		}
	}
	for _, arg := range t.TypeArgs {
		w.walk(arg, base)
	}
	for _, arg := range t.LifetimeArgs {
		if lv, ok := arg.(*soltype.LifetimeVar); ok {
			w.visit(lv, base)
		}
	}
}

// walkObjElem descends an object member that names no field of its own. Three hold data the
// enclosing object exposes, so each is attributed to base: a getter's value, a spread's
// source, and an index signature's value, which covers every key it admits rather than one. A
// method, a setter, and a constructor hold their borrows in a signature the object does not
// expose as data, so they contribute nothing.
func (w *lifetimeWalk) walkObjElem(elem soltype.ObjTypeElem, base []placeSeg) {
	switch elem := elem.(type) {
	case *soltype.GetterElem:
		w.walk(elem.Type, base)
	case *soltype.SpreadElem:
		w.walk(elem.Type, base)
	case *soltype.MappedElem:
		w.walk(elem.Value, base)
	}
}

// storeExprAt returns the expression at store position i: the receiver at selfIndex, and the
// argument at that index otherwise. ok is false when the position names nothing, which covers
// a plain call reaching selfIndex and an argument beyond the ones the call wrote — the
// surplus a too-few-arguments call pads the call shape with.
func storeExprAt(e *ast.CallExpr, recv ast.Expr, i int) (ast.Expr, bool) {
	if i == selfIndex {
		return recv, recv != nil
	}
	if i < 0 || i >= len(e.Args) {
		return nil, false
	}
	return e.Args[i], true
}

// borrowOperand returns the place a borrow argument names: the operand of an explicit
// `&`/`&mut`, or the argument itself when the call auto-borrows a place passed by name.
func borrowOperand(arg ast.Expr) ast.Expr {
	if b, ok := arg.(*ast.BorrowExpr); ok {
		return b.Arg
	}
	return arg
}
