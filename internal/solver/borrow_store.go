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
// is moved into the callee, so the caller cannot read what the callee writes there.
//
// A source may be a borrow or an owned parameter. Moving an owned argument does not end the
// borrows it holds, so in `declare fn put<T>(a: &mut {v: T}, b: T) -> undefined` the call
// `put(&mut a, &o)` stores the borrow of o in `a.v`.
//
// self is the receiver of the method being called, or nil for a plain call. A borrowed
// receiver is classified the way a parameter is. As a target it is what a `&mut self` method
// writes an argument into. As a source it is what a method drains, since a signature sharing
// the receiver's lifetime with a `&mut` parameter's referent says the callee may write the
// receiver's data out there. A consuming `self` or `mut self` receiver is moved into the call,
// so it is a source and not a target, the same as an owned parameter.
//
// The targets are found by type kind before any type is walked, so a call with no `&mut`
// parameter costs one pass over the parameter list and walks no type at all. Every position
// that is walked is walked once.
//
// A walk that exhausts either allowance saw only part of its type, so a shared lifetime may
// sit past where it stopped. Such a pair takes a store at the whole target rather than
// none, since dropping the edge would drop the alias a borrow written there forms.
func callStoreEdges(ctx *Context, fn *soltype.FuncType, self *soltype.FuncParam) []storeEdge {
	var sources, targets []int
	classify := func(i int, t soltype.Type) {
		sources = append(sources, i)
		if ref, isRef := t.(*soltype.RefType); isRef && ref.Lt != nil && ref.Mut {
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
			ownLts := borrowLifetimes(argumentType(ctx, fn, self, i))
			for _, lv := range sourceLts[i] {
				direct := ownLts.Contains(lv)
				for _, path := range sites[lv] {
					out = append(out, storeEdge{arg: i, target: j, path: path, direct: direct})
				}
			}
		}
	}
	return out
}

// returnEdge is one position of a call's result that holds what an argument borrows, as the
// signature spells it by sharing a lifetime between the argument and the return type. In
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
	// `direct` records that the shared lifetime is the argument's OWN borrow lifetime, so the
	// result holds the argument's borrow, as storeEdge.direct describes for a store. An edge
	// whose `direct` is false passes only what the argument's referent holds.
	direct bool
}

// callReturnEdges returns the edges from each argument of fn, and from the receiver `self`
// when it is not nil, to the positions of the return type whose lifetime a lifetime of the
// argument flows into, as lifetimeFlowsInto decides. Every lifetime a source position's type
// mentions counts, the way callStoreEdges reads a source. A position whose type mentions no
// lifetime takes no edge. When a walk of the position or of the return type exhausts its
// allowance, the position takes a `direct` edge at the whole result.
func callReturnEdges(ctx *Context, fn *soltype.FuncType, self *soltype.FuncParam) []returnEdge {
	if fn.Ret == nil {
		return nil
	}

	sites, retTruncated := lifetimeSites(ctx, fn.Ret)
	if len(sites) == 0 && !retTruncated {
		return nil
	}

	// The map's order is random, so the sites are read in the order the walk reaches them.
	retLts, _ := lifetimeVarsIn(ctx, fn.Ret)
	var out []returnEdge
	// `own` is the type of one argument the position receives, whose borrow lifetime is the
	// argument's own.
	add := func(i int, t, own soltype.Type) {
		lts, truncated := lifetimeVarsIn(ctx, t)
		if !truncated && len(lts) == 0 {
			return
		}
		if truncated || retTruncated {
			out = append(out, returnEdge{arg: i, direct: true})
			return
		}
		// An argument of type T is itself a borrow when T stands for one, as in
		// `fn f<T: &{x: number}>(x: T) -> T`.
		ownLts := borrowLifetimes(own)
		for _, lv := range lts {
			direct := ownLts.Contains(lv)
			for _, site := range retLts {
				// A body-carrying function shares no variable between a parameter and its
				// return. Instantiating it gives the return's lifetime the parameter's as a
				// lower bound, so the result of `fn pick(p: &{x: number}) -> &{x: number}`
				// relates to p only through that bound.
				if lifetimeFlowsInto(lv, site) {
					for _, path := range sites[site] {
						out = append(out, returnEdge{arg: i, path: path, direct: direct})
					}
				}
			}
		}
	}

	if self != nil {
		add(selfIndex, self.Type, self.Type)
	}
	for i, p := range fn.Params {
		add(i, p.Type, argumentType(ctx, fn, self, i))
	}
	return out
}

// borrowLifetimes returns the lifetime of t when t is a borrow. When t is a type variable it
// returns the lifetime of each borrow among t's bounds, reached directly or through the bounds
// of other type variables.
func borrowLifetimes(t soltype.Type) set.Set[*soltype.LifetimeVar] {
	out := set.NewSet[*soltype.LifetimeVar]()
	seen := set.NewSet[*soltype.TypeVarType]()
	var walk func(soltype.Type)
	walk = func(t soltype.Type) {
		switch t := t.(type) {
		case *soltype.RefType:
			if lv, ok := t.Lt.(*soltype.LifetimeVar); ok {
				out.Add(lv)
			}
		case *soltype.TypeVarType:
			if seen.Contains(t) {
				return
			}
			seen.Add(t)
			for _, b := range slices.Concat(t.LowerBounds, t.UpperBounds) {
				walk(b)
			}
		}
	}
	walk(t)
	return out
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

// argumentType returns the type of one argument the parameter at position i receives. A rest
// parameter receives each argument as an element of its array.
func argumentType(ctx *Context, fn *soltype.FuncType, self *soltype.FuncParam, i int) soltype.Type {
	t := storeSourceType(fn, self, i)
	if i != selfIndex && fn.Params[i].Rest {
		if elem, ok := ctx.restSlotElem(t); ok {
			return elem
		}
	}
	return t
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
	w := &lifetimeWalk{
		ctx:            ctx,
		visit:          visit,
		onPath:         set.NewSet[soltype.Type](),
		nodesLeft:      maxLifetimeWalkNodes,
		aliasDepthLeft: maxAliasExpansionDepth,
	}
	w.walk(t, nil)
	return w.truncated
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
	ctx    *Context
	visit  func(*soltype.LifetimeVar, []placeSeg)
	onPath set.Set[soltype.Type]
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
//   - A function reports its own lifetime at base, which bounds what it captured. Its
//     parameters and return name what a call passes, so they are not descended.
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
//   - A type variable descends its bounds at base. Its lower bounds are what flows into it. Its
//     upper bounds are what a value of it may hold, as J is for `x` in `fn f<T: J>(x: T)`.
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
		w.walk(t.Inner, base)
	case *soltype.FuncType:
		if lv, ok := t.Lt.(*soltype.LifetimeVar); ok {
			w.visit(lv, base)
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
	case *soltype.TypeVarType:
		for _, b := range slices.Concat(t.LowerBounds, t.UpperBounds) {
			w.walk(b, base)
		}
	}
}

// walkAlias descends an alias reference. A registered alias with a body is walked through its
// expansion alone. expandAlias substitutes the reference's type and lifetime arguments into
// the body, so the expansion already carries each argument at the field path it really sits
// at. Walking the arguments here as well would report a second occurrence at the container's
// path. An alias with no expansion — unregistered, bodyless, or reached with the chain's alias
// depth spent — has its arguments attributed to base instead of being dropped.
func (w *lifetimeWalk) walkAlias(t *soltype.AliasType, base []placeSeg) {
	if w.ctx != nil {
		if def, ok := w.ctx.aliasDef(t.Name); ok && def.Body != nil {
			if w.aliasDepthLeft <= 0 {
				// The expansion this would have walked holds occurrences the caller does not
				// get to see, so say the walk stopped short rather than reading the
				// reference's own arguments as all the alias contributes.
				w.truncated = true
				return
			}
			// A substituted body is a fresh node at each expansion, so onPath recognizes a
			// recursive reference by its canonical identity instead.
			key := w.ctx.internAlias(t)
			if key != t && w.onPath.Contains(key) {
				return
			}
			w.onPath.Add(key)
			defer func() {
				if key != t {
					w.onPath.Remove(key)
				}
			}()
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

// walkObjElem descends an object member that names no field of its own. Four hold borrows the
// enclosing object keeps, so each is attributed to base: a getter's value, a spread's source,
// an index signature's value, which covers every key it admits rather than one, and the
// lifetime of a method, a getter or a setter, which bounds what its body can reach. The rest of
// a method's signature, a setter's value, and a constructor name only what a call passes, so
// they contribute nothing.
func (w *lifetimeWalk) walkObjElem(elem soltype.ObjTypeElem, base []placeSeg) {
	switch elem := elem.(type) {
	case *soltype.GetterElem:
		w.walk(elem.Type, base)
		w.visitFuncLt(elem.Lt, base)
	case *soltype.SetterElem:
		w.visitFuncLt(elem.Lt, base)
	case *soltype.SpreadElem:
		w.walk(elem.Type, base)
	case *soltype.MappedElem:
		w.walk(elem.Value, base)
	case *soltype.MethodElem:
		for _, sig := range elem.Signatures {
			w.visitFuncLt(sig.Lt, base)
		}
	}
}

// visitFuncLt visits lt, the lifetime of a method or an accessor, at base when it is a variable.
func (w *lifetimeWalk) visitFuncLt(lt soltype.Lifetime, base []placeSeg) {
	if lv, ok := lt.(*soltype.LifetimeVar); ok {
		w.visit(lv, base)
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
