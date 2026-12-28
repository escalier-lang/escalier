package solver

import (
	"errors"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/escalier-lang/escalier/internal/jsregex"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// unboundedArity is the upper end of an inexact function's accept-set ([req, ∞)):
// an inexact function tolerates any number of trailing arguments as a callback.
const unboundedArity = math.MaxInt

// hasRest reports whether f's LAST parameter is a rest param, written `...xs: T`. Its type
// rather than the flag decides how many arguments it binds, which restArity computes.
func hasRest(f *soltype.FuncType) bool {
	n := len(f.Params)
	return n > 0 && f.Params[n-1].Rest
}

// restSlotElem returns the element type a rest parameter's slot stands for, and false when the
// slot is not an array. It looks through a borrow first, so `...items: &mut Array<T>` binds the
// same arguments `...items: Array<T>` does. The borrow describes the array a call gathers its
// surplus arguments into and says nothing about the arguments, so it must not reach the element.
func (c *Context) restSlotElem(slot soltype.Type) (soltype.Type, bool) {
	if ref, ok := slot.(*soltype.RefType); ok {
		return c.arrayElem(ref.Inner)
	}
	return c.arrayElem(slot)
}

// expandTupleRest returns f with a tuple-typed rest param replaced by one positional param per
// tuple element, so the rules that walk a parameter list read ordinary positions rather than each
// growing a rest case. The expanded form is never stored or printed, so a diagnostic still names
// the written type. An inference variable stays a rest param for the gather rule to bind, which
// is why the tuple is read by a direct assertion. seen is the caller's expansion guard, shared
// with the evaluator so a recursive alias behind a spread closes as it does at a constraint site.
//
// A tuple carrying `...P` spreads grounds first through groundTuple, since a spread stands for
// several positions rather than one: `Function.bind` writes `...args: [...A, ...B]`, where
// argument 0 belongs to the element `...A` places there rather than to the spread itself. A
// spread that never grounds, over a type parameter say, leaves the slot a rest param, arity-only.
//
// An INEXACT tuple expands its fixed prefix and marks the function inexact, which is the
// representation `fn (x: A, ...)` already has, so the two spellings resolve to one FuncType and
// behave identically. That includes the too-many-arguments lint at a direct call: #677 §4.2.3
// rejects extras "for exact and inexact callees alike", so the `...` widens the accept-set for
// subtyping without letting a caller who can see the signature pass arguments it ignores.
func (c *Context) expandTupleRest(f *soltype.FuncType, seen *seenPairs) *soltype.FuncType {
	k := restIndex(f)
	if k < 0 {
		return f
	}
	tup, ok := f.Params[k].Type.(*soltype.TupleType)
	if !ok {
		return f
	}
	if hasRestSpread(tup.Elems) {
		// Diagnostics the reduction records are dropped, as they are wherever else a tuple is
		// ground for its shape. The written slot is what a call's diagnostic names, so a
		// complaint about the reduced form would point at a type the source never wrote.
		if tup, ok = newTypeEvaluator(c, seen).groundTuple(tup); !ok {
			return f
		}
	}
	params := make([]*soltype.FuncParam, 0, k+len(tup.Elems)+1)
	params = append(params, f.Params[:k]...)
	for _, elem := range tup.Elems {
		params = append(params, &soltype.FuncParam{Pattern: f.Params[k].Pattern, Type: elem})
	}
	expanded := *f
	expanded.Params = params
	if tup.Inexact {
		expanded.Inexact = true
	}
	return &expanded
}

// callCandidates returns the positional shapes a call to f is checked against — the ONE place a
// callee signature becomes the form the argument and arity rules read. Both the single-signature
// path in inferCall and the per-arm trial in resolveOverload go through it, so the two cannot
// drift on how a rest slot is read.
//
// A rest slot typed as a union of tuples yields one shape per member, since the call matches when
// some member matches. Every other slot yields one shape, with a tuple rest expanded to plain
// positions. A slot neither rule reads stays a rest param for the absorb and scatter rules.
func (c *Context) callCandidates(f *soltype.FuncType, seen *seenPairs) []*soltype.FuncType {
	if arms, ok := c.distributeUnionRest(f, seen); ok {
		return arms
	}
	return []*soltype.FuncType{c.expandTupleRest(f, seen)}
}

// distributeUnionRest turns a rest slot typed as a UNION of tuples into one candidate signature
// per member, and reports false for a slot of any other shape. A member that is not a tuple names
// no positions to expand, so the whole slot stays as written.
//
// `[] | [T]` is how TypeScript spells an optional argument in a rest position, and it is what the
// tree writes for the iteration protocol: `next(...value: [] | [TNext])` on Iterator,
// AsyncIterator, Generator and AsyncGenerator. Such a slot admits a call when SOME member admits
// it. Reading it as one type would check argument 0 against the whole union and say nothing about
// the element, so each member becomes a candidate and resolveOverload picks one — the same trial
// machinery an overload set uses. Each is expanded through expandTupleRest first, so a candidate
// reads as ordinary positions.
func (c *Context) distributeUnionRest(f *soltype.FuncType, seen *seenPairs) ([]*soltype.FuncType, bool) {
	k := restIndex(f)
	if k < 0 {
		return nil, false
	}
	union, isUnion := f.Params[k].Type.(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	arms := make([]*soltype.FuncType, 0, len(union.Types))
	for _, member := range union.Types {
		if _, isTuple := member.(*soltype.TupleType); !isTuple {
			return nil, false
		}
		params := make([]*soltype.FuncParam, len(f.Params))
		copy(params, f.Params)
		params[k] = &soltype.FuncParam{Pattern: f.Params[k].Pattern, Type: member, Rest: true}
		arm := *f
		arm.Params = params
		arms = append(arms, c.expandTupleRest(&arm, seen))
	}
	return arms, true
}

// unwrapSelf reads a `Self` as the class it was declared in, and returns every other type
// unchanged. It is the fallback for a `Self` that reaches a rule expecting a settled type; the
// substitution at member projection is what normally keeps one from getting that far.
func unwrapSelf(t soltype.Type) soltype.Type {
	if self, ok := t.(*soltype.SelfType); ok {
		return self.Class
	}
	return t
}

// restIndex is the position of f's typed rest param, or -1 when it has none. A rest param
// is always last, since resolveFuncTypeAnn rejects any other position, so the index is
// len(f.Params)-1 whenever there is one.
func restIndex(f *soltype.FuncType) int {
	if hasRest(f) {
		return len(f.Params) - 1
	}
	return -1
}

// restArity is the inclusive range of argument counts a rest param of type t binds: an exact
// tuple's length at both ends, an inexact tuple's length up to ∞, a tuple carrying an unresolved
// `...P` spread its FIXED element count up to ∞, and [0, ∞) for every other shape. This is the
// count a CALL must satisfy; an absorbing rest param is decided by prefixRequiredCount.
//
// A spread stands for an unknown number of positions, so counting it as one element would put
// `[...T, string]` at [2, 2] and reject both ends — `f("a")`, right when T is empty, and
// `f(1, "a", true)`, right when T has two.
func restArity(t soltype.Type) (lo, hi int) {
	tup, ok := t.(*soltype.TupleType)
	if !ok {
		return 0, unboundedArity
	}
	if hasRestSpread(tup.Elems) {
		fixed := 0
		for _, elem := range tup.Elems {
			if !isRestSpread(elem) {
				fixed++
			}
		}
		return fixed, unboundedArity
	}
	if tup.Inexact {
		return len(tup.Elems), unboundedArity
	}
	return len(tup.Elems), len(tup.Elems)
}

// requiredCount is the LOWER bound of f's accept-set: the position after the last parameter a
// call may omit, which is a TRAILING optional or a rest param binding zero args. A tuple-typed
// rest binds a fixed number instead, so it adds that many and pins every parameter before it.
func requiredCount(f *soltype.FuncType) int {
	n := len(f.Params)
	restLo := 0
	if k := restIndex(f); k >= 0 {
		n = k
		restLo, _ = restArity(f.Params[k].Type)
	}
	if restLo > 0 {
		return n + restLo
	}
	for n > 0 && f.Params[n-1].Optional {
		n--
	}
	return n
}

// acceptSet is the inclusive range [lo, hi] of argument counts f tolerates when invoked
// (#677 §4.2.1). hi is unbounded when f is inexact or its rest param binds an unbounded number,
// and finite otherwise. Read a super callback's accept-set as the counts its holder may call with.
func acceptSet(f *soltype.FuncType) (lo, hi int) {
	lo = requiredCount(f)
	if f.Inexact {
		return lo, unboundedArity
	}
	if k := restIndex(f); k >= 0 {
		_, restHi := restArity(f.Params[k].Type)
		if restHi == unboundedArity {
			return lo, unboundedArity
		}
		return lo, k + restHi
	}
	return lo, len(f.Params)
}

// canAbsorbRest reports whether the sub's params from k on are a group a super rest param can
// absorb. The group may end in the sub's own rest param when that param is an `Array<E>` at or
// past k, since its element type says what each value past the fixed params is. An inexact sub
// absorbs when it has no rest param, since it ignores every value past its listed params. A sub
// shorter than k, an inexact sub with a rest param, or one whose rest has no element type to read
// does not.
func (c *Context) canAbsorbRest(sub *soltype.FuncType, k int) bool {
	j := restIndex(sub)
	if sub.Inexact && j >= 0 {
		return false
	}
	if j < 0 {
		return len(sub.Params) >= k
	}
	_, isArray := c.restSlotElem(sub.Params[j].Type)
	return j >= k && isArray
}

// prefixRequiredCount is requiredCount over f's first k params alone, the arity check that
// survives when a super rest param absorbs everything from k on. It gives up `hiSub >= hiSup`,
// so a holder may call with fewer arguments than the function filling the slot declares.
func prefixRequiredCount(f *soltype.FuncType, k int) int {
	n := min(k, len(f.Params))
	for n > 0 && f.Params[n-1].Optional {
		n--
	}
	return n
}

// gatherRestParams returns the type of the argument lists the sub params a super's rest param
// stands for accept, which is what an `infer` hole in that rest param binds. A tuple carries no
// optionality marker, so each optional param cuts the list at a length the function accepts,
// and the result is the union of those lengths:
//
//   - `(a: number, b: string)` gathers `[number, string]`.
//   - `(a: number, b?: string)` gathers `[number] | [number, string | undefined]`. An optional
//     param that is passed may still be passed `undefined`.
//   - `(a: number, ...rest: Array<string>)` gathers `[number, ...Array<string>]`.
//   - `(a: number, ...)` gathers `[number, ...Array<unknown>]` when inexact is true. An inexact
//     function ignores the values past its listed params, so they may be anything.
//
// A rest param is read through its `Array` element type, which canAbsorbRest has already
// checked. The unions take a nil Context so their subsumption never calls constrain from inside
// one.
func (c *Context) gatherRestParams(params []*soltype.FuncParam, inexact bool) soltype.Type {
	var elems []soltype.Type
	var lengths []soltype.Type
	for _, p := range params {
		if p.Rest {
			elem, _ := c.restSlotElem(p.Type)
			return newUnion(nil, append(lengths, c.variadicTuple(elems, elem, nil)))
		}
		if p.Optional {
			lengths = append(lengths, &soltype.TupleType{Elems: slices.Clone(elems)})
			elems = append(elems, newUnion(nil, []soltype.Type{p.Type, &soltype.UndefinedType{}}))
			continue
		}
		elems = append(elems, p.Type)
	}
	if inexact {
		return newUnion(nil, append(lengths, c.variadicTuple(elems, &soltype.UnknownType{}, nil)))
	}
	return newUnion(nil, append(lengths, &soltype.TupleType{Elems: elems}))
}

// constraintKey keys both of seenPairs' records by pointer identity (Go's
// interface == on pointer-backed soltype concretes). Sufficient for M1: cycles
// in subtype-checking can only form via TypeVarTypes, and TypeVarType pointers
// are stable throughout inference (extrude allocates fresh vars, but those are
// stable thereafter; structural decomposition hands child pointers around
// without copying). Structurally-equal-but-pointer-distinct duplicates produce
// redundant cache entries, not infinite loops. M4's recursive types (aliases,
// letrec) must preserve this property — see m1-implementation-plan §3.3
// "Forward requirements for the named-ref node design".
//
// mutCtx is part of the key (PR 14): the same (sub, super) pair means something
// different inside a mutable borrow's inner, where the object/tuple arms add the
// contravariant write view, than in a covariant position. Keying without it would
// let a covariant visit cache-skip a later invariant visit and drop the write-view
// check. The flag is position-determined and takes two values, so it keeps the key
// set finite and the recursion terminating.
type constraintKey struct {
	sub, super soltype.Type
	mutCtx     bool
}

// seenPairs holds two records of already-visited constraints, threaded through a derivation's
// recursion. A pair is skipped for two different reasons, and only one of them asserts that the
// pair holds, so the two records are kept apart.
//
//   - assumed holds every pair whose derivation is OPEN on the path from the top of the
//     constraint down to here. Each entry also records the depth of the frame that opened it.
//     Skipping such a pair is the coinductive assumption that makes recursive subtyping
//     terminate. It is a conditional success. The pair holds only if the goal that assumed it
//     goes on to succeed, so an entry lives exactly as long as its derivation and is popped on
//     the way back up. That is the Amadio–Cardelli path discipline, and coalesce's recursion
//     guard already follows it.
//   - decided holds the pairs an earlier derivation settled on its own terms, using no assumption
//     about a goal outside itself. Skipping such a pair replays a verdict already reached, so the
//     entry outlives the derivation that made it. This memo table earns its keep on a chain of
//     aliases where each names the one below it twice, as `type A24 = {a: A23, b: A23}` does.
//     Comparing two such chains asks the same pair at both fields of every level. Without the
//     memo each of those asks is derived again, so the work doubles per level and the whole
//     comparison costs 2^depth constraints.
//
// The recorded depths are what separate a conditional success from a settled verdict. A derivation
// that closed only on goals inside itself contains those goals' derivations too. Re-running it
// anywhere would reproduce every step and reach the same verdict. Only a close on a goal SHALLOWER
// than the derivation's own frame leaves the verdict conditional, and that is the comparison
// constrain makes.
//
// Every pair enters assumed while its own derivation runs, so the question a frame answers on the
// way out is whether to PROMOTE its pair to decided. This pair of recursive aliases produces all
// three answers in one derivation:
//
//	type A = {p: number, next: {q: A}}
//	type B = {p: number, next: {q: B}}
//
// Checking `A <: B` opens these frames, each numbered by how many entries assumed already holds:
//
//	A <: B                     opens frame 0
//	  number <: number         opens frame 1, from the two `p` fields
//	  {q: A} <: {q: B}         opens frame 1, from the two `next` fields
//	    A <: B                 already open at depth 0, so it closes there
//
// Each frame then lands somewhere different:
//
//   - `number <: number` closed on no assumption at all, so nothing about it could depend on what
//     was open around it. Promoted.
//   - `{q: A} <: {q: B}` closed on `A <: B`, which sits above it at depth 0. It held only because
//     that goal was open, so it is promoted to neither record, and a later sibling asking the same
//     pair derives it again rather than replaying a success that was never discharged.
//   - `A <: B` closed on itself, at its own depth rather than above it. Its derivation contains
//     that goal's derivation, so re-running it anywhere reaches the same verdict. Promoted.
//
// A settled FAILURE joins decided alongside a settled success, so one mistake is reported once
// rather than once per position that re-asks the pair. That makes a later ask of a failing pair
// read as a success. The verdict survives that because the first ask's error propagates to the
// top of the constraint. Three kinds of arm DISCARD a failure rather than propagating it: the
// union-super and intersection-sub trials, constrainNominalWalk's superclass candidates, and every
// probe. All of them hand the recursion a Clone, so no entry a discarded failure left behind is
// ever read. An arm added later that swallows errors has to clone too.
type seenPairs struct {
	assumed map[constraintKey]int
	decided set.Set[constraintKey]
}

func newSeenPairs() *seenPairs {
	return &seenPairs{
		assumed: map[constraintKey]int{},
		decided: set.NewSet[constraintKey](),
	}
}

// Clone returns an independent copy for a caller about to run a constraint whose failure it will
// discard. Both records are copied, for different reasons. The clone's assumptions have to
// include the path the caller is already on, or the trial would re-derive a recursion the caller
// had closed. The clone's verdicts have to be dropped when the trial ends, because a discarded
// trial's bound mutations are rolled back with it.
func (s *seenPairs) Clone() *seenPairs {
	return &seenPairs{assumed: maps.Clone(s.assumed), decided: s.decided.Clone()}
}

// aliasKey returns the seen-set key operand for one side of a constraint: an AliasType's
// interned canonical representative, or the type itself for every other kind. Canonicalizing
// only the alias operands keeps the common path a cheap type assertion and confines the
// interning cost to a reference that carries type arguments.
func (c *Context) aliasKey(t soltype.Type) soltype.Type {
	if at, ok := t.(*soltype.AliasType); ok {
		return c.internAlias(at)
	}
	return t
}

// extrudeKey keys extrude's per-extrusion cache by both the origin variable's
// ID and the polarity it was reached in, so the same variable copied in
// covariant and contravariant position produces two distinct fresh vars.
type extrudeKey struct {
	id  int
	pol soltype.Polarity
}

// ltExtrudeKey is the lifetime-sort twin of extrudeKey (M4 D2.5): it keys the
// lifetime extrusion cache by the origin LifetimeVar's ID and polarity, so a
// lifetime reached in both polarities yields two fresh vars with opposite outlives
// wiring, exactly as the type-var cache does.
type ltExtrudeKey struct {
	id  int
	pol soltype.Polarity
}

// Constrain asserts sub <: super, mutating bound lists. An empty result means
// success.
//
// Naming: sub is the subtype — the source value being checked; super is the
// supertype — the target/expected type. In `x = e`, the value `e` is sub and the
// target `x` is the super. The checker-level wrapper (checker.constrain) names
// these source/target, which map to sub/super here.
func (c *Context) Constrain(sub, super soltype.Type) []SolverError {
	return c.constrain(sub, super, newSeenPairs(), false)
}

// needsResidualWriteBack reports whether a mutable borrow's inner needs an explicit
// contravariant write view in the RefType arm. A mutable borrow makes its inner
// invariant, so both a read view and a write view have to be checked. Some arms derive
// the write view themselves from the mut-context flag, and those need no residual. Four
// arms do:
//
//   - object/object and tuple/tuple, which pin each named field or element the flag marks
//     writable;
//   - tuple/`Array`, which rejects every pair the flag marks writable;
//   - class/class, whose nominal walk dispatches each type argument by the class's
//     mutable-view variance vector;
//   - class/object, which projects the class body and hands the flag to the object arm.
//
// A cross-name class pair is one of those arms. The nominal walk decides `Sub <: Super` on
// the declared `extends` edge, and checkInheritedMembers is what makes that edge stand for
// something. For every member Super declares as writable, it requires Sub to still offer a
// write and to accept every value Super's declaration accepts. A write through `&mut Super`
// therefore lands somewhere Sub admits it, so `&mut Sub <: &mut Super` needs no reverse
// constraint of its own.
//
// Any other inner reaches no such arm, so the whole reverse constraint pins it. That covers
// a type variable and two mismatched kinds.
//
// Both sides are peeled through the transparent wrappers first, so a class or object
// spelled through an alias dispatches the same way as the bare type it names.
func (c *Context) needsResidualWriteBack(sub, sup soltype.Type) bool {
	sub, sup = c.peelTransparent(sub), c.peelTransparent(sup)
	switch sub.(type) {
	case *soltype.ObjectType:
		_, ok := sup.(*soltype.ObjectType)
		return !ok
	case *soltype.TupleType:
		if _, ok := sup.(*soltype.TupleType); ok {
			return false
		}
		_, isArray := c.arrayElem(sup)
		return !isArray
	case *soltype.ClassType:
		switch sup.(type) {
		case *soltype.ClassType, *soltype.ObjectType:
			return false
		}
		return true
	}
	return true
}

// constrainTupleIntoArray constrains a tuple against an instance of `Array` whose element is
// elemT. Each element must fit elemT, and so must every element a `...P` spread contributes,
// which is checked by constraining P against the whole array. An inexact tuple may carry any
// trailing element, so `unknown` must fit elemT as well.
//
// Under a mutable view the pair is rejected outright. A write through `&mut Array<E>` can push
// an element or change the length, which no tuple type admits, so no element choice makes
// `&mut [A, B] <: &mut Array<E>` sound.
func (c *Context) constrainTupleIntoArray(sub *soltype.TupleType, super, elemT soltype.Type, seen *seenPairs, mutCtx bool) []SolverError {
	if mutCtx {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
	}
	var errs []SolverError
	for _, elem := range sub.Elems {
		if spread, ok := elem.(*soltype.RestSpreadType); ok {
			errs = append(errs, c.constrain(spread.Operand, super, seen, false)...)
			continue
		}
		errs = append(errs, c.constrain(elem, elemT, seen, false)...)
	}
	if sub.Inexact {
		errs = append(errs, c.constrain(&soltype.UnknownType{}, elemT, seen, false)...)
	}
	return errs
}

// constrainBorrowedFieldRead reads each property req names off the pointee of sub, a borrow
// with a lifetime, and constrains each read into the property's variable in req. It returns
// ok=false when the pointee is not an object, a class instance, a type variable, or a union
// of those. With skipMissing set, a property the pointee lacks is skipped rather than
// reported.
func (c *Context) constrainBorrowedFieldRead(sub *soltype.RefType, req *soltype.ObjectType, seen *seenPairs, skipMissing bool) ([]SolverError, bool) {
	inner := c.peelTransparent(sub.Inner)
	// A union pointee is read member by member under the same borrow. Each member's read
	// joins into the property's variable.
	if union, ok := inner.(*soltype.UnionType); ok {
		var errs []SolverError
		for _, member := range union.Types {
			ri, ok := member.(soltype.RefInner)
			if !ok {
				return nil, false
			}
			memberErrs, ok := c.constrainBorrowedFieldRead(&soltype.RefType{Mut: sub.Mut, Lt: sub.Lt, Inner: ri}, req, seen, skipMissing)
			if !ok {
				return nil, false
			}
			errs = append(errs, memberErrs...)
		}
		return errs, true
	}
	// A pointee whose shape is not known yet is read off each lower bound it gains.
	if v, ok := inner.(*soltype.TypeVarType); ok {
		return c.constrainBorrowedVarFieldRead(sub, v, req, seen), true
	}
	// A type parameter's skolem is read through its upper bound under the same borrow, since
	// every type the parameter stands for has the bound's members. `x.n()` off `x: &T` with
	// `T: A` reads `n` from `&A`. A skolem with no upper bound exposes no members.
	if sk, ok := inner.(*soltype.SkolemType); ok {
		upper, ok := sk.Upper.(soltype.RefInner)
		if !ok {
			return nil, false
		}
		return c.constrainBorrowedFieldRead(&soltype.RefType{Mut: sub.Mut, Lt: sub.Lt, Inner: upper}, req, seen, skipMissing)
	}
	// A class instance is read through its body, projected at the instance's arguments so a
	// field typed `T` reads as the argument. Any other pointee is left to the caller, which
	// reports the borrow as escaping.
	obj, ok := c.readCarrierObject(inner)
	if !ok {
		return nil, false
	}
	var errs []SolverError
	for _, elem := range req.Elems {
		want := elem.(*soltype.PropertyElem)
		prop, found := obj.Prop(want.Name)
		if !found && skipMissing {
			continue
		}
		// A field holding an object, a tuple, a class instance, or an owned `mut` cell reads
		// as a borrow bounded by sub's lifetime, so `x.inner` off `x: &C` cannot outlive `x`.
		// fieldReadBorrow applies the same rule to a member read off an annotated borrow.
		var read soltype.Type
		if found {
			read = borrowedFieldType(prop.Type, sub)
		}
		// A missing property, and a field such as a `number` that is copied rather than
		// borrowed, go through the ordinary object arm. It reports the missing property or
		// reads the field as declared.
		if read == nil {
			single := &soltype.ObjectType{Elems: []soltype.ObjTypeElem{want}, Inexact: true}
			errs = append(errs, c.constrain(obj, single, seen, false)...)
			continue
		}
		if prop.Optional {
			read = &soltype.UnionType{Types: []soltype.Type{read, &soltype.UndefinedType{}}}
		}
		errs = append(errs, c.constrain(read, want.Type, seen, false)...)
	}
	return errs, true
}

// constrainBorrowedVarFieldRead reads a field-read requirement off sub, a borrow whose pointee
// v is still a type variable. Each property is read off every concrete lower bound v has now,
// and off every one it gains later. A property's value is the union of those reads, so a v
// that never gains a concrete lower bound reads as `never`.
//
// v is also constrained against the requirement's shape, with a fresh variable standing for
// each property. The shape reports any property a lower bound lacks, and it reads each lower
// bound the ordinary way.
func (c *Context) constrainBorrowedVarFieldRead(sub *soltype.RefType, v *soltype.TypeVarType, req *soltype.ObjectType, seen *seenPairs) []SolverError {
	shapeElems := make([]soltype.ObjTypeElem, len(req.Elems))
	for i, elem := range req.Elems {
		shapeElems[i] = &soltype.PropertyElem{Name: elem.(*soltype.PropertyElem).Name, Type: c.freshVar(v.Level)}
	}
	shape := &soltype.ObjectType{Elems: shapeElems, Inexact: true}
	// The lower bounds v has now are read here. Any bound added after the read is recorded
	// is read by the variable arm of constrain, so the two sets do not overlap.
	existing := v.LowerBounds
	read := borrowedRead{borrow: sub, req: req, shape: shape}
	c.addBorrowedRead(v, read)
	errs := c.constrain(v, shape, seen, false)
	for _, lb := range existing {
		errs = append(errs, c.readThroughLowerBound(read, v, lb, seen)...)
	}
	return errs
}

// readThroughLowerBound reads r's requirement off lb, a lower bound of pointee, the variable
// r is recorded against. An object or class instance is read under r's borrow, skipping a
// property lb lacks. A variable lower bound takes r as its own pending read, so each concrete
// bound it has or gains is read too.
func (c *Context) readThroughLowerBound(r borrowedRead, pointee *soltype.TypeVarType, lb soltype.Type, seen *seenPairs) []SolverError {
	return c.readThroughBound(r, lb, seen, set.FromSlice([]*soltype.TypeVarType{pointee}))
}

// readThroughBound is readThroughLowerBound with visited holding the variables that already
// hold r, so a cycle among variable lower bounds is walked once.
//
// A union lower bound with a `null` or `undefined` member falls back to the shape's property
// variables, so its fields read as declared rather than as borrows. Optional chaining will
// produce such bounds, and #1888 tracks stripping the nullish members before the read.
func (c *Context) readThroughBound(r borrowedRead, lb soltype.Type, seen *seenPairs, visited set.Set[*soltype.TypeVarType]) []SolverError {
	// A variable lower bound comes from a negative extrusion, which makes the fresh variable
	// a lower bound of the pointee without making the pointee its upper bound. A concrete
	// bound reaching the fresh variable later never reaches the pointee, so the variable
	// keeps the read itself.
	if v, isVar := lb.(*soltype.TypeVarType); isVar {
		if visited.Contains(v) {
			return nil
		}
		visited.Add(v)
		c.addBorrowedRead(v, r)
		var errs []SolverError
		for _, nested := range v.LowerBounds {
			errs = append(errs, c.readThroughBound(r, nested, seen, visited)...)
		}
		return errs
	}
	if ri, ok := lb.(soltype.RefInner); ok {
		if errs, ok := c.constrainBorrowedFieldRead(&soltype.RefType{Mut: r.borrow.Mut, Lt: r.borrow.Lt, Inner: ri}, r.req, seen, true); ok {
			return errs
		}
	}
	// The borrow rule cannot read a lower bound such as a borrow, an intersection, or a union
	// with `null`. The shape constraint has already read it the ordinary way and reported its
	// errors, so its property variables are passed on to the read.
	var errs []SolverError
	for i, elem := range r.req.Elems {
		errs = append(errs, c.constrain(r.shape.Elems[i].(*soltype.PropertyElem).Type, elem.(*soltype.PropertyElem).Type, seen, false)...)
	}
	return errs
}

// borrowedFieldType returns the type a field of type field reads as through borrow, or nil
// for a field that reads as declared. An object, tuple, class instance, alias, or
// generator reads as a borrow bounded by borrow's lifetime. A union reads member by
// member. A field holding an immutable borrow reads as declared. A field holding a mutable
// borrow is reborrowed immutably whatever borrow's own mutability, so an immutable borrow
// never lends a write.
func borrowedFieldType(field soltype.Type, borrow *soltype.RefType) soltype.Type {
	switch f := field.(type) {
	case *soltype.RefType:
		if f.Mut {
			return &soltype.RefType{Mut: false, Lt: f.Lt, Inner: f.Inner}
		}
	case *soltype.ObjectType, *soltype.TupleType, *soltype.ClassType, *soltype.AliasType, *soltype.GeneratorType:
		return &soltype.RefType{Mut: borrow.Mut, Lt: borrow.Lt, Inner: f.(soltype.RefInner)}
	case *soltype.UnionType:
		members := make([]soltype.Type, len(f.Types))
		changed := false
		for i, member := range f.Types {
			members[i] = member
			if read := borrowedFieldType(member, borrow); read != nil {
				members[i] = read
				changed = true
			}
		}
		if changed {
			return &soltype.UnionType{Types: members}
		}
	}
	return nil
}

// peelTransparent resolves t through the wrappers that merely name another type, an alias
// and a recursive μ-knot, so a caller dispatching on t's kind sees the type the name
// stands for. The unwrap is bounded by maxUnwrapDepth, since an alias whose body names
// itself would otherwise spin.
func (c *Context) peelTransparent(t soltype.Type) soltype.Type {
	for range maxUnwrapDepth {
		switch ty := t.(type) {
		case *soltype.AliasType:
			t = c.expandAlias(ty)
		case *soltype.RecursiveType:
			t = unfoldRecursive(ty)
		default:
			return t
		}
	}
	return t
}

// evalTypeOperator evaluates the outermost transparent type operator of t to the type it stands
// for, so constrain can check a constraint against that while the stored residual keeps its name.
// An alias expands to its body, a μ-knot unfolds one level, a `typeof` query resolves to the value's
// type, a `keyof` reduces to its key set, an indexed access `T[K]` reduces to the type at that key,
// a conditional selects
// its Then or Else branch, a mapped type emits one field per key, a template literal reduces to the
// union of string literals its interpolations produce, an intrinsic string operator such as
// `Uppercase<T>` reduces over its string-literal operand, and a tuple carrying a `...P` spread
// splices its operand tuples into a plain tuple. A plain tuple is a structural type
// constrain decomposes, not an operator, so it reports ok=false. The returned errs carry any
// diagnostic the reduction produced — an unknown object key or an out-of-range tuple index — for
// constrain to surface at the constraint site. It reports ok=false for any other type, and for a
// reduced operator that does not fully ground — a `keyof T`, `T[K]`, `{[K]: V for K in Keys}`, or
// `[...T, x]` over a type parameter, or an expanding alias whose reduction is truncated to a
// residual that would re-expand without bound — which stays inert.
func (c *Context) evalTypeOperator(t soltype.Type, seen *seenPairs) (soltype.Type, []SolverError, bool) {
	switch t := t.(type) {
	case *soltype.AliasType:
		// An alias whose recursion grows its own argument reaches a fresh instantiation every lap, so
		// unfolding it hands the seen-set a pair no earlier lap reached and nothing closes the
		// comparison. When the tree it denotes is regular all the same, muKnotFor names that tree as a
		// finite μ-knot and the comparison closes on the knot instead. See regular.go.
		//
		// The knot stands in only once this alias is already being unfolded further up the path, which
		// is where a cycle can be. pushUnfoldingAlias explains what waiting buys.
		if c.unfoldingAliases[t.Name] > 0 {
			if knot := c.muKnotFor(t); knot != nil {
				return knot, nil, true
			}
		}
		return c.expandAlias(t), nil, true
	case *soltype.TypeofType:
		return t.Ty, nil, true
	case *soltype.RecursiveType:
		return unfoldRecursive(t), nil, true
	case *soltype.KeyofType, *soltype.IndexType, *soltype.CondType,
		*soltype.TemplateLitType, *soltype.StringIntrinsicType, *soltype.ExactnessType:
		return c.reduceResidual(t, seen)
	case *soltype.TupleType:
		// A plain tuple is handled structurally, not as a transparent operator. Only a residual
		// tuple is reduced here, the positional twin of the ObjectType arm below. A tuple is
		// residual when it carries a `...P` element whose operand may still splice.
		if !tupleHasSpread(t) {
			return nil, nil, false
		}
		e := newTypeEvaluator(c, seen)
		reduced := e.reduce(t)
		// A rest element whose operand grounds splices into the enclosing tuple, leaving a
		// spread-free tuple. One that stays a rest element is inert, so leave it for the structural
		// switch. The check is on the root rather than reduceResidual's containsResidualOp: a
		// spliced tuple grounds even when one of its elements is itself a residual, which reduces
		// where that element is compared. `[...[keyof {c: number}], boolean]` splices to
		// `[keyof {c: number}, boolean]`, and the `keyof` reduces to `"c"` at the position it lands
		// in. Reading the whole tree instead would call that tuple inert and compare it structurally
		// against the value, which rejects a constraint that holds.
		if tup, ok := reduced.(*soltype.TupleType); ok && hasRestSpread(tup.Elems) {
			// A diagnostic still surfaces from a tuple that stayed residual, the same allowance the
			// object arm makes. The caller returns on a non-empty errs without reading the reduced
			// type.
			if len(e.errs) == 0 {
				return nil, nil, false
			}
			return reduced, e.errs, true
		}
		return reduced, e.errs, true
	case *soltype.ObjectType:
		// A plain object is handled structurally, not as a transparent operator. Only a residual
		// object is reduced here, the object twin of the TupleType arm. An object is residual when it
		// carries a `...A` spread whose operand may still merge, or a `[K]: V for K in Keys` member
		// whose key set may still ground.
		if !soltype.HasResidualElem(t.Elems) {
			return nil, nil, false
		}
		e := newTypeEvaluator(c, seen)
		reduced := e.reduce(t)
		// A spread whose operands ground merges to a spread-free object, and a mapped member whose
		// key set grounds becomes the fields it emits. One that stays residual is inert, so leave it
		// for the structural switch. The check is on the root rather than reduceResidual's
		// containsResidualOp: a reduced object grounds even when a field value is itself a residual,
		// which reduces at its own site.
		if obj, ok := reduced.(*soltype.ObjectType); ok && soltype.HasResidualElem(obj.Elems) {
			// A diagnostic still surfaces from an object that stayed residual. An index signature
			// demanding a field at every key of an infinite set is uninhabited whichever way the
			// constraint would have gone, so reporting it does not depend on the object grounding.
			// The caller returns on a non-empty errs without reading the reduced type.
			if len(e.errs) == 0 {
				return nil, nil, false
			}
			return reduced, e.errs, true
		}
		return reduced, e.errs, true
	default:
		return nil, nil, false
	}
}

// condBranchesSatisfy reports whether the Then and Else branches of cond each satisfy super without
// recording a bound on any variable. Each branch is trialled under a discarded probe, so the call
// leaves no bound behind either way. A branch that reads an `infer` capture never satisfies super,
// since nothing constrains against an InferType.
func (c *Context) condBranchesSatisfy(cond *soltype.CondType, super soltype.Type, seen *seenPairs, mutCtx bool) bool {
	for _, branch := range []soltype.Type{cond.Then, cond.Else} {
		// A branch that holds only by binding a variable holds only for the instantiations that
		// binding admits, and the branch may never be the one selected for them.
		if ok, mutated := c.trialMutatesBounds(branch, super, seen, mutCtx); !ok || mutated {
			return false
		}
	}
	return true
}

// distributiveCondUpperBound returns a ground type that holds every value the residual cond can
// reduce to. It applies when cond distributes and its Check is a bounded type parameter. It replaces
// every occurrence of the parameter with the bound and reduces the result, so a bound that is a union
// distributes member by member. For `T: "a" | 1`, `if T : string { T } else { "x" }` gives `"a" | "x"`.
//
// It reports false when cond does not distribute, when its Check has no bound, or when the
// conditional over the bound stays residual or records a diagnostic.
func (c *Context) distributiveCondUpperBound(cond *soltype.CondType, seen *seenPairs) (soltype.Type, bool) {
	if !cond.Distribute {
		return nil, false
	}
	bound, ok := paramUpperBound(cond.Check)
	if !ok {
		return nil, false
	}
	widened := &soltype.CondType{
		Check:      bound,
		Extends:    substituteOccurrences(cond.Extends, cond.Check, bound),
		Then:       substituteOccurrences(cond.Then, cond.Check, bound),
		Else:       substituteOccurrences(cond.Else, cond.Check, bound),
		Distribute: true,
	}
	reduced, errs, ok := c.reduceResidual(widened, seen)
	if !ok || len(errs) > 0 {
		return nil, false
	}
	return reduced, true
}

// paramUpperBound returns the declared bound of a type parameter t, which is the meet of an
// inference variable's upper bounds or a skolem's `Upper`. When that bound is itself a bounded
// type parameter, it follows the chain to the first bound that is not, so `U` in
// `<T: Array<string>, U: T>` gives `Array<string>`. A chain that cycles stops at the parameter
// it reached twice. It returns t and false when t is not a type parameter or carries no bound.
func paramUpperBound(t soltype.Type) (soltype.Type, bool) {
	bound, ok := directParamUpperBound(t)
	if !ok {
		return t, false
	}
	seen := set.NewSet[soltype.Type]()
	seen.Add(t)
	for !seen.Contains(bound) {
		next, ok := directParamUpperBound(bound)
		if !ok {
			break
		}
		seen.Add(bound)
		bound = next
	}
	return bound, true
}

// directParamUpperBound returns the declared bound of a type parameter t without following a
// bound that is another parameter. It returns t and false when t is not a type parameter or
// carries no bound.
func directParamUpperBound(t soltype.Type) (soltype.Type, bool) {
	switch t := t.(type) {
	case *soltype.TypeVarType:
		if len(t.UpperBounds) > 0 {
			return newIntersection(nil, t.UpperBounds), true
		}
	case *soltype.SkolemType:
		if t.Upper != nil {
			return t.Upper, true
		}
	}
	return t, false
}

// reduceResidual reduces a residual operator and reports its value, or ok=false when the reduction
// stays symbolic — an operand that never ground, or an expanding alias truncated to a residual
// that would re-expand without bound. The errs carry any diagnostic the reduction produced. seen is
// the enclosing constraint's cycle-detection set, handed to the evaluator so a conditional's branch
// probe closes a recursive alias through the same guard.
//
// It serves the operators whose value is a single node, where a residual anywhere in the result
// means the operator itself did not settle. The object and tuple arms do not use it, since either
// one grounds while still carrying a residual in a member or an element.
func (c *Context) reduceResidual(t soltype.Type, seen *seenPairs) (soltype.Type, []SolverError, bool) {
	e := newTypeEvaluator(c, seen)
	reduced := e.reduce(t)
	if u, ok := reduced.(*soltype.UnionType); ok {
		// A union grounds even when its tail bound is a residual such as `Uppercase<string>`,
		// the shape `Uppercase<keyof {a: number, ...}>` reduces to. The bound reduces at its own
		// site: constraint solving folds it in as a disjunct and decides a value against it there
		// through the fixed-point test, the same way the object and tuple arms ground with a
		// residual field or element. Only a residual among the named members keeps the union
		// symbolic, since such a member never settled to a value the union can offer.
		if c.anyMemberResidual(u) {
			return nil, nil, false
		}
		return reduced, e.errs, true
	}
	if c.containsResidualOp(reduced) {
		return nil, nil, false
	}
	return reduced, e.errs, true
}

// anyMemberResidual reports whether a named member of u carries an unreduced operator. It reads the
// named members only, since a union's tail bound is allowed to stay residual and reduces where a
// value is decided against it.
func (c *Context) anyMemberResidual(u *soltype.UnionType) bool {
	for _, member := range u.Types {
		if c.containsResidualOp(member) {
			return true
		}
	}
	return false
}

// indexAccessUpperBound returns a ground type that holds every value of the residual access
// `Target[Index]`. It replaces each operand that is a bounded type parameter with its bound and
// reduces the access over the result. `T[number]` for `T: Array<string> | []` gives `string`, and
// `[1, 2, 3][D]` for `D: number` gives `1 | 2 | 3`.
//
// It reports false when neither operand has a bound, or when the access over the bounds stays
// residual or records a diagnostic.
func (c *Context) indexAccessUpperBound(access *soltype.IndexType, seen *seenPairs) (soltype.Type, bool) {
	target, targetBounded := paramUpperBound(access.Target)
	index, indexBounded := paramUpperBound(access.Index)
	if !targetBounded && !indexBounded {
		return nil, false
	}
	widened := &soltype.IndexType{Target: target, Index: index, Inexact: access.Inexact}
	reduced, errs, ok := c.reduceResidual(widened, seen)
	if !ok || len(errs) > 0 {
		return nil, false
	}
	return reduced, true
}

// residualUpperBound returns a ground type that holds every value of the residual operator t,
// through keyofUpperBound for a `keyof` and indexAccessUpperBound for an indexed access. t must be
// a KeyofType or an IndexType. It reports false when the operator has no such bound.
func (c *Context) residualUpperBound(t soltype.Type, seen *seenPairs) (soltype.Type, bool) {
	if keyof, ok := t.(*soltype.KeyofType); ok {
		return c.keyofUpperBound(keyof, seen)
	}
	return c.indexAccessUpperBound(t.(*soltype.IndexType), seen)
}

// keyofUpperBound returns `keyof` reduced over the union of the lower bounds of α, for a residual
// `keyof α` whose operand α is a non-rigid inference variable.
//
// It reports false when the operand is not such a variable, when the variable has no lower
// bounds, or when the reduction stays residual or records a diagnostic.
func (c *Context) keyofUpperBound(keyof *soltype.KeyofType, seen *seenPairs) (soltype.Type, bool) {
	operand, ok := keyof.Operand.(*soltype.TypeVarType)
	if !ok || operand.Rigid != nil || len(operand.LowerBounds) == 0 {
		return nil, false
	}
	widened := &soltype.KeyofType{
		Operand: newUnion(c, operand.LowerBounds),
		Inexact: keyof.Inexact,
	}
	reduced, errs, ok := c.reduceResidual(widened, seen)
	if !ok || len(errs) > 0 {
		return nil, false
	}
	return reduced, true
}

// keysObject returns an inexact object with an `unknown` property at each key t names, and
// false when t is not one key or a union of keys. A key is a string literal, a number literal,
// or a unique symbol, named the way a mapped type names the field it emits. `"a" | 0` gives
// `{a: unknown, 0: unknown, ...}`.
func (c *Context) keysObject(t soltype.Type) (*soltype.ObjectType, bool) {
	keys := []soltype.Type{t}
	if u, ok := t.(*soltype.UnionType); ok {
		keys = u.Types
	}
	elems := make([]soltype.ObjTypeElem, 0, len(keys))
	for _, k := range keys {
		name, ok := c.mappedKeyName(k)
		if !ok {
			return nil, false
		}
		elems = append(elems, &soltype.PropertyElem{Name: name, Type: &soltype.UnknownType{}})
	}
	return &soltype.ObjectType{Elems: elems, Inexact: true}, true
}

// maxUnwrapDepth caps how many type operators constrain may evaluate along one constraint path.
// Almost every unwrap chain is a handful of steps and settles on its own. Three rules already close
// the recursive ones: the reflexive shortcut settles a comparison between the same alias
// instantiation, erasing the arguments of phantom parameters brings two instantiations that denote
// one type under that shortcut, and the seen-set settles a comparison whose pairs repeat, which is
// every regular recursive alias. What is left is a comparison between two instantiations of a
// productive but non-regular alias whose parameter does reach the type it denotes,
// `Nest<number> <: Nest<string>` for `type Nest<T> = {here: T, deeper: Nest<{b: T}>}`. That one
// reaches a pair no earlier lap reached on every lap, so nothing closes it and the walk has no
// finite answer to find. This budget stops it with an ExpansionLimitError.
//
// It is the constrain-side twin of the evaluator's maxExpandDepth and carries the same value, since
// both bound expansion along a single path. It shares that budget's one false rejection too. An
// alias chain longer than the limit does settle, and is cut off anyway. Such a chain is
// pathological, and raising the limit to admit it would make every non-regular comparison that much
// more expensive to cut off, so ExpansionLimitError names the chain as one of the two shapes that
// reach it. The deepest unwrap chain across the test suite that is neither divergent nor a
// deliberately long chain is a few dozen.
const maxUnwrapDepth = 200

// constrainUnwrapped recurses on a constraint after evalTypeOperator replaced one side with the
// type its outermost operator stands for, counting the step against the caller's unwrap budget. The
// count is restored when the call returns, so it measures the current path rather than the run.
// A caller checks the budget itself before calling, while it still holds the pair a budget error
// should name.
func (c *Context) constrainUnwrapped(sub, super soltype.Type, seen *seenPairs, mutCtx bool) []SolverError {
	c.unwrapDepth++
	errs := c.constrain(sub, super, seen, mutCtx)
	c.unwrapDepth--
	return errs
}

// pushUnfoldingAlias records that ref is being unfolded, and popUnfoldingAlias clears the record.
// A caller brackets the constraint its unfolding produced between the two, so the record describes
// the current path. They are the alias twin of constrainUnwrapped's own depth count, and a caller
// with an operand that is not an alias reference skips them entirely.
//
// evalTypeOperator reads the record to decide whether to hand constrain the alias's μ-knot in place
// of its expansion. Substituting a knot at the first unfolding would work too, but it would put the
// knot everywhere the expansion goes, including the value types a member read pulls out and records
// as a bound. `mk().b` over `type H<T> = {a: keyof T, b: H<{c: T}>}` would then infer
// `μX0.{a: "c", b: X0}` where it used to infer `H<{c: {c: number}}>`. A knot is only ever needed to
// close a cycle, and a cycle takes at least two unfoldings, so waiting for the second one keeps the
// alias name on everything the first one produces.
func (c *Context) pushUnfoldingAlias(ref *soltype.AliasType) {
	if c.unfoldingAliases == nil {
		c.unfoldingAliases = map[string]int{}
	}
	c.unfoldingAliases[ref.Name]++
}

// popUnfoldingAlias drops one unfolding of ref, removing the entry once the last one is done so the
// map holds only the aliases the current path is inside.
func (c *Context) popUnfoldingAlias(ref *soltype.AliasType) {
	if c.unfoldingAliases[ref.Name]--; c.unfoldingAliases[ref.Name] == 0 {
		delete(c.unfoldingAliases, ref.Name)
	}
}

// constrain asserts sub <: super. mutCtx (PR 14) is the deep-mut context flag: true
// inside a mutable borrow's inner, where the object/tuple arms treat each named
// field as invariant rather than covariant. The RefType arm sets it from the target
// borrow's mutability, the object/tuple arms propagate it, and the function and
// promise arms reset it since each carries its own annotation context.
func (c *Context) constrain(sub, super soltype.Type, seen *seenPairs, mutCtx bool) []SolverError {
	// A `Self` is resolved at the receiver's class by every path that reads a class member, so
	// one reaching here belongs to a member no receiver was known for. Read it as the class it
	// was declared in, which is what `Self` means until a receiver settles it. Falling through
	// instead would leave it with no arm at all and report a constraint against a type the
	// diagnostic cannot name.
	sub, super = unwrapSelf(sub), unwrapSelf(super)
	// An AliasType operand keys on the canonical identity formed from the alias and its
	// arguments rather than on its raw pointer, so two structurally-equal instances of a
	// generic recursive alias close the cycle. expandAlias substitutes arguments into a fresh
	// node each unfold, so a raw pointer key would see a new List<number> every lap and
	// diverge. Every other operand is its own key.
	key := constraintKey{c.aliasKey(sub), c.aliasKey(super), mutCtx}
	// Two references to one alias instantiation denote one type, and subtyping is reflexive, so the
	// constraint holds with no expansion at all. This is the rule that decides a comparison between
	// recursive aliases with no finite normal form. Each lap of `type Deep<T> = {a: Deep<{b: T}>}`
	// carries a payload no earlier lap did, first `{b: number}` and then `{b: {b: number}}`. So
	// unfolding `Deep<number> <: Deep<number>` reaches a fresh pair every lap and the seen-set below
	// never closes it, while the canonical identity aliasKey builds settles it in one step. That
	// identity erases the arguments of parameters no instantiation's type depends on, so it also
	// settles `Deep<number> <: Deep<string>`, where the two sides are the same infinite tree. Only
	// an alias operand takes the shortcut. Any other type reaching here as both operands is decided
	// by the arms below without unfolding anything, so the shortcut would save nothing.
	if _, subIsAlias := sub.(*soltype.AliasType); subIsAlias && key.sub == key.super {
		return nil
	}
	// An earlier derivation already settled this pair outright, so replay that verdict.
	if seen.decided.Contains(key) {
		return nil
	}
	// The pair's own derivation is open further up this path. Closing on the assumption that it
	// holds is what lets one recursive type be compared against another without unfolding either
	// forever. Record how shallow the assumed goal is, so every frame between here and that goal
	// learns that its own verdict depends on a goal it does not itself contain.
	if goalDepth, ok := seen.assumed[key]; ok {
		c.shallowestAssumed = min(c.shallowestAssumed, goalDepth)
		return nil
	}
	// Frames add one entry each and pop it on the way back up, so the entry count is this
	// frame's depth on the derivation path.
	depth := len(seen.assumed)
	seen.assumed[key] = depth
	// Take over the running minimum so it measures this derivation alone.
	enclosingShallowest := c.shallowestAssumed
	c.shallowestAssumed = math.MaxInt
	defer func() {
		delete(seen.assumed, key)
		// Every goal this derivation closed on lies at or below its own frame. The derivation
		// therefore contains those goals' derivations too, and its verdict does not depend on
		// what was open around it. A close on a shallower goal leaves the verdict conditional,
		// and the pair is promoted to neither record.
		if c.shallowestAssumed >= depth {
			seen.decided.Add(key)
		}
		// A frame deeper than the root shares its numbering with the frames above it, so what it
		// closed on folds into theirs. A frame at depth 0 was handed a fresh seenPairs instead,
		// which is what a probe starting its own derivation gets. Its depths number a different
		// path, so folding them in would tell the surrounding frames they closed on goals they
		// never saw. Those frames get back exactly what they had.
		if depth > 0 {
			c.shallowestAssumed = min(enclosingShallowest, c.shallowestAssumed)
		} else {
			c.shallowestAssumed = enclosingShallowest
		}
	}()

	// Error-recovery sentinel (PR8): an ErrorType operand carries an
	// already-reported diagnostic, so it ABSORBS in both directions — the
	// constraint trivially succeeds. Short-circuiting here, ABOVE the structural
	// switch and the variable arms, keeps it out of every bound list, so a
	// reported diagnostic's placeholder never cascades a second, spurious failure
	// (and coalesce / extrude / freshenAbove never see it propagated through
	// bounds). Unlike never (⊥) / unknown (⊤), which are coalesced-output only,
	// ErrorType is a legal constrain input.
	if _, ok := sub.(*soltype.ErrorType); ok {
		return nil
	}
	if _, ok := super.(*soltype.ErrorType); ok {
		return nil
	}

	// A non-productive alias absorbs the same way, and for the same reason. checkProductive already
	// reported that the alias names no type, so unfolding it here could only add a second failure
	// derived from the first. Absorbing before the pre-switch also keeps the walk out of a body
	// whose every lap hands the next another state to expand.
	if c.notProductive(sub) || c.notProductive(super) {
		return nil
	}

	// unknown is the top of the subtype lattice and never the bottom, so a super of
	// unknown or a sub of never succeeds. Both short-circuit above the structural
	// switch and the variable arms, since recording the bound would be the meet or
	// join identity and add nothing. Normalization drops never from unions and
	// unknown from intersections, but a bare never can still reach here as a sub and
	// an annotation's unknown as a super.
	if _, ok := super.(*soltype.UnknownType); ok {
		return nil
	}
	if _, ok := sub.(*soltype.NeverType); ok {
		return nil
	}

	// A value type copies out of a borrow, so a borrow of a variable fills a value-type
	// destination when the variable does. `fn read(p) { return p.x }` returns `&'a T0`, and
	// `read(&b) + 1` checks `T0` against `number`.
	if ref, ok := sub.(*soltype.RefType); ok && ref.Lt != nil && c.copiesOutOfBorrow(super) {
		if inner, ok := ref.Inner.(*soltype.TypeVarType); ok {
			return c.constrain(inner, super, seen, false)
		}
	}
	// A value type copies into a borrow of a variable the same way, since it has no storage for
	// the borrow to share. `fn remember(value) { seen.set("last", value) }` takes
	// `&'static T0`, and `remember("a")` checks `"a"` against `T0`. A `&mut T` takes the copy
	// too, since a value type has nothing a write through the borrow could change.
	if ref, ok := super.(*soltype.RefType); ok && ref.Lt != nil && c.copiesOutOfBorrow(sub) {
		if inner, ok := ref.Inner.(*soltype.TypeVarType); ok {
			return c.constrain(sub, inner, seen, false)
		}
	}
	if ref, ok := sub.(*soltype.RefType); ok && ref.Lt != nil {
		if errs, handled := c.constrainBorrowIntoRigid(ref, super, seen); handled {
			return errs
		}
	}

	// A variable constrained against itself is reflexively true, so it records
	// nothing. Without this guard the self-edge `T <: T` lands in the variable's own
	// upper bounds and renders as `fn <T: T>(x: T) -> T`. A generic function whose
	// body flows a parameter straight into a same-typed return annotation, such as
	// `fn id<T>(x: T) -> T { return x }`, constrains the inferred return `T` against
	// the annotated return `T` and hits exactly this.
	if subVar, ok := sub.(*soltype.TypeVarType); ok {
		if superVar, ok := super.(*soltype.TypeVarType); ok && subVar == superVar {
			return nil
		}
	}

	// A rigid type parameter on the sub side stands for every type its bounds allow. It is
	// read as its skolem against a type and stays a variable against a variable, so a skolem
	// that meets a variable is read as its parameter again.
	if sk, ok := sub.(*soltype.SkolemType); ok && sk.Param != nil {
		if _, superIsVar := super.(*soltype.TypeVarType); superIsVar {
			return c.constrain(sk.Param, super, seen, mutCtx)
		}
	}
	if subVar, ok := sub.(*soltype.TypeVarType); ok && subVar.Rigid != nil {
		superVar, superIsVar := super.(*soltype.TypeVarType)
		switch {
		case !superIsVar:
			return c.constrain(c.rigidSkolem(subVar), super, seen, mutCtx)
		case superVar.Rigid == nil:
			return c.constrainRigidParamIntoVar(subVar, superVar, seen, mutCtx)
		default:
			// Two rigid parameters are compared skolem to skolem, so the relation has to
			// follow from the sub side's declared bounds. The arm covers a parameter of
			// one declaration meeting a parameter of an enclosing one, and two parameters
			// of the same declaration. In `(self.key)(x)` with `x: B` and
			// `key: fn (x: U) -> number`, a method's `B` meets its class's `U`. That
			// relation holds for `contains<B: U>` and fails for `contains<B>`. In
			// `fn h<U, T>(t: T) -> U { return t }`, `T` meets its sibling `U` and fails,
			// since the signature states no relation between them.
			return c.constrain(c.rigidSkolem(subVar), c.rigidSkolem(superVar), seen, mutCtx)
		}
	}
	// On the super side, a parameter rigid from below takes a type with no variables in
	// it only as its skolem, so `return 5` against `-> U` is reported at the return. A type
	// with a variable in it is recorded on the parameter as before. That variable may still
	// be inferred to the parameter itself, as an unannotated `p` is by
	// `fn g<U>(u: U, p) -> U { return p }`, and a skolem recorded on it would reach the
	// signature.
	if superVar, ok := super.(*soltype.TypeVarType); ok {
		if superVar.Rigid != nil && superVar.Rigid.FromBelow && len(typeVarsIn(sub)) == 0 {
			return c.constrain(sub, c.rigidSkolem(superVar), seen, mutCtx)
		}
	}

	// An alias, a `typeof` query, a `keyof`, an indexed access `T[K]`, and a conditional are
	// transparent for checking: evaluate the outermost operator to the type it stands for and
	// recurse, so the constraint runs on that while the stored residual keeps its name. This sits
	// above the structural switch, which dispatches on sub and would otherwise reject a concrete sub
	// against an operator super before it could unwrap. When the other side is a variable, fall
	// through to the var arms so the whole operator is recorded as one bound and its name survives on
	// the coalesced binding. A recursive alias closes through the existing seen-set, and an operator
	// that does not fully ground stays inert — see evalTypeOperator — and falls through to its
	// residual arm in the switch.
	if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
		if evaluated, reduceErrs, ok := c.evalTypeOperator(sub, seen); ok {
			// A reduction diagnostic — an unknown key or an out-of-range index — makes the
			// operator malformed, so surface it and stop rather than checking the constraint
			// against the error sentinel the reduction returned.
			if len(reduceErrs) > 0 {
				return reduceErrs
			}
			if c.unwrapDepth >= maxUnwrapDepth {
				return []SolverError{&ExpansionLimitError{Sub: sub, Super: super}}
			}
			if ref, isAlias := sub.(*soltype.AliasType); isAlias {
				c.pushUnfoldingAlias(ref)
				defer c.popUnfoldingAlias(ref)
			}
			return c.constrainUnwrapped(evaluated, super, seen, mutCtx)
		}
	}
	if _, subIsVar := sub.(*soltype.TypeVarType); !subIsVar {
		if evaluated, reduceErrs, ok := c.evalTypeOperator(super, seen); ok {
			if len(reduceErrs) > 0 {
				return reduceErrs
			}
			if c.unwrapDepth >= maxUnwrapDepth {
				return []SolverError{&ExpansionLimitError{Sub: sub, Super: super}}
			}
			if ref, isAlias := super.(*soltype.AliasType); isAlias {
				c.pushUnfoldingAlias(ref)
				defer c.popUnfoldingAlias(ref)
				// An alias that names a category of types reads better in a failure than
				// the union it expands to. `cannot constrain object <: ValueType` says what
				// went wrong where the eight-member union would not.
				if def, ok := c.aliasDef(ref.Name); ok && def.ReportsByName {
					errs := c.constrainUnwrapped(sub, evaluated, seen, mutCtx)
					if hasHardError(errs) {
						return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
					}
					return errs
				}
			}
			return c.constrainUnwrapped(sub, evaluated, seen, mutCtx)
		}
	}

	// A super `keyof v` for an inference variable v stays residual through the step above,
	// since v has no keys of its own yet. Two kinds of sub become an upper bound on v instead:
	//   - A key set holds exactly when v has a member at each key. A call of
	//     `fn pick<T, K: keyof T>(item: T, key: K)` as `pick({name: "a"}, "name")` checks
	//     `"name" <: keyof T0` for its fresh T0, which becomes `T0 <: {name: unknown, ...}`.
	//   - `keyof X` holds when `v <: X`, since a subtype has every key its supertype has.
	//     `pick(u, j)` with `j: J` for `J: keyof U` checks `keyof U <: keyof T0`, which becomes
	//     `T0 <: U`.
	if keyof, ok := super.(*soltype.KeyofType); ok {
		if v, ok := keyof.Operand.(*soltype.TypeVarType); ok && v.Rigid == nil {
			// The bound asks only which keys v has, so it is checked covariantly even under a
			// mutable wrapper.
			if subKeyof, ok := sub.(*soltype.KeyofType); ok {
				return c.constrain(v, subKeyof.Operand, seen, false)
			}
			if obj, ok := c.keysObject(sub); ok {
				return c.constrain(v, obj, seen, false)
			}
		}
	}

	// An indexed access whose target or index is a type parameter stays residual through the step
	// above. Every value it denotes is also a value of the same access over the parameter's bound,
	// so that bound access decides the constraint in its place. `T[number] <: number | string` for
	// `T: Array<number | string> | []` holds because the access over the bound reduces to
	// `number | string`. This runs ahead of the union-super rule below, which would otherwise
	// compare that whole union against each member of the super on its own.
	//
	// A `keyof α` over an inference variable stays residual through the same step, since α has no
	// solution until coalescing. Its lower bounds give a ground key set that holds every key of
	// `keyof α`, so that key set decides the constraint in its place. In `Object.keys(p)` for
	// `p: {x: number, y: number}`, the call instantiates `keyof T` with a variable whose lower
	// bound is `p`'s type, and `keyof α <: "x" | "y"` holds because the key set of that bound is
	// `"x" | "y"`. The check stays valid as α gains bounds. A later lower bound widens the union,
	// and `keyof` of a wider union is a smaller key set, so a constraint that held still holds.
	//
	// A super that carries a residual of its own skips this step. Such a super may be the operator
	// itself, as a `T[number]` return type is, and only the inert residual arm in the structural
	// switch matches that by identity.
	switch sub.(type) {
	case *soltype.IndexType, *soltype.KeyofType:
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar && !c.containsResidualOp(super) {
			if bound, ok := c.residualUpperBound(sub, seen); ok {
				if c.unwrapDepth >= maxUnwrapDepth {
					return []SolverError{&ExpansionLimitError{Sub: sub, Super: super}}
				}
				return c.constrainUnwrapped(bound, super, seen, mutCtx)
			}
		}
	}

	// M6 PR2 pre-switch lattice block. The structural switch below dispatches
	// on sub and several arms return early on a non-variable super (the
	// RefType arm most importantly), so a union/intersection super has to be
	// matched here or it would be intercepted as a concrete-non-var demand
	// before the lattice rule could fire. A variable on the deciding side
	// falls through to the var arms instead of decomposing, so the whole
	// union/intersection is recorded as one bound.

	if errs, handled := c.constrainDistributedBorrow(sub, super, seen, mutCtx); handled {
		return errs
	}

	// (A | B) <: super ⟹ A <: super AND B <: super. When super is a TypeVar, fall through to
	// the superVar arm so the whole union is recorded as one lower bound on the var.
	if subU, ok := sub.(*soltype.UnionType); ok {
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			// M5 D4: a field-read or destructure requirement against a union reads the
			// property per member rather than demanding it on every member. When it
			// applies, this yields `T | undefined` instead of failing on the first
			// member that lacks the field.
			if errs, ok := c.constrainUnionFieldRead(subU, super, seen, mutCtx); ok {
				return errs
			}
			var errs []SolverError
			for _, m := range subU.Types {
				errs = append(errs, c.constrain(m, super, seen, mutCtx)...)
			}
			return errs
		}
	}

	// sub <: (A & B) ⟹ sub <: A AND sub <: B. When sub is a TypeVar, fall
	// through to the subVar arm so the whole intersection is recorded as one
	// upper bound on the var.
	if supI, ok := super.(*soltype.IntersectionType); ok {
		if _, subIsVar := sub.(*soltype.TypeVarType); !subIsVar {
			var errs []SolverError
			for _, m := range supI.Types {
				errs = append(errs, c.constrain(sub, m, seen, mutCtx)...)
			}
			return errs
		}
	}

	// A complement on either side is decided by the normal-form layer, which is the
	// only rule that reads one. Moving `~T` across the `<:` turns it into an ordinary
	// meet or join, so `5 <: ~string` holds through `5 ∩ string` being uninhabited
	// while `5 <: ~number` fails. A variable operand falls through to the var arms
	// instead, so `α <: ~T` records the whole complement as one upper bound and keeps
	// it on the coalesced binding.
	if isNegation(sub) || isNegation(super) {
		_, subIsVar := sub.(*soltype.TypeVarType)
		_, superIsVar := super.(*soltype.TypeVarType)
		if !subIsVar && !superIsVar {
			return c.constrainNF(sub, super, seen, mutCtx).errs
		}
	}

	// sub <: (A | B) ⟹ the normal-form layer decides it. Normalizing the union fuses
	// the members a single atom denotes, so the decision runs on those atoms rather
	// than on what the source wrote, and a choice among several atoms is trialled in
	// specificityOrder. That order ranks a variable below every concrete, so a
	// concrete atom is tried before a bare TypeVar member and a var member is a
	// last-resort catch-all rather than a speculative first pin. `5 <: (T | number)`
	// commits `number` and never touches T. `"hi" <: (T | number)` finds no concrete
	// match and falls through to `"hi" <: T`, recording "hi" as T's lower bound.
	if supU, ok := super.(*soltype.UnionType); ok {
		if _, subIsVar := sub.(*soltype.TypeVarType); !subIsVar && len(supU.Types) > 0 {
			decision := c.constrainNF(sub, super, seen, mutCtx)
			if !hasHardError(decision.errs) {
				// The decision carries any warning a nested trial emitted. Propagate it so a
				// nested ambiguous union is not silently swallowed.
				diags := decision.errs
				// A committed bare type-variable member pins that var to sub. Tag it so a
				// later constraint that forces an incompatible bound onto the var can name
				// the union choice that pinned it. The tag is about a member the user wrote,
				// so a variable the decision reached by some other route does not earn one.
				for _, committed := range decision.committed {
					if member, ok := writtenMember(supU, committed); ok {
						if v, isVar := member.(*soltype.TypeVarType); isVar {
							c.tagUnionCommit(v, supU)
						}
					}
				}
				// When another member would also match while binding an inference variable,
				// the committed choice is ambiguous. Warn at the union so the user can
				// annotate rather than depend on specificity order. A decision that had to
				// choose more than once made no single choice to call ambiguous.
				if len(decision.committed) == 1 {
					if alt := c.ambiguousAlternate(sub, supU, decision.committed[0], seen, mutCtx); alt != nil {
						diags = append(diags, &AmbiguousUnionCommitWarning{
							Union: supU, Committed: decision.committed[0], Alternate: alt,
						})
					}
				}
				return diags
			}
			// No member admits a skolem on its own, but its declared bound may fit the union
			// as a whole. `T <: number | string` holds for `T: number | string`, although
			// `T` is neither a `number` nor a `string`.
			if sk, ok := sub.(*soltype.SkolemType); ok && sk.Upper != nil {
				if !hasHardError(c.trialUnderProbeSeen(sk.Upper, super, seen.Clone())) {
					return c.constrain(sk.Upper, super, seen, mutCtx)
				}
			}
			// An immutable borrow of a type parameter fits the union the same way, through a borrow
			// of the parameter's bound. `&T <: &P | &Q` holds for `T: P | Q`. A `&mut T` does not,
			// since a write through it could store a value T does not hold.
			if ref, ok := sub.(*soltype.RefType); ok && !ref.Mut {
				if bound, ok := c.borrowOfBound(ref); ok && !hasHardError(c.trialUnderProbeSeen(bound, super, seen.Clone())) {
					return c.constrain(bound, super, seen, mutCtx)
				}
			}
			// No member of a union of borrows admits a borrow of a variable that holds values of
			// several members, but the borrow of the whole union may.
			if ref, ok := sub.(*soltype.RefType); ok && ref.Lt != nil && isFreeVar(ref.Inner) {
				if whole, ok := wholeBorrow(super); ok && !hasHardError(c.trialUnderProbeSeen(ref.Inner, whole.Inner, seen.Clone())) {
					errs, _ := c.constrainVarToWholeBorrow(ref, super, seen, mutCtx)
					return errs
				}
			}
			// No candidate holds, the var members included, and the decomposition's own
			// diagnostics are dropped for one that names the union the user wrote. Promote
			// a BorrowEscapeError when sub's peeled inner still satisfies the union; else
			// emit the generic error.
			if ref, ok := sub.(*soltype.RefType); ok && ref.Lt != nil {
				if !hasHardError(c.trialUnderProbeSeen(ref.Inner, super, seen.Clone())) {
					return []SolverError{&BorrowEscapeError{Sub: ref, Super: super}}
				}
			}
			// A function that fits a member except for its lifetime fails only on the
			// lifetime, so it is checked against the union as if it held no borrow and
			// reported as kept for 'static, the way a lone 'static slot reports it.
			if ft, ok := sub.(*soltype.FuncType); ok && !isStaticFuncLt(ft.Lt) {
				freed := *ft
				freed.Lt = nil
				if member := c.staticFuncMember(&freed, supU); member != nil {
					errs := c.constrain(&freed, super, seen, mutCtx)
					c.constrainLt(ft.Lt, soltype.Static)
					return append(errs, &FuncKeptForStaticError{Sub: ft, Super: member})
				}
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
		}
	}

	// A skolem on the super side admits a type through its declared lower bound. `where T: B`
	// promises that every instantiation of B is a supertype of T, so a T, or anything below
	// T, is a B. The bound is tried under a probe and taken only when it holds. When it does
	// not, the arms below decide the pair. They still admit the skolem itself, a sibling
	// whose own upper bound reaches it, as `U` does in `<B, U: B> where number: B`, and an
	// intersection naming it. Anything else they report against B rather than against the
	// bound. A variable sub records the skolem as a bound in the variable arm below.
	if sup, ok := super.(*soltype.SkolemType); ok && sup.Lower != nil {
		if _, subIsVar := sub.(*soltype.TypeVarType); !subIsVar {
			if !hasHardError(c.trialUnderProbeSeen(sub, sup.Lower, seen.Clone())) {
				return c.constrain(sub, sup.Lower, seen, mutCtx)
			}
		}
	}

	// `function` admits every value that can be called. A sub of any other kind falls
	// through to the structural switch, which rejects it.
	if _, ok := super.(*soltype.FunctionTopType); ok && isCallableShape(sub) {
		return nil
	}

	// Structural cases first; fall through to the variable cases when a side
	// that didn't match here is a TypeVarType.
	switch sub := sub.(type) {
	case *soltype.PrimType:
		if sup, ok := super.(*soltype.PrimType); ok {
			if sup.Prim == sub.Prim {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if errs, handled := c.constrainThroughWrapper(sub, super, seen, mutCtx); handled {
			return errs
		}
	case *soltype.LitType:
		if sup, ok := super.(*soltype.LitType); ok {
			if sub.Equal(sup) {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if sup, ok := super.(*soltype.PrimType); ok {
			if primOf(sub.Lit) == sup.Prim {
				return nil // a literal is a subtype of its primitive
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if sup, ok := super.(*soltype.StringIntrinsicType); ok {
			return c.constrainStrLitToStringIntrinsic(sub, sup)
		}
		if sup, ok := super.(*soltype.TemplateLitType); ok {
			return c.constrainStrLitToTemplateLit(sub, sup)
		}
		if sup, ok := super.(*soltype.RegexType); ok {
			return c.constrainStrLitToRegex(sub, sup, seen, mutCtx)
		}
		if errs, handled := c.constrainThroughWrapper(sub, super, seen, mutCtx); handled {
			return errs
		}
	case *soltype.SkolemType:
		// A skolem is a subtype of the same skolem and of its declared upper bound, so an
		// unconstrained `T` fails against `number` or a distinct `U`, while a `<U: T>` skolem
		// satisfies `T`. When super is a var the case falls through to the superVar arm, which
		// records the skolem as a lower bound so it propagates through the var. A union super
		// is handled by the exists rule above, so `T <: T | number` succeeds before here.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			if sup, ok := super.(*soltype.SkolemType); ok && sub.ID == sup.ID {
				return nil
			}
			if sub.Upper != nil {
				return c.constrain(sub.Upper, super, seen, mutCtx)
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
		}
	case *soltype.FuncType:
		if sup, ok := super.(*soltype.FuncType); ok {
			// sup is the function type sub flows into, which types the parameters a closure
			// leaves unannotated.
			c.noteFuncChecked(sub)
			// Higher-rank subtyping: skolemize a super quantifier, instantiate a sub one, then
			// re-enter. Contravariant param recursion swaps the sides, so polarity needs no flag.
			if quantified(sup) {
				return c.constrain(sub, c.skolemizeFuncBinder(sup), seen, mutCtx)
			}
			if quantified(sub) {
				return c.constrain(c.instantiateFuncBinder(sub, binderLevel(sub)), sup, seen, mutCtx)
			}
			// A function's lifetime is covariant, like a borrow's. A function whose borrows live
			// for the destination's lifetime has to stay valid that long, so the source's
			// lifetime must outlive it. A source whose lifetime is nil or 'static fills any slot.
			//
			// A 'static destination, written `'static fn` or a `fn` with no lifetime outside a
			// signature or a body, holds only a function that borrows nothing shorter than the
			// program. A source that may hold such a borrow is reported there, the way a borrow
			// escapes into an owned slot. The source's lifetime is still bounded by 'static, so
			// a call-only parameter or a signature's lifetime reaching the slot is reported by
			// its own check.
			var funcErrs []SolverError
			switch {
			case isStaticFuncLt(sub.Lt):
			case isStaticFuncLt(sup.Lt):
				c.constrainLt(sub.Lt, soltype.Static)
				funcErrs = append(funcErrs, &FuncKeptForStaticError{Sub: sub, Super: sup})
			default:
				c.constrainLt(sub.Lt, sup.Lt)
			}
			// A tuple-typed rest param on either side expands to one positional param per element,
			// so a written rest param works as a value-level type and not only as a pattern. The
			// unexpanded sub and sup are what a diagnostic reports.
			subX, supX := c.expandTupleRest(sub, seen), c.expandTupleRest(sup, seen)
			// An ABSORBING super rest param at index k stands for the sub params from k on. Two
			// slot types absorb that group: an `infer` hole binds it as one tuple, which is how
			// `Parameters<F>` captures a parameter list, and an `Array<E>` checks each absorbed
			// param against E. Either way the check is contravariant, the orientation the fixed
			// positions use. A written tuple never reaches here, expandTupleRest having split it.
			absorbAt, absorbElem := -1, soltype.Type(nil)
			if k := restIndex(supX); k >= 0 && c.canAbsorbRest(subX, k) {
				slot := supX.Params[k].Type
				if _, isVar := slot.(*soltype.TypeVarType); isVar {
					absorbAt = k
				} else if elem, isArray := c.restSlotElem(slot); isArray {
					absorbAt, absorbElem = k, elem
				}
			}
			errs := funcErrs
			if absorbAt >= 0 {
				if absorbElem != nil {
					for _, p := range subX.Params[absorbAt:] {
						paramT := p.Type
						if p.Rest {
							// A sub rest param takes each of the values past the fixed params
							// as one of its elements.
							paramT, _ = c.restSlotElem(p.Type)
						}
						errs = append(errs, c.constrain(absorbElem, paramT, seen, false)...) // contravariant
					}
				} else {
					gathered := c.gatherRestParams(subX.Params[absorbAt:], subX.Inexact)
					errs = append(errs, c.constrain(supX.Params[absorbAt].Type, gathered, seen, false)...) // contravariant
				}
			}
			// Accept-set subtyping (#677 §4.2.1): read super as a callback parameter. sub <: super
			// iff accept(sub) ⊇ accept(super), so sub must not DEMAND more args than super might
			// supply nor REFUSE a count super might supply. Two EXACT functions have single-point
			// accept-sets, so this subsumes M2's same-arity rule. An arity failure reports itself
			// alone, discarding the absorbed group's errors, and an absorbing super runs the
			// narrowed gate over its fixed prefix instead. The reported counts come off the
			// EXPANDED forms; sub and sup stay written, which is what blame resolution needs.
			loSub, hiSub := acceptSet(subX)
			loSup, hiSup := acceptSet(supX)
			if (absorbAt >= 0 && prefixRequiredCount(subX, absorbAt) > prefixRequiredCount(supX, absorbAt)) ||
				(absorbAt < 0 && (loSub > loSup || hiSub < hiSup)) {
				return []SolverError{&FuncArityMismatchError{
					Sub: sub, Super: sup,
					SubLo: loSub, SubHi: hiSub, SuperLo: loSup, SuperHi: hiSup,
				}}
			}
			// Shared positions are contravariant in the params and covariant in the
			// return. An exact super passes no argument beyond its declared params, so
			// this loop is its complete rule. The lower-bound gate forced any extra sub
			// param to be optional, so it is never passed.
			//
			// An inexact super passes unknown-typed arguments past its arity, so each
			// surplus sub param must accept unknown, contravariantly. For example,
			//
			//	val wide: fn(a: number, b?: number, ...) -> number = ...
			//	val slot: fn(x: number, ...) -> number = wide
			//
			// is rejected, because slot's `...` tail may pass any type at b's position,
			// which b's number cannot accept. A surplus param typed unknown or an
			// inference variable is accepted instead. A function is its own annotation
			// context, so the deep-mut flag resets.
			n := min(len(subX.Params), len(supX.Params))
			if absorbAt >= 0 {
				n = absorbAt // the rest param already covered the positions from absorbAt on
			}
			// A SUB rest param typed `Array<E>` scatters over the super's positions from its index
			// on, the mirror of the absorb above. The synthesized call-shape is the super, so this
			// also checks a call: `g(1, "a")` against `fn (...xs: Array<number>) -> R` checks
			// `"a" <: number`. A super with its own rest param is left to the shared-position walk,
			// which pairs the two slots and compares their element types directly.
			scatterAt, scatterElem := -1, soltype.Type(nil)
			if absorbAt < 0 && !hasRest(supX) {
				if j := restIndex(subX); j >= 0 {
					if elem, isArray := c.restSlotElem(subX.Params[j].Type); isArray {
						scatterAt, scatterElem = j, elem
						n = min(j, len(supX.Params))
					}
				}
			}
			// A SUB rest slot the scatter could not read stands for the super positions from its
			// index on, and declares no element type to check them against, so it is arity-only.
			// That is the same reading the surplus-param loop below gives such a slot. Pairing it
			// with one super position instead would check a single argument against the whole
			// slot: `f(1, "a")` against `fn (...args: [...T, string]) -> R` would ask for
			// `1 <: [...T, string]`, which is neither true nor what the slot means. A super
			// carrying its own rest at that index is a different pairing — two slots compared
			// directly — and stays on the walk.
			if absorbAt < 0 && scatterAt < 0 {
				if j := restIndex(subX); j >= 0 && j < n && !supX.Params[j].Rest {
					n = j
				}
			}
			for i := 0; i < n; i++ {
				errs = append(errs, c.constrain(supX.Params[i].Type, subX.Params[i].Type, seen, false)...) // contravariant
			}
			if scatterAt >= 0 {
				for i := scatterAt; i < len(supX.Params); i++ {
					errs = append(errs, c.constrain(supX.Params[i].Type, scatterElem, seen, false)...) // contravariant
				}
			}
			// An absorbing super has no surplus sub param, since its rest param already stood for
			// every position from absorbAt on.
			if supX.Inexact && absorbAt < 0 {
				unknownT := &soltype.UnknownType{}
				for i := n; i < len(subX.Params); i++ {
					if subX.Params[i].Rest {
						// The scatter above already checked an `Array<E>` rest against every
						// super position. A rest of any other shape declares no element type to
						// check the open tail's arguments against, so it stays arity-only.
						continue
					}
					errs = append(errs, c.constrain(unknownT, subX.Params[i].Type, seen, false)...)
				}
			}
			errs = append(errs, c.constrain(sub.Ret, sup.Ret, seen, false)...) // covariant
			// The throws clause is covariant like the return. A non-throwing sub carries
			// `never`, which constrain short-circuits, so no clause satisfies every super.
			return append(errs, c.constrain(sub.ThrowsOrNever(), sup.ThrowsOrNever(), seen, false)...)
		}
		// A function never fills an object target that names a construct signature. classValue
		// binds every class value to an object carrying a ConstructorElem, so a constructor
		// reaches such a target through the object-against-object arm below and a bare function
		// has no way in. That is what makes `InstanceType<fn (x: number) -> {a: number}>` reduce
		// to `never`, matching TypeScript, while `InstanceType<typeof Point>` still reads the
		// instance off the class value.
	case *soltype.TupleType:
		if elemT, ok := c.arrayElem(super); ok {
			return c.constrainTupleIntoArray(sub, super, elemT, seen, mutCtx)
		}
		if sup, ok := super.(*soltype.TupleType); ok && (c.isVariadicTuple(sub) || c.isVariadicTuple(sup)) {
			if errs, decided := c.constrainVariadicTuple(sub, sup, seen, mutCtx); decided {
				return errs
			}
		}
		if tupleHasSpread(sub) || tupleHasSpread(super) {
			// One side carries an unreduced `...P` spread the pre-switch could not ground and that
			// is not a variadic tail: a spread
			// over a type parameter, or an expanding recursive alias. constrain treats such a tuple
			// inert, the same as the KeyofType/IndexType residuals — it is never decomposed, so two
			// spread-tuples are compatible only when structurally identical. When super is a variable
			// the case falls through to the superVar arm below, which records the whole tuple as one
			// lower bound, keeping the spread symbolic on the coalesced binding.
			if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
				if equalType(sub, super) {
					return nil
				}
				return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
			}
		} else if sup, ok := super.(*soltype.TupleType); ok {
			// Element-wise covariant over the shared prefix. Length tolerance
			// follows the super's exactness. An exact super such as `[A, B]`
			// fixes its length. An inexact super such as `[A, ...]` only
			// requires the sub to be at least as long, the longer <: shorter
			// case the `...` tail permits. The ObjectType width rule has the
			// same shape: an inexact super is width-tolerant.
			if sup.Inexact {
				if len(sub.Elems) < len(sup.Elems) {
					return []SolverError{&TupleLengthMismatchError{Sub: sub, Super: sup}}
				}
			} else {
				if len(sub.Elems) != len(sup.Elems) {
					return []SolverError{&TupleLengthMismatchError{Sub: sub, Super: sup}}
				}
				// An exact super pins its length. An inexact sub whose
				// declared elements happen to match is still rejected, since
				// the open tail could carry extra trailing elements at
				// runtime. Mirrors the ObjectType InexactIntoExactError rule.
				if sub.Inexact {
					return []SolverError{&InexactTupleIntoExactError{Sub: sub, Super: sup}}
				}
			}
			var errs []SolverError
			// Range over sup.Elems, not sub.Elems: an inexact super such as
			// `[A, ...]` lets the sub be longer, so sup is the shorter side.
			// This walks the shared prefix and keeps sup.Elems[i] in bounds.
			for i := range sup.Elems {
				errs = append(errs, c.constrain(sub.Elems[i], sup.Elems[i], seen, mutCtx)...) // covariant read view
				// Inside a mutable wrapper every element is invariant (PR 14): the
				// contravariant write view pins it. Outside one, elements stay covariant.
				if mutCtx {
					errs = append(errs, c.constrain(sup.Elems[i], sub.Elems[i], seen, mutCtx)...)
				}
			}
			return errs
		}
	case *soltype.ObjectType:
		if objectIsResidual(sub) || objectIsResidual(super) {
			// One side is an unreduced residual the pre-switch could not ground. That is an object
			// carrying a `...A` spread over a type parameter or an expanding recursive alias, or one
			// carrying a `[K]: V for K in Keys` member whose key set never ground. constrain treats
			// such an object inert, the same as the spread-tuple and KeyofType/IndexType residuals —
			// it is never decomposed, so two residual objects are compatible only when structurally
			// identical. When super is a variable the case falls through to the superVar arm below,
			// which records the whole object as one lower bound, keeping the residual symbolic on the
			// coalesced binding.
			if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
				if equalType(sub, super) {
					return nil
				}
				return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
			}
		} else if sup, ok := super.(*soltype.FuncType); ok {
			// An object carrying either unnamed callable member is a subtype of the matching
			// function type. A constructor decides when the object carries one, the same
			// member soleCallableSignature reads for a direct call, so a comparison and a
			// call agree on which signature the object answers with.
			if sigs := decidingSignatures(sub); sigs != nil {
				return c.constrain(overloadReadType(sigs), sup, seen, mutCtx)
			}
		} else if sup, ok := super.(*soltype.ObjectType); ok {
			// One ObjectType <: ObjectType rule serves both uses the M2 arm
			// conflated: member-access field SELECTION (the super is an inexact
			// "has at least this field" requirement minted by inferMember) and
			// concrete object <: object SUBTYPING for object-typed params/annotations.
			// The Inexact flag is the split — width tolerance IS inexactness.
			//
			// Depth first: every property the super requires must be present on the
			// sub, matched by name (Prop), and the shared property types are
			// covariant. PropertyElem.Optional makes presence part of the shape, so
			// the loop is presence-aware before recursing on the property type:
			//   - absent on the sub: a MissingPropertyError only when the super
			//     property is REQUIRED; an optional super property may be absent.
			//   - present on both, optional on the sub but required on the super: the
			//     source may omit it, so it cannot fill a required property —
			//     OptionalPropertyError, and skip the covariant type check (the
			//     presence mismatch already rejects the constraint). The exception is
			//     a field-read requirement, which reads the optional property as
			//     `T | undefined` instead of erroring. See fieldRead below.
			//   - otherwise (required<:required, required<:optional, optional<:
			//     optional): covariant on the property type.
			//
			// A field-read or destructure requirement is not a subtyping demand but a read
			// of `sub`'s property into a fresh result variable. Reading an optional property
			// `x?: T` off a single object yields `T | undefined`, matching the union
			// field-read path in constrainUnionFieldRead rather than rejecting the optional
			// source. A read always constrains outside a mutable context, so the mutCtx
			// guard keeps this off the write-back path a `mut` field selection takes.
			fieldRead := !mutCtx && isFieldReadReq(sup)
			var errs []SolverError
			for _, superElem := range sup.Elems {
				// A constructor requirement is satisfied by the source's own constructor,
				// its call signature checked covariantly. This lets a class value flow into
				// an object target that names a call signature. A source with no constructor
				// cannot fill one.
				if superCtor, ok := superElem.(*soltype.ConstructorElem); ok {
					if subCtor, has := sub.Constructor(); has {
						errs = append(errs, c.constrain(overloadReadType(subCtor.Signatures), overloadReadType(superCtor.Signatures), seen, mutCtx)...)
					} else {
						errs = append(errs, missingSignature(sub, sup, superCtor))
					}
					continue
				}
				// A call-signature requirement is the plain-call twin of the constructor
				// one above, satisfied by the source's own call signature checked
				// covariantly. The two are separate members, so a constructor does not
				// fill it.
				//
				// This asks a different question from the FuncType target above. A bare
				// `fn (…) -> T` target asks whether the object is callable as that
				// function, which decidingSignatures answers. An object target naming a
				// call signature asks whether the object carries that member, which is
				// structural. `Date` declares both members, so it fills
				// `fn (n: number) -> Date` and `{fn (n: number) -> string}` and neither
				// of the two crossed.
				if superCall, ok := superElem.(*soltype.CallableElem); ok {
					if subCall, has := sub.Callable(); has {
						errs = append(errs, c.constrain(
							overloadReadType(subCall.Signatures),
							overloadReadType(superCall.Signatures),
							seen, mutCtx)...)
					} else {
						errs = append(errs, missingSignature(sub, sup, superCall))
					}
					continue
				}
				// An index-signature requirement names no single key, so it is checked against every
				// property the sub carries rather than against one member.
				if superIdx, ok := superElem.(*soltype.MappedElem); ok {
					errs = append(errs, c.constrainIntoIndexSignature(sub, sup, superIdx, seen, mutCtx)...)
					continue
				}
				// A method, getter, or setter requirement, carried only by a class value,
				// checks against the sub's member by variance instead of panicking in AsProperty.
				if _, isProp := superElem.(*soltype.PropertyElem); !isProp {
					errs = append(errs, c.constrainObjMember(superElem, sub, sup, seen, mutCtx)...)
					continue
				}
				superProp := soltype.AsProperty(superElem) // every remaining elem is a property
				subProp, ok := sub.Prop(superProp.Name)
				if !ok {
					// A getter answers a read of the name it declares, so it can fill the
					// property requirement in place of a field.
					member, _ := sub.ReadMember(superProp.Name)
					if g, isGetter := member.(*soltype.GetterElem); isGetter && getterReadsAsProperty(g) {
						errs = append(errs, c.constrainGetterIntoProp(g, sub, superProp, seen, mutCtx)...)
						continue
					}
					// A raising getter fills a field-read requirement only when the read that
					// minted it already raised what the getter can throw into the enclosing body.
					// Any other requirement has no place to record the raise. A field read whose
					// read did not raise it falls through and reports the member missing.
					if g, isGetter := member.(*soltype.GetterElem); isGetter && getterBorrowsSelfImmut(g) {
						if !fieldRead {
							errs = append(errs, &RaisingGetterPropertyError{
								Name: superProp.Name, Throws: g.ThrowsOrNever(), Prop: superProp.Type,
							})
							continue
						} else if c.readRaised(sup, g.ThrowsOrNever(), seen) {
							errs = append(errs, c.constrainGetterIntoProp(g, sub, superProp, seen, mutCtx)...)
							continue
						}
					}
				}
				if !ok {
					// A field read of a method yields the method's signature without its
					// receiver, the value a direct `p.m` read yields. A receiver solved after
					// the read takes this path. In `apply(fn (n) { return n.toFixed(2) })`,
					// `n` gains `number` only after the body reads `toFixed`, and the read
					// finds `toFixed` on the body of `Number`. The method is consulted before
					// an index signature, the order a direct read uses.
					//
					// Only a method that takes its receiver as `&self`, or takes none, reads
					// this way. A direct read checks a `&mut self` or `self` method against
					// the receiver's mutability and ownership. This path holds no receiver
					// binding to check, so such a method stays missing.
					if fieldRead {
						member, _ := sub.ReadMember(superProp.Name)
						if method, isMethod := member.(*soltype.MethodElem); isMethod && borrowsSelfImmut(method) {
							errs = append(errs, c.constrain(methodReadType(method), superProp.Type, seen, mutCtx)...)
							continue
						}
					}
					if subIdx, has := c.indexSignatureFor(sub, c.memberKeyType(superProp.Name), seen); has {
						// The sub declares no field under this name, but an index signature whose
						// key set accepts the name supplies it. The key may still be absent at
						// runtime, which makes the signature's contribution optional and puts this
						// on the same three branches as an optional sub property below.
						if fieldRead {
							errs = append(errs, c.constrain(subIdx.Value, superProp.Type, seen, mutCtx)...)
							errs = append(errs, c.constrain(&soltype.UndefinedType{}, superProp.Type, seen, mutCtx)...)
							continue
						}
						if !superProp.Optional {
							errs = append(errs, &OptionalPropertyError{Sub: sub, Super: sup, Name: superProp.Name})
							continue
						}
						errs = append(errs, c.constrain(subIdx.Value, superProp.Type, seen, mutCtx)...)
						continue
					}
					if !superProp.Optional {
						// A method does not fill a property. Codegen binds the receiver of
						// `obj.m` when `m` is typed as a method, so reading one through a
						// property type would lose `this`. A field read reports the member as
						// missing, since it asks for a value and not for a kind of member.
						missing := &MissingPropertyError{Sub: sub, Super: sup, Name: superProp.Name}
						if member, declared := sub.ReadMember(superProp.Name); declared && !fieldRead {
							missing.found = member
						}
						errs = append(errs, missing)
					}
					continue
				}
				if subProp.Optional && !superProp.Optional {
					if fieldRead {
						// Read the optional property as `T | undefined`. The property's type
						// flows into the result var, and undefined joins it because the source
						// may omit the property at runtime.
						errs = append(errs, c.constrain(subProp.Type, superProp.Type, seen, mutCtx)...)
						errs = append(errs, c.constrain(&soltype.UndefinedType{}, superProp.Type, seen, mutCtx)...)
						continue
					}
					errs = append(errs, &OptionalPropertyError{Sub: sub, Super: sup, Name: superProp.Name})
					continue
				}
				errs = append(errs, c.constrain(subProp.Type, superProp.Type, seen, mutCtx)...) // covariant read view
				// Inside a mutable wrapper (PR 14), a writable field is invariant: the
				// contravariant write view below pins it, the per-field write the eager
				// form's constrainWriteBack did. A readonly TARGET needs only the read
				// view, so a wider source can fill it; a readonly SOURCE cannot fill a
				// writable target field, the structural twin of inferMemberAssign's check.
				if mutCtx && !superProp.Readonly {
					if subProp.Readonly {
						errs = append(errs, &ReadonlyFieldSubtypeError{Field: superProp.Name})
						continue
					}
					errs = append(errs, c.constrain(superProp.Type, subProp.Type, seen, mutCtx)...) // contravariant write view
				}
			}
			// One-way exactness (02-design-notes §"Exactness"):
			//   exact <: inexact    ok (width)      inexact <: inexact   ok (width)
			//   exact <: exact      same member set  inexact <: exact     rejected
			// When the super is inexact, width tolerance is the complete rule and the
			// depth loop above is all there is. When the super is exact, the sub may
			// carry no extra properties and may not itself be inexact.
			//
			// An index signature on the super absorbs the keys of its own key set, so a property
			// one of them accepts is not extra. A property no signature accepts still is, which is
			// why `{a: 1}` stays an excess property against `{[J: number]?: boolean}`. An object
			// carrying a signature over `string` absorbs every property name and so tolerates width
			// the way inexactness does.
			if !sup.Inexact {
				if sub.Inexact && len(sup.IndexSignatures()) == 0 {
					errs = append(errs, &InexactIntoExactError{Sub: sub, Super: sup})
				}
				for _, subElem := range sub.Elems {
					// A class value carries an unnamed ConstructorElem and may carry static
					// method, getter, and setter members. None is a named property, so none
					// counts as an extra property against an exact target.
					subProp, ok := subElem.(*soltype.PropertyElem)
					if !ok {
						continue
					}
					// A method, getter, or setter of the super names the property too, and the
					// depth loop checked the property against it.
					if _, ok := sup.Member(subProp.Name); ok {
						continue
					}
					if _, absorbed := c.indexSignatureFor(sup, c.memberKeyType(subProp.Name), seen); absorbed {
						continue
					}
					errs = append(errs, &ExtraPropertyError{Sub: sub, Super: sup, Name: subProp.Name})
				}
			}
			return errs
		}
		// A structural object never satisfies a nominal class target: nominal identity is
		// declared, not structural, so `{x: 0}` is not a Point even when it carries every
		// field. A ClassType super is concrete, so intercept it here rather than letting it
		// fall through to the var arms.
		if sup, ok := super.(*soltype.ClassType); ok {
			return []SolverError{&StructuralIntoClassError{Sub: sub, Super: sup}}
		}
	case *soltype.ClassType:
		switch sup := super.(type) {
		case *soltype.TupleType:
			// `Array<T>` holds any number of values, so it fills a tuple that is all
			// variadic middle, `[...Array<U>]`, and no tuple with a fixed element.
			if elem, isArray := c.arrayElem(sub); isArray {
				if shape, ok := c.shapeOf(sup); ok && shape.rest != nil && shape.minLen() == 0 {
					errs := c.constrain(elem, shape.rest, seen, mutCtx)
					if mutCtx {
						errs = append(errs, c.constrain(shape.rest, elem, seen, mutCtx)...)
					}
					return errs
				}
			}
		case *soltype.ClassType:
			// Nominal: identical name with a per-position argument check, or sub reaches
			// sup transitively through the declared extends graph. The mut-context flag
			// selects the variance vector each argument is dispatched by, so a mutable
			// borrow pins the arguments a write through it can reach and leaves the rest at
			// their immutable-view variance.
			return c.constrainNominal(sub, sup, seen, mutCtx)
		case *soltype.ObjectType:
			// Target-dispatched (m4 plan forward note): a class instance satisfies a
			// structural object target when the target is inexact, or when the class is
			// final so its member set is closed. A non-final instance into an exact target
			// rejects, since a subclass could add members the exact target cannot tolerate.
			// Otherwise project the class body — exact when final, inexact otherwise — and
			// reuse the object arm's width and exactness rules.
			if !sup.Inexact && !sub.Final {
				return []SolverError{&ClassIntoExactObjectError{Sub: sub, Super: sup}}
			}
			body, ok := c.projectClassBody(sub)
			if !ok {
				return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
			}
			errs := c.constrain(body, sup, seen, mutCtx)
			// The projected body has no trace of what the instance's fields borrow, so a
			// `C<'a>` stored as an interface would lose its 'a. This reads the bounds that
			// comparing the members recorded, so it runs after them.
			c.boundHiddenLifetimes(sub, body, sup)
			return errs
		}
		// A ClassType against any other concrete falls through to the var arms below.
	case *soltype.GeneratorType:
		// Yield and Ret are covariant, what the generator hands out; Next is
		// contravariant, the value a caller sends back in through `next(v)`, so the
		// constraint reverses like a function parameter's. A sync Generator and an
		// AsyncGenerator are unrelated, so an async mismatch falls through to the
		// generic CannotConstrainError below, as an unrelated concrete pair does.
		// Each slot is its own annotation context, so the deep-mut flag resets.
		if sup, ok := super.(*soltype.GeneratorType); ok && sub.Async == sup.Async {
			errs := c.constrain(sub.Yield, sup.Yield, seen, false)
			errs = append(errs, c.constrain(sub.Ret, sup.Ret, seen, false)...)
			errs = append(errs, c.constrain(sup.Next, sub.Next, seen, false)...)
			// The raise is covariant, like the return. ThrowsOrNever reads both sides
			// through the nil-is-never collapse, so a generator that cannot raise
			// satisfies one that declares a raise type.
			errs = append(errs, c.constrain(sub.ThrowsOrNever(), sup.ThrowsOrNever(), seen, false)...)
			return errs
		}
	case *soltype.RefType:
		// THE GATE (M4 C2): the single RefType <: RefType rule. The mut-driven inner
		// invariance is the highest-risk encoding in the migration — see the M4 plan.
		if sup, ok := super.(*soltype.RefType); ok {
			// 1. Mutability compatibility: an immutable source cannot fill a mutable
			//    target (writing through the target would mutate a read-only borrow). The
			//    reverse, mut-decay (mut sub, immutable super), is allowed and falls
			//    through to the covariant read view below.
			if !sub.Mut && sup.Mut {
				return []SolverError{&MutabilityMismatchError{Sub: sub, Super: sup}}
			}
			// 2. Inner variance (PR 14): the read view is always covariant; a mutable
			//    target also makes every field it NAMES invariant. That per-field pin is
			//    carried by the mut-context flag, set to sup.Mut here, which the
			//    ObjectType/TupleType arms read to add the contravariant write view. An
			//    INEXACT target tolerates extra source fields while still pinning its
			//    named ones, so `&mut {x, y} <: &mut {x, ...}` SUCCEEDS — the inexact
			//    target names only x — while `&mut {x: 5} <: &mut {x: number}` still
			//    rejects (x invariant) and an EXACT target demands an identical field set.
			//
			//    A literal-typed field like the `5` in `&mut {x: 5}` only arises from an
			//    ANNOTATION. inferMemberAssign builds its requirement with widen(source),
			//    so `obj.x = 5` lowers to `&mut {x: number, ...}`, not `&mut {x: 5, ...}`.
			//
			//    The flag passes `sup.Mut`, equivalent to `sub.Mut && sup.Mut`: the check
			//    above already returned for `!sub.Mut && sup.Mut`, so reaching here with
			//    sup.Mut implies sub.Mut. If that gate is ever weakened, re-gate the flag.
			errs := c.constrain(sub.Inner, sup.Inner, seen, sup.Mut)
			// The arms above only reach the write view when both inners are the same
			// object/tuple kind. Any other inner — a type variable, or two mismatched
			// kinds — needs the whole reverse constraint to stay invariant.
			if sup.Mut && c.needsResidualWriteBack(sub.Inner, sup.Inner) {
				errs = append(errs, c.constrain(sup.Inner, sub.Inner, seen, false)...)
			}
			// 3. Lifetime outlives, covariant (M4 D2). Active now that borrows carry
			//    lifetimes. D1 minted the sort. Each borrow site mints a lifetime:
			//    resolveLifetimeAnn for an `&` annotation and inferBorrow for an
			//    `&p` expression.
			switch {
			case sub.Lt != nil && sup.Lt != nil:
				// Both borrows carry a lifetime. A borrow may only flow somewhere that
				// lives no longer than it does, so the source's lifetime must outlive the
				// destination's.
				c.constrainLt(sub.Lt, sup.Lt)
			case sub.Lt == nil && sup.Lt != nil:
				// An owned source satisfies any borrow destination — no lifetime constraint.
			case sub.Lt != nil && sup.Lt == nil:
				// A borrow flowing into an owned destination escapes its region.
				errs = append(errs, &BorrowEscapeError{Sub: sub, Super: sup})
			}
			return errs
		}
		// RefType <: a concrete non-borrow: peel to the inner. An owned value (Lt nil)
		// satisfies a bare destination; a borrow escaping into an owned destination is a
		// BorrowEscapeError (live in D2). When super is a VARIABLE, fall through to the
		// var arm so the WHOLE borrow is recorded as a bound — peeling there would drop
		// its mutability.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			// A field-read requirement reads through the borrow rather than storing it. An
			// unannotated callback parameter reaches here when a borrow flows into it, as
			// `arr` does in `xs.each(fn (v, arr) { return arr.length })`.
			if req, ok := super.(*soltype.ObjectType); ok && isFieldReadReq(req) {
				if sub.Lt == nil {
					return c.constrain(sub.Inner, super, seen, false)
				}
				if errs, ok := c.constrainBorrowedFieldRead(sub, req, seen, false); ok {
					return errs
				}
			}
			if sub.Lt != nil {
				// Emit BorrowEscapeError only when the peeled inner satisfies super, so
				// being a borrow is the only blocker; otherwise surface the inner's mismatch.
				if innerErrs := c.trialUnderProbe(sub.Inner, super); hasHardError(innerErrs) {
					return innerErrs
				}
				return []SolverError{&BorrowEscapeError{Sub: sub, Super: super}}
			}
			// Peeling an owned value into a bare destination is a covariant read; flag resets.
			return c.constrain(sub.Inner, super, seen, false)
		}
	case *soltype.UndefinedType:
		if _, ok := super.(*soltype.UndefinedType); ok {
			return nil
		}
	case *soltype.UniqueSymbolType:
		// A unique symbol is a subtype of `symbol` the way a literal is a subtype of its
		// primitive, and of another unique symbol only when the two carry one id. A symbol
		// has no written form, so nothing weaker than identity could relate two of them:
		// two declarations of `unique symbol` are two different values however they read.
		if sup, ok := super.(*soltype.UniqueSymbolType); ok {
			if sub.ID == sup.ID {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if sup, ok := super.(*soltype.PrimType); ok {
			if sup.Prim == soltype.SymPrim {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if errs, handled := c.constrainThroughWrapper(sub, super, seen, mutCtx); handled {
			return errs
		}
	case *soltype.RegexType:
		// A regex type is a subtype of `string` the way a string literal is, and of another regex
		// type when the other's pattern matches every string its own does. `/^\d{3}$/` is then a
		// subtype of `/^\d+$/`. A pair Contains cannot decide is rejected.
		if sup, ok := super.(*soltype.RegexType); ok {
			if sub.Source == sup.Source || sup.Pattern.Contains(sub.Pattern) {
				return c.constrainRegexGroups(sup, seen, mutCtx)
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if sup, ok := super.(*soltype.PrimType); ok {
			if sup.Prim == soltype.StrPrim {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
		}
		if errs, handled := c.constrainThroughWrapper(sub, super, seen, mutCtx); handled {
			return errs
		}
	case *soltype.NullType:
		// `null` relates only to itself, the twin of the UndefinedType arm above. It is
		// unrelated to `undefined` and to every data type, matching TypeScript
		// under strict null checks. It still reaches the top of the lattice through the
		// `_ <: unknown` rule. `NonNullable<T>` reduces through this arm. Its probe asks
		// whether `null <: null | undefined`, which walks the union-super arm, and that arm
		// needs one member the sub satisfies.
		if _, ok := super.(*soltype.NullType); ok {
			return nil
		}
	case *soltype.TemplateLitType:
		// A template the pre-switch could not ground to string literals reaches here, such as
		// `on${string}` or `on${T}`. It spells strings whatever its interpolations hold, so it is
		// within `string`, and templateWithin compares it with another template. When super is
		// a variable the case falls through to the superVar arm, as for the operators below.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			if equalType(sub, super) || c.templateWithin(sub, super) {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
		}
	case *soltype.KeyofType, *soltype.IndexType, *soltype.StringIntrinsicType, *soltype.ExactnessType:
		// A residual type-level operator the pre-switch could not ground reaches here: a `keyof T`,
		// `T[K]`, `Uppercase<T>`, or `Exact<T>` over a type parameter, or an expanding
		// recursive alias. constrain treats every such operator inert, neither decomposing nor
		// reducing it, so two residuals are compatible only when structurally identical. A reflexive
		// `keyof T <: keyof T` succeeds without recording any bound, and a residual against any
		// other concrete fails.
		// When super is a variable the case falls through to the superVar arm below, which records the
		// whole residual as one lower bound, keeping the operator symbolic on the coalesced binding. A
		// tuple carrying a `...P` spread is handled inertly in the TupleType arm above, the spread
		// twin of these operators.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			if equalType(sub, super) {
				return nil
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
		}
	case *soltype.CondType:
		// A conditional residual the pre-switch could not ground reaches here: a conditional over a
		// type parameter, whose branch cannot be decided. A conditional against an equal conditional
		// succeeds reflexively without recording a bound. When super is a variable the case falls
		// through to the superVar arm, which records the whole conditional as one lower bound,
		// keeping the operator symbolic on the coalesced binding.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar {
			if equalType(sub, super) {
				return nil
			}
			// Whichever branch the conditional reduces to once its operands ground, the value is one
			// of Then and Else. When both satisfy super outright, the constraint holds for every
			// instantiation, so it need not wait for the reduction. `Omit` in `std:prelude` passes
			// `Exclude<keyof T, K>` to `Pick`'s `K: keyof T` bound this way: its branches `never`
			// and `keyof T` both satisfy `keyof T`.
			if c.condBranchesSatisfy(sub, super, seen, mutCtx) {
				return nil
			}
			// A distributive conditional over a bounded type parameter is also decided by the same
			// conditional over the bound. Every instantiation of the parameter lies within the bound,
			// so the conditional over the bound holds every value the residual can reduce to. For
			// `T: string`, `if T : string { T } else { number }` over the bound reduces to `string`,
			// which satisfies a `string` super although the Else branch alone does not. This is
			// TypeScript's distributive constraint, which it likewise skips for a conditional super.
			if _, superIsCond := super.(*soltype.CondType); !superIsCond {
				if bound, ok := c.distributiveCondUpperBound(sub, seen); ok {
					// The trial matches the branch check above, so a bound that holds only by
					// binding a variable does not satisfy super either.
					if ok, mutated := c.trialMutatesBounds(bound, super, seen, mutCtx); ok && !mutated {
						return nil
					}
				}
			}
			return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
		}
	case *soltype.IntersectionType:
		// (A & B) <: super ⟹ the normal-form layer decides it. Normalizing the
		// intersection fuses the members a single atom denotes, which is what
		// decides an arrow intersection: `((x: number) -> boolean) & ((x: string)
		// -> boolean)` fuses to `(x: number | string) -> boolean` and then meets
		// that target by the ordinary arrow rule, where trialling each written arm
		// on its own rejects it. Stays in the structural switch rather than the
		// pre-switch block because the switch already dispatches on sub, so a
		// lattice sub is matched by its own case here without needing a pre-switch
		// interception. When super is a TypeVar, fall through to the superVar arm
		// so the whole intersection is recorded as one lower bound rather than
		// committing to one arm and discarding the rest. Two callers reach this:
		//
		//   - Overload synthesis. inferIdent builds an intersection out of an
		//     overloaded value's arms so a let-bound overload called through the
		//     binding (`g = f; g(x)`) resolves the arm via the same trial loop a
		//     direct call would, in the same order.
		//   - Annotation input (M6 PR2). `val x: A & B = e` resolves through
		//     resolveTypeAnn into an IntersectionType and reaches here when the
		//     binding flows into a constraint. specificityOrder ranks general
		//     types, so a non-function intersection trials its more-specific
		//     members first; incomparable members keep declaration order.
		if _, superIsVar := super.(*soltype.TypeVarType); !superIsVar && len(sub.Types) > 0 {
			// The decision carries any warning a nested trial emitted, and on failure the
			// diagnostics of the last atom pair it tried.
			return c.constrainNF(sub, super, seen, mutCtx).errs
		}
	}

	// bare <: RefType: wrap a borrowable owned source as an immutable, no-lifetime
	// view and re-dispatch into the RefType <: RefType branch above. Build the struct
	// literal DIRECTLY — NewRef would collapse the (false, nil) cell back to the bare
	// inner and recurse forever. A source that is not a RefInner (a primitive,
	// function, promise) is not borrowable, so it falls through to CannotConstrainError
	// naming the borrow. A variable source is excluded here so the subVar arm below
	// records the borrow as an upper bound instead.
	if sup, ok := super.(*soltype.RefType); ok {
		if _, subIsVar := sub.(*soltype.TypeVarType); !subIsVar {
			if inner, ok := sub.(soltype.RefInner); ok {
				return c.constrain(&soltype.RefType{Mut: false, Lt: nil, Inner: inner}, sup, seen, mutCtx)
			}
		}
	}

	// sub is a variable: record super as an upper bound, propagate existing lowers.
	if subVar, ok := sub.(*soltype.TypeVarType); ok {
		if soltype.LevelOf(super) <= subVar.Level {
			c.addUpperBound(subVar, super)
			var errs []SolverError
			// A variable is a boundary for the deep-mut flag: a recorded RefType bound
			// re-establishes the flag when it propagates, so this step runs flag-free.
			for _, lb := range subVar.LowerBounds {
				errs = append(errs, c.constrain(lb, super, seen, false)...)
			}
			return c.breadcrumbUnionCommit(errs, subVar)
		}
		// super lives at an inner level: extrude it out so it isn't wrongly
		// generalized at subVar's level.
		return c.constrain(sub, c.extrude(super, soltype.Negative, subVar.Level, map[extrudeKey]*soltype.TypeVarType{}), seen, mutCtx)
	}
	// super is a variable: symmetric — record sub as a lower bound, propagate uppers.
	if superVar, ok := super.(*soltype.TypeVarType); ok {
		if soltype.LevelOf(sub) <= superVar.Level {
			var errs []SolverError
			if mode, isSlot := c.slotModes[superVar]; isSlot {
				sub, errs = c.widenSlotBound(sub, mode, seen)
			}
			c.addLowerBound(superVar, sub)
			for _, ub := range superVar.UpperBounds {
				errs = append(errs, c.constrain(sub, ub, seen, false)...)
			}
			for _, r := range c.borrowedReads[superVar] {
				errs = append(errs, c.readThroughLowerBound(r, superVar, sub, seen)...)
			}
			return c.breadcrumbUnionCommit(errs, superVar)
		}
		return c.constrain(c.extrude(sub, soltype.Positive, superVar.Level, map[extrudeKey]*soltype.TypeVarType{}), super, seen, mutCtx)
	}

	return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
}

// constrainBorrowIntoRigid checks `ref <: super` when super is a rigid type parameter and ref
// borrows either a variable in rigidReadVars or a rigid type parameter. ref must carry a
// lifetime. handled is false for any other pair.
//
// A borrow of a variable in rigidReadVars fills super when the variable does. That keeps
// `read(&self) -> T { return self.v }` checking `T` against `T`. A borrow of a rigid
// parameter escapes into the owned parameter, so `fn steal<T>(p: &T) -> T { return p }`
// reports a BorrowEscapeError. When the borrowed parameter does not fill super either, that
// mismatch is reported instead. constrain copies a parameter bounded by a value type out of a
// borrow before calling this, so `fn f<T: number>(p: &T) -> T { return p }` never reaches it.
func (c *Context) constrainBorrowIntoRigid(ref *soltype.RefType, super soltype.Type, seen *seenPairs) ([]SolverError, bool) {
	superVar, superIsVar := super.(*soltype.TypeVarType)
	inner, innerIsVar := ref.Inner.(*soltype.TypeVarType)
	if !superIsVar || superVar.Rigid == nil || !innerIsVar {
		return nil, false
	}
	switch {
	case !ref.Mut && c.rigidReadVars.Contains(inner):
		return c.constrain(inner, super, seen, false), true
	case inner.Rigid != nil:
		if innerErrs := c.trialUnderProbe(inner, super); hasHardError(innerErrs) {
			return innerErrs, true
		}
		return []SolverError{&BorrowEscapeError{Sub: ref, Super: super}}, true
	}
	return nil, false
}

// isCallableShape reports whether t is one of the three shapes `function` admits: a function
// type, `function` itself, or an object carrying a call or constructor signature.
func isCallableShape(t soltype.Type) bool {
	switch t := t.(type) {
	case *soltype.FuncType, *soltype.FunctionTopType:
		return true
	case *soltype.ObjectType:
		for _, elem := range t.Elems {
			switch elem.(type) {
			case *soltype.CallableElem, *soltype.ConstructorElem:
				return true
			}
		}
	}
	return false
}

// copiesOutOfBorrow reports whether t is a value type a read can copy out of a borrow: a type
// isValueType accepts, a function, a union of these, or a type parameter whose declared bound
// is one of them. An alias is read as the type it expands to.
func (c *Context) copiesOutOfBorrow(t soltype.Type) bool {
	return c.copiesOutOfBorrowAt(t, 0)
}

// copiesOutOfBorrowAt is copiesOutOfBorrow after depth alias expansions and bound reads. It
// answers false past maxExpandDepth, which ends a walk through a recursive alias or a cycle of
// bounds.
func (c *Context) copiesOutOfBorrowAt(t soltype.Type, depth int) bool {
	if depth > maxExpandDepth {
		return false
	}
	switch t := t.(type) {
	case *soltype.FuncType, *soltype.FunctionTopType:
		return true
	case *soltype.UnionType:
		for _, member := range t.Types {
			if !c.copiesOutOfBorrowAt(member, depth) {
				return false
			}
		}
		return len(t.Types) > 0
	case *soltype.AliasType:
		return c.copiesOutOfBorrowAt(c.expandAlias(t), depth+1)
	case *soltype.TypeVarType, *soltype.SkolemType:
		// Only a declared parameter has a bound that says what every instantiation is. An
		// inference variable's upper bounds record what its uses demanded so far.
		if v, isVar := t.(*soltype.TypeVarType); isVar && v.Rigid == nil {
			return false
		}
		bound, ok := paramUpperBound(t)
		return ok && c.copiesOutOfBorrowAt(bound, depth+1)
	}
	return isValueType(t)
}

// constrainDistributedBorrow checks `sub <: super` when one side is a borrow of a union that is
// distributed over its members and the other is a borrow whose pointee is a name for a type or a
// variable. handled is false for any other pair. It covers two cases:
//
//   - A variable pointee is related to the whole union at once. `&mut v` is invariant in v, so
//     checking `&mut A | &mut B` against it member by member would ask v to equal both. The
//     union side is read as `&mut (A | B)` instead.
//   - An alias pointee that names a union is distributed, so with `type U = A | string` the
//     borrow `&U` is checked as `&A | string`. An alias of a value type is checked as that type,
//     so `&N` with `type N = number` is checked as `number`. Two alias pointees are left to the
//     ordinary borrow rule, which closes a recursive pair by name.
func (c *Context) constrainDistributedBorrow(sub, super soltype.Type, seen *seenPairs, mutCtx bool) (errs []SolverError, handled bool) {
	subRef, subIsRef := sub.(*soltype.RefType)
	superRef, superIsRef := super.(*soltype.RefType)
	if subIsRef && subRef.Lt != nil && isFreeVar(subRef.Inner) {
		// Two kinds of variable are left to the union-super rule, which tries each member:
		//
		//   - A variable that already holds a value may fit one member. With v `{x: number}`, a
		//     `&mut v` fits `&mut {x: number} | undefined`.
		//   - A `&mut v` checked against a union with one borrow member can only be that member.
		//     Relating v to the whole union would make v equal to `{x: number} | undefined`,
		//     since `&mut` is invariant in v.
		v := subRef.Inner.(*soltype.TypeVarType)
		oneChoice := subRef.Mut && len(borrowMembers(super)) == 1
		if len(v.LowerBounds) == 0 && !oneChoice {
			return c.constrainVarToWholeBorrow(subRef, super, seen, mutCtx)
		}
	}
	if superIsRef && superRef.Lt != nil && isFreeVar(superRef.Inner) {
		if whole, ok := wholeBorrow(sub); ok {
			for _, member := range borrowMembers(sub) {
				c.constrainLt(member.Lt, superRef.Lt)
			}
			return c.constrain(&soltype.RefType{Mut: whole.Mut, Lt: superRef.Lt, Inner: whole.Inner}, super, seen, mutCtx), true
		}
	}

	if subIsRef && superIsRef && !subRef.Mut && superRef.Mut {
		// The ordinary borrow rule rejects the pair for its mutability and names both borrows
		// as written.
		return nil, false
	}
	if subIsRef && !(superIsRef && isNamedOrVar(superRef.Inner)) {
		if distributed, ok := c.distributeNamedUnion(subRef); ok {
			return c.constrainNamedUnion(sub, super, distributed, super, seen, mutCtx)
		}
	}
	if superIsRef && superRef.Lt != nil && !(subIsRef && isNamedOrVar(subRef.Inner)) {
		if distributed, ok := c.distributeNamedUnion(superRef); ok {
			return c.constrainNamedUnion(sub, super, sub, distributed, seen, mutCtx)
		}
	}
	return nil, false
}

// constrainVarToWholeBorrow checks `sub <: super` for sub a borrow of a variable, reading super as
// the one borrow of a union it is the distributed form of. handled is false when super is no
// such form.
func (c *Context) constrainVarToWholeBorrow(sub *soltype.RefType, super soltype.Type, seen *seenPairs, mutCtx bool) (errs []SolverError, handled bool) {
	whole, ok := wholeBorrow(super)
	if !ok {
		return nil, false
	}
	for _, member := range borrowMembers(super) {
		c.constrainLt(sub.Lt, member.Lt)
	}
	return c.constrain(sub, &soltype.RefType{Mut: whole.Mut, Lt: sub.Lt, Inner: whole.Inner}, seen, mutCtx), true
}

// constrainNamedUnion checks `distSub <: distSuper`, the pair `sub <: super` becomes once a
// borrow of a named union is distributed. The step counts against the unwrap budget, and a pair
// that exhausts it reports ExpansionLimitError on sub and super. handled is always true.
func (c *Context) constrainNamedUnion(sub, super, distSub, distSuper soltype.Type, seen *seenPairs, mutCtx bool) (errs []SolverError, handled bool) {
	// The union rules below rebuild the types they decompose, so a recursive pair such as
	// `&M <: &K | string` comes back round as new nodes. The seen-set keys on node identity, so
	// the check runs on one shared node for each side, which closes the cycle.
	sharedSub, sharedSuper := c.internBorrow(sub), c.internBorrow(super)
	if sharedSub != sub || sharedSuper != super {
		return c.constrain(sharedSub, sharedSuper, seen, mutCtx), true
	}
	if c.unwrapDepth >= maxUnwrapDepth {
		return []SolverError{&ExpansionLimitError{Sub: sub, Super: super}}, true
	}
	return c.constrainUnwrapped(distSub, distSuper, seen, mutCtx), true
}

// distributeNamedUnion returns ref distributed over the union its pointee names, or the value
// type its pointee names. ok is false when the pointee is not an alias or a μ-knot that stands
// for one of them.
func (c *Context) distributeNamedUnion(ref *soltype.RefType) (soltype.Type, bool) {
	switch ref.Inner.(type) {
	case *soltype.AliasType, *soltype.RecursiveType:
	default:
		return nil, false
	}
	switch named := c.peelTransparent(ref.Inner).(type) {
	case *soltype.UnionType:
		return soltype.DistributeRef(&soltype.RefType{Mut: ref.Mut, Lt: ref.Lt, Inner: named}), true
	default:
		return named, c.copiesOutOfBorrow(named)
	}
}

// borrowOfBound returns ref with the type parameter it borrows replaced by that parameter's
// declared upper bound. ok is false when ref borrows anything else, and when the parameter has
// no bound a borrow can point at.
func (c *Context) borrowOfBound(ref *soltype.RefType) (soltype.Type, bool) {
	inner := soltype.Type(ref.Inner)
	if v, isVar := inner.(*soltype.TypeVarType); isVar && v.Rigid != nil {
		inner = c.rigidSkolem(v)
	}
	sk, isSkolem := inner.(*soltype.SkolemType)
	if !isSkolem || sk.Upper == nil {
		return nil, false
	}
	upper, borrowable := c.peelTransparent(sk.Upper).(soltype.RefInner)
	if !borrowable {
		return nil, false
	}
	return soltype.DistributeRef(&soltype.RefType{Mut: ref.Mut, Lt: ref.Lt, Inner: upper}), true
}

// isNamedOrVar reports whether t is an alias, a μ-knot, or a variable.
func isNamedOrVar(t soltype.Type) bool {
	switch t.(type) {
	case *soltype.AliasType, *soltype.RecursiveType, *soltype.TypeVarType:
		return true
	}
	return false
}

// isFreeVar reports whether t is an inference variable that is not a rigid type parameter.
func isFreeVar(t soltype.Type) bool {
	v, ok := t.(*soltype.TypeVarType)
	return ok && v.Rigid == nil
}

// wholeBorrow returns the one borrow of a union that t is the distributed form of, so
// `&mut A | &mut B | string` returns `&mut (A | B | string)` at the first member's lifetime. ok
// is false unless t is a union of borrows at one mutability, whose other members are value
// types and whose pointees hold no bare variable.
func wholeBorrow(t soltype.Type) (whole *soltype.RefType, ok bool) {
	if !isBorrowUnion(t) {
		return nil, false
	}
	borrows := borrowMembers(t)
	for _, ref := range borrows {
		if _, isVar := ref.Inner.(*soltype.TypeVarType); isVar || ref.Mut != borrows[0].Mut {
			return nil, false
		}
	}
	inner, isInner := peelBorrows(t).(soltype.RefInner)
	if !isInner {
		return nil, false
	}
	return &soltype.RefType{Mut: borrows[0].Mut, Lt: borrows[0].Lt, Inner: inner}, true
}

// constrainRigidParamIntoVar checks `v <: superVar` for a rigid type parameter v and a
// variable that is not one.
//
// It records v as a lower bound of superVar and checks v against each upper bound superVar
// carries, as the variable arm of constrain does for any lower bound. An upper bound
// superVar gains later reaches v the same way, through propagation. Each check reads v as
// its skolem, so a bound v's own bounds do not satisfy is reported at the use that
// introduced it.
//
// When the checks pass, it also records superVar as an upper bound of v. Instantiating the
// function copies v's upper bounds, which is how a call's argument reaches what the body
// built from v. A failed check leaves the link out, so each call does not report the body's
// error a second time.
func (c *Context) constrainRigidParamIntoVar(v, superVar *soltype.TypeVarType, seen *seenPairs, mutCtx bool) []SolverError {
	if superVar.Level > v.Level {
		return c.constrain(v, c.extrude(superVar, soltype.Negative, v.Level, map[extrudeKey]*soltype.TypeVarType{}), seen, mutCtx)
	}
	c.addLowerBound(superVar, v)
	var errs []SolverError
	for _, ub := range superVar.UpperBounds {
		errs = append(errs, c.constrain(v, ub, seen, false)...)
	}
	for _, r := range c.borrowedReads[superVar] {
		errs = append(errs, c.readThroughLowerBound(r, superVar, v, seen)...)
	}
	errs = c.breadcrumbUnionCommit(errs, superVar)
	if hasHardError(errs) {
		return errs
	}
	c.addUpperBound(v, superVar)
	var lowerErrs []SolverError
	for _, lb := range v.LowerBounds {
		lowerErrs = append(lowerErrs, c.constrain(lb, superVar, seen, false)...)
	}
	return append(errs, c.breadcrumbUnionCommit(lowerErrs, v)...)
}

// constrainStrLitToStringIntrinsic checks a string-literal sub against a residual string-operator
// super whose operand never reduced to a literal, such as `"A" <: Uppercase<string>`. The operator
// denotes the image of its transform over the operand's inhabitants, and each of the four transforms
// is idempotent, so its image is exactly the strings the transform leaves unchanged. When the operand
// is the whole `string` primitive, a string literal lands in that image iff the transform maps it to
// itself: `Uppercase<string>` accepts `"A"` because `Uppercase("A")` is `"A"`, and rejects `"a"`
// because `Uppercase("a")` is `"A"`. An operand that is not `string`, such as a type parameter,
// leaves the operator symbolic, so no literal can be shown to land in its image and the mismatch is
// reported.
func (c *Context) constrainStrLitToStringIntrinsic(sub *soltype.LitType, super *soltype.StringIntrinsicType) []SolverError {
	strLit, ok := sub.Lit.(*soltype.StrLit)
	if !ok {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
	}
	if prim, ok := super.Operand.(*soltype.PrimType); !ok || prim.Prim != soltype.StrPrim {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
	}
	if applyStringIntrinsic(super.Kind, strLit.Value) == strLit.Value {
		return nil
	}
	return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
}

// constrainStrLitToTemplateLit checks a string-literal sub against a template-literal super, such as
// `"onb" <: `on${string}“. A template denotes the strings its fixed quasi segments and its
// interpolations spell out, so the literal is a subtype iff its characters match that pattern. The
// match reads the literal left to right: each quasi must appear in order, and each interpolation
// consumes a span the interpolation type admits. `"onb"` matches “on${string}“ because it starts
// with `on` and `b` is a string; `"xyz"` does not, since it lacks the `on` prefix. An interpolation
// spanInInterp cannot decide, such as a type parameter, admits no span, so the whole match fails and
// the mismatch is reported rather than guessed.
func (c *Context) constrainStrLitToTemplateLit(sub *soltype.LitType, super *soltype.TemplateLitType) []SolverError {
	strLit, ok := sub.Lit.(*soltype.StrLit)
	if !ok {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
	}
	if templateMatchesString(strLit.Value, super.Quasis, super.Interps) {
		return nil
	}
	return []SolverError{&CannotConstrainError{Sub: sub, Super: super}}
}

// templateMatchesString reports whether s is one of the strings the template spells out. quasis holds
// the fixed segments and interps the interpolations between them, so quasis is one longer than interps.
//
// The span each interpolation consumes is extracted left to right the way TypeScript's template-literal
// inference does, deterministically rather than by trying every split. s must begin with the leading
// quasi and end with the trailing one, and each is then decided against its interpolation by
// spanInInterp:
//
//   - A non-empty quasi after an interpolation ends that interpolation's span at the quasi's first
//     occurrence, so `${number}-${number}` reads "12-34" as "12" and "34".
//   - An empty quasi between two adjacent interpolations gives the earlier interpolation exactly one
//     character, so `${number}${number}` reads "12" as "1" and "2" and rejects "-12", whose first
//     span "-" is no number. This is what makes matching greedy: an earlier interpolation never
//     reaches back across the boundary to claim a span a later split would have given it.
//   - The last interpolation takes everything up to the trailing quasi, so a single `${number}`
//     consumes the whole remaining string.
func templateMatchesString(s string, quasis []string, interps []soltype.Type) bool {
	return matchTemplate(nil, []tmplSeg{{text: s}}, quasis, interps)
}

// templateWithin reports whether every string the template sub spells is one super admits,
// when super is `string` or another template. Every template is within `string`.
func (c *Context) templateWithin(sub *soltype.TemplateLitType, super soltype.Type) bool {
	switch super := super.(type) {
	case *soltype.PrimType:
		return super.Prim == soltype.StrPrim
	case *soltype.TemplateLitType:
		if len(sub.Quasis) != len(sub.Interps)+1 {
			return false
		}
		segs := make([]tmplSeg, 0, 2*len(sub.Quasis))
		for i, q := range sub.Quasis {
			segs = append(segs, tmplSeg{text: q})
			if i < len(sub.Interps) {
				segs = append(segs, tmplSeg{hole: sub.Interps[i]})
			}
		}
		return matchTemplate(c, segs, super.Quasis, super.Interps)
	}
	return false
}

// tmplSeg is one piece of what a template spells: a run of fixed text, or an interpolation
// when hole is non-nil.
type tmplSeg struct {
	text string
	hole soltype.Type
}

// matchTemplate reports whether the template with quasis and interps admits every string segs
// spells. segs is fixed text and interpolations in order, and a string is one run of text.
//
// The template splits segs left to right, the way templateMatchesString describes for a
// string, and pieceInInterp decides each piece against its interpolation:
//
//   - segs must begin with the leading quasi and end with the trailing one.
//   - A non-empty quasi after an interpolation ends that interpolation's piece at the quasi's
//     first occurrence in the fixed text.
//   - An empty quasi between two interpolations gives the earlier one exactly one character,
//     which has to be fixed text.
//   - The last interpolation takes the rest.
//
// A piece that runs past an interpolation of segs to reach its quasi can end later than the
// split of some string segs spells, since the interpolation can spell the quasi too. Such a
// piece is allowed only when every interpolation from it on admits any string, so where the
// splits land changes nothing. `${string}-1` is then not within `${string}-${number}`, since
// "a-b-1" splits as "a" and "b-1". TypeScript accepts that pair.
//
// c decides an interpolation of segs against an interpolation of the template, and may be nil
// when segs is fixed text alone.
func matchTemplate(c *Context, segs []tmplSeg, quasis []string, interps []soltype.Type) bool {
	if len(quasis) != len(interps)+1 || len(segs) == 0 {
		return false
	}
	start, end := quasis[0], quasis[len(quasis)-1]
	if len(interps) == 0 {
		return len(segs) == 1 && segs[0].hole == nil && segs[0].text == start
	}
	first, last := segs[0], segs[len(segs)-1]
	if first.hole != nil || last.hole != nil || !strings.HasPrefix(first.text, start) || !strings.HasSuffix(last.text, end) {
		return false
	}
	// In one run of text, the leading and trailing quasis must not overlap.
	if len(segs) == 1 && len(first.text) < len(start)+len(end) {
		return false
	}
	segs = slices.Clone(segs)
	segs[0].text = segs[0].text[len(start):]
	lastText := segs[len(segs)-1].text
	segs[len(segs)-1].text = lastText[:len(lastText)-len(end)]

	// anyFrom[i] reports whether every interpolation from i on admits any string.
	anyFrom := make([]bool, len(interps)+1)
	anyFrom[len(interps)] = true
	for i := len(interps) - 1; i >= 0; i-- {
		anyFrom[i] = anyFrom[i+1] && c.admitsAnyString(interps[i])
	}

	// seg and off are the position in segs the next piece starts at.
	seg, off := 0, 0
	for i, interp := range interps {
		var piece []tmplSeg
		switch {
		case i == len(interps)-1:
			// The last interpolation takes the rest of segs.
			piece = sliceSegs(segs, seg, off, len(segs)-1, len(segs[len(segs)-1].text))
		case quasis[i+1] == "":
			// An empty quasi follows, so this interpolation takes exactly one character. Skip the
			// runs of text already used up. The next character has to be fixed text, since an
			// interpolation of segs could spell any number of characters.
			for seg < len(segs) && segs[seg].hole == nil && off == len(segs[seg].text) {
				seg, off = seg+1, 0
			}
			if seg == len(segs) || segs[seg].hole != nil {
				return false
			}

			// Decode a whole rune, so a multibyte character is not split into an invalid span.
			_, width := utf8.DecodeRuneInString(segs[seg].text[off:])
			piece = []tmplSeg{{text: segs[seg].text[off : off+width]}}
			off += width
		default:
			// A non-empty quasi follows, so this interpolation ends at the quasi's first occurrence
			// in the fixed text. Passing an interpolation of segs on the way is allowed only when
			// every interpolation from i on admits any string, as matchTemplate's docstring says.
			delim := quasis[i+1]
			at, idx := seg, -1
			for ; at < len(segs); at++ {
				if segs[at].hole != nil {
					if !anyFrom[i] {
						return false
					}
					continue
				}
				from := 0
				if at == seg {
					from = off
				}
				if k := strings.Index(segs[at].text[from:], delim); k >= 0 {
					idx = from + k
					break
				}
			}
			if idx < 0 {
				return false
			}
			piece = sliceSegs(segs, seg, off, at, idx)
			seg, off = at, idx+len(delim)
		}
		if !c.pieceInInterp(piece, interp) {
			return false
		}
	}
	return true
}

// sliceSegs returns the part of segs from offset fromOff in segs[from] up to offset toOff in
// segs[to]. It leaves out the runs of text that come out empty, so a piece that is one
// interpolation between two empty quasis is that interpolation alone.
func sliceSegs(segs []tmplSeg, from, fromOff, to, toOff int) []tmplSeg {
	var out []tmplSeg
	for j := from; j <= to; j++ {
		if segs[j].hole != nil {
			out = append(out, segs[j])
			continue
		}
		// lo and hi bound the part of this run of text inside the slice. The first run starts at
		// fromOff, the last run ends at toOff, and a run between them is taken whole. With segs
		// holding "ab", `${T}` and "cd", the slice from offset 1 in "ab" to offset 1 in "cd" is
		// "b", `${T}` and "c".
		lo, hi := 0, len(segs[j].text)
		if j == from {
			lo = fromOff
		}
		if j == to {
			hi = toOff
		}
		if lo < hi {
			out = append(out, tmplSeg{text: segs[j].text[lo:hi]})
		}
	}
	return out
}

// pieceInInterp reports whether interp admits every string the piece spells. A piece of fixed
// text alone is decided by spanInInterp. A piece holding an interpolation is admitted by an
// interp that admits any string, or, when the piece is that interpolation alone, by an interp
// the interpolation's type is a subtype of. c may be nil when the piece is fixed text alone.
func (c *Context) pieceInInterp(piece []tmplSeg, interp soltype.Type) bool {
	if !slices.ContainsFunc(piece, func(s tmplSeg) bool { return s.hole != nil }) {
		var text strings.Builder
		for _, s := range piece {
			text.WriteString(s.text)
		}
		return spanInInterp(text.String(), interp)
	}
	if c.admitsAnyString(interp) {
		return true
	}

	// subtypeHolds discards every bound it records, so neither side may still hold an inference
	// variable, or the variable would pass unconstrained.
	return len(piece) == 1 && concreteMember(piece[0].hole) && concreteMember(interp) &&
		subtypeHolds(c, piece[0].hole, interp)
}

// admitsAnyString reports whether t admits every string. It reports false when c is nil.
func (c *Context) admitsAnyString(t soltype.Type) bool {
	return c != nil && concreteMember(t) && subtypeHolds(c, &soltype.PrimType{Prim: soltype.StrPrim}, t)
}

// spanInInterp reports whether the string span is one value the interpolation type admits, reading
// span as a whole rather than matching a template against it. It decides the placeholder kinds the
// matcher understands and returns false for any it cannot, so an interpolation it cannot decide
// rejects every span and fails the enclosing match.
//
//   - A string literal admits only its own characters, and a numeric or boolean literal admits its
//     rendered form.
//   - The `string` primitive admits any span. The `number` primitive admits a numeric span, the
//     characters a number stringifies to, decided by isTemplateNumberSpan. The `boolean` primitive
//     admits `true` and `false`.
//   - A residual string intrinsic over `string`, such as `Uppercase<string>`, admits a span its
//     transform leaves unchanged, the fixed points that make up its image.
//   - A union admits a span any member does; an intersection admits one every member does. A
//     complement `~X` admits a span its operand rejects, so `string & ~"a"` admits every string
//     span but `"a"`. This is the shape the template bound “ `on${string & ~"a"}` “ carries, which
//     is why the matcher decides it.
func spanInInterp(span string, interp soltype.Type) bool {
	switch it := interp.(type) {
	case *soltype.LitType:
		rendered, ok := stringifyLit(it)
		return ok && span == rendered
	case *soltype.PrimType:
		switch it.Prim {
		case soltype.StrPrim:
			return true
		case soltype.NumPrim:
			return isTemplateNumberSpan(span)
		case soltype.BoolPrim:
			return span == "true" || span == "false"
		}
		return false
	case *soltype.StringIntrinsicType:
		// A residual intrinsic such as `Uppercase<string>` denotes the strings its transform leaves
		// unchanged, since each of the four transforms is idempotent, so its image over `string` is
		// exactly its fixed points. The span is admitted when the transform maps it to itself, the
		// same fixed-point rule constrainStrLitToStringIntrinsic uses for the direct
		// `"A" <: Uppercase<string>` path. An operand that is not `string`, such as a type
		// parameter, leaves the operator symbolic, so no span lands in its image.
		if prim, ok := it.Operand.(*soltype.PrimType); !ok || prim.Prim != soltype.StrPrim {
			return false
		}
		return applyStringIntrinsic(it.Kind, span) == span
	case *soltype.UnionType:
		for _, member := range it.Types {
			if spanInInterp(span, member) {
				return true
			}
		}
		return false
	case *soltype.IntersectionType:
		for _, member := range it.Types {
			if !spanInInterp(span, member) {
				return false
			}
		}
		return true
	case *soltype.NegationType:
		return !spanInInterp(span, it.Inner)
	default:
		return false
	}
}

// isTemplateNumberSpan reports whether s is a span the `${number}` placeholder admits: a non-empty
// string whose form jsToNumber reads as a finite number. A hex literal like `0x1f`, scientific
// notation like `1e10`, a leading-zero run like `007`, and a signed or bare-fraction form like `-0`
// or `.5` all conform, while `Infinity`, `1.2.3`, and `1px` do not. This admits strings outside the
// image of a `number` value's own `String()` form, such as `0x1f`, following TypeScript.
//
// It parts from TypeScript on whitespace. TypeScript decides the placeholder by JavaScript's Number(),
// which trims surrounding whitespace and reads a whitespace-only span as 0, so TypeScript admits
// `" 12 "` and `"   "`. A span carrying whitespace is no number here, since a number's textual form
// never has any and a whitespace-only string is not a number.
func isTemplateNumberSpan(s string) bool {
	if s == "" {
		return false
	}
	n, numeric := jsToNumber(s)
	return numeric && !math.IsInf(n, 0) && !math.IsNaN(n)
}

// jsDecimalNumeral matches a JavaScript decimal numeric literal: an optional sign, then an integer
// part with an optional fraction or a bare fraction, and an optional exponent. It rejects the forms
// strconv.ParseFloat accepts that JavaScript's decimal grammar does not, such as a hex float, an
// underscore separator, or the words `inf` and `nan`.
var jsDecimalNumeral = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// jsToNumber decides whether s is the textual form of a number and returns its value. Its numeric
// grammar follows JavaScript's Number(s) coercion, so a hex, octal, or binary literal, scientific
// notation, a leading-zero run, and a signed or bare-fraction form all coerce. It departs from
// Number() on one point: it never trims or accepts whitespace. JavaScript's Number() strips
// surrounding whitespace and reads an all-whitespace string as 0, so `" 12 "` and `"   "` are numbers
// to it, but a number's own textual form carries no whitespace and a whitespace-only string is no
// number, so a span with whitespace is not a number here. numeric is false for such a span and for
// any other string JavaScript would coerce to NaN. s coerces to a number in these forms:
//
//   - A hex, octal, or binary integer literal such as `0x1f`, `0o17`, or `0b101`, which carries no
//     sign.
//   - `Infinity` with an optional sign, which the caller then rejects as non-finite.
//   - A decimal numeral, jsDecimalNumeral above.
func jsToNumber(s string) (value float64, numeric bool) {
	if len(s) >= 3 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			return parseRadixDigits(s[2:], base)
		}
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	if !jsDecimalNumeral.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	// A range error still yields the coerced value: an overflow gives ±Inf and an underflow gives 0.
	// Only a syntax error, which the numeral regex above already rules out, would mean the span is
	// not a number.
	return v, true
}

// parseRadixDigits reads a run of base-base digits into a float64 the way JavaScript's Number()
// coerces a hex, octal, or binary literal. It accumulates in float64 rather than an integer, so a run
// too large for 64 bits saturates to +Inf, which the caller then rejects as non-finite, matching
// JavaScript. An empty run, or a digit outside the base, is not a number.
func parseRadixDigits(digits string, base int) (float64, bool) {
	if digits == "" {
		return 0, false
	}
	v := 0.0
	for i := 0; i < len(digits); i++ {
		d := hexDigitValue(digits[i])
		if d < 0 || d >= base {
			return 0, false
		}
		v = v*float64(base) + float64(d)
	}
	return v, true
}

// hexDigitValue returns the value of a hexadecimal digit byte, covering the octal and binary ranges
// as a subset, or -1 when the byte is not a hex digit.
func hexDigitValue(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	}
	return -1
}

// ambiguousAlternate returns a union member, other than the one the decision committed to,
// that would also match sub while binding an inference variable, or nil when none does. For
// `5 <: (T | number)` number commits but T would also match by pinning to 5, so T is
// returned. Each candidate is trialled under a throwaway probe, so the peek records no bound.
// A type parameter's variable, or a copy of one, is never returned. A union with no bare
// type-variable member cannot bind ambiguously, so the scan is skipped, sparing the common
// all-concrete union super such as an enum value flowing into its variant union.
func (c *Context) ambiguousAlternate(sub soltype.Type, u *soltype.UnionType, committed soltype.Type, seen *seenPairs, mutCtx bool) soltype.Type {
	hasVar := false
	for _, m := range u.Types {
		if _, ok := m.(*soltype.TypeVarType); ok {
			hasVar = true
			break
		}
	}
	if !hasVar || committed == nil {
		return nil
	}
	for _, j := range specificityOrder(u.Types) {
		if c.partOfCommitted(u.Types[j], committed) {
			continue
		}
		// Inside a generic body a parameter stands for every type a caller may pick, so a
		// value matching it is not a choice this union makes. `return self.value` against
		// `-> number | T` commits `number`, and T is not an alternative to it. A copy of a
		// parameter is reached only through the bounds a body recorded. In a `class Box<T>`
		// whose method `getValue<U>` returns `self.value` against `-> T | U`, the call
		// `Box(5:number)` carries `number` through those bounds to a copy of `T | U`. The U
		// copy there is no type the call chose.
		if v, isVar := u.Types[j].(*soltype.TypeVarType); isVar && c.isParamVar(v) {
			continue
		}
		if ok, mutated := c.trialMutatesBounds(sub, u.Types[j], seen, mutCtx); ok && mutated {
			return u.Types[j]
		}
	}
	return nil
}

// partOfCommitted reports whether the union member m is part of what the decision committed
// to rather than an alternative to it. The decision runs on normalized atoms, so it may
// commit to one atom that several members fused into, and each of those members is a
// subtype of that atom. Naming one of them as the alternative to the atom it helped build
// would report an ambiguity where no choice was ever made.
//
// A bare type variable is exempt. It is a subtype of anything at all, since the trial
// records an upper bound rather than deciding a shape, so subsumption says nothing about
// whether it is an alternative. Those are the members the warning exists to name.
func (c *Context) partOfCommitted(m, committed soltype.Type) bool {
	if equalType(m, committed) {
		return true
	}
	if _, isVar := m.(*soltype.TypeVarType); isVar {
		return false
	}
	return !hasHardError(c.trialUnderProbe(m, committed))
}

// writtenMember returns the member of u the decision committed to, and reports whether the
// committed type is a member at all. It is not when the decision settled on an atom several
// members fused into, since no single member was picked then. A nil committed type reaches
// here from a decision no trial settled, such as one every candidate satisfied vacuously.
func writtenMember(u *soltype.UnionType, committed soltype.Type) (soltype.Type, bool) {
	if committed == nil {
		return nil, false
	}
	for _, m := range u.Types {
		if equalType(m, committed) {
			return m, true
		}
	}
	return nil, false
}

// breadcrumbUnionCommit stamps each CannotConstrainError in errs with v's union-trial origin
// when v was pinned by a committed bare type-variable member, so the message names the union
// choice that forced the conflict. It is a no-op when v carries no tag; an error that already
// has an origin keeps it, so the innermost breadcrumb survives as the failure unwinds.
func (c *Context) breadcrumbUnionCommit(errs []SolverError, v *soltype.TypeVarType) []SolverError {
	u, ok := c.unionCommits[v]
	if !ok {
		return errs
	}
	for _, e := range errs {
		if cc, ok := e.(*CannotConstrainError); ok && cc.commitUnion == nil {
			cc.commitUnion = u
			cc.commitVar = v
		}
	}
	return errs
}

// registerReadRaises records throws as raised by the read that minted req. See readRaises.
func (c *Context) registerReadRaises(req *soltype.ObjectType, throws []soltype.Type) {
	if len(throws) == 0 {
		return
	}
	if c.readRaises == nil {
		c.readRaises = map[*soltype.ObjectType][]soltype.Type{}
	}
	c.readRaises[req] = append(c.readRaises[req], throws...)
}

// readRaised reports whether throws is a subtype of some type the read that minted req
// already raised. See readRaises.
func (c *Context) readRaised(req *soltype.ObjectType, throws soltype.Type, seen *seenPairs) bool {
	for _, raised := range c.readRaises[req] {
		if c.condExtends(throws, raised, seen) {
			return true
		}
	}
	return false
}

// isFieldReadReq reports whether an object super is a field-read or destructure
// requirement rather than a concrete subtyping target. valueProp and propReq mint
// such a requirement as an inexact object whose every property type is a fresh
// inference variable the read result flows into, for example `{x: β}` for `p.x`.
// A concrete annotation target is either exact or carries a concrete property type,
// so it fails this test and keeps the strict subtyping rules. Both the single-object
// optional-read widening and the union field-read join key off this shape.
func isFieldReadReq(o *soltype.ObjectType) bool {
	if !o.Inexact {
		return false
	}
	for _, elem := range o.Elems {
		prop, isProp := elem.(*soltype.PropertyElem)
		if !isProp {
			return false
		}
		if _, isVar := prop.Type.(*soltype.TypeVarType); !isVar {
			return false
		}
	}
	return true
}

// constrainUnionFieldRead reads a member `f` off a union sub for a field-read/destructure
// requirement `union <: {f: β}` (M5 D4), joining one contribution per member into β:
//   - a member exposing `f` as a property or getter contributes its read type;
//   - a member exposing `f` as a method contributes the method's callable type, the same
//     receiver-stripped signature a direct `p.f` read yields, or their intersection for an
//     overload set;
//   - a member lacking `f`, or exposing it only as a setter, contributes undefined — a
//     setter-only member reads as undefined at runtime — so `f` readable on some but not all
//     members reads as `T | undefined`;
//   - an open member that does not declare `f` contributes `unknown`, since it may carry `f`
//     at any type or not at all. An object written with `...` is open, and so is an instance
//     of a class that is not `final`, because a subclass may add `f`. So reading `b` off
//     `{kind: "a", b: string} | {kind: "c", ...}` yields `unknown`;
//   - `f` readable on no member is a MissingPropertyError, even when some member is open,
//     like reading an absent field off a single object. This case also
//     covers a member exposing `f` only as a setter with no readable member anywhere, so a
//     write-only member is rejected rather than read as bare undefined.
//
// Each union member is normalized to the ObjectType its members read through, which
// readCarrierObject returns. That is a structural object itself, a class instance's projected
// body (#886), or the body of a primitive's wrapper class. So a union of class instances, a mix
// of objects and instances such as `{x: number} | Point`, and a mix of primitives such as
// `number | string` all join through the same per-member read.
//
// `ok` is false unless the shapes fit. The super must be an inexact object of fresh-var
// properties, and every union member must have an object to read through. A genuine subtyping
// demand, or a union with a member such as `undefined`, keeps the strict every-member rule.
func (c *Context) constrainUnionFieldRead(sub *soltype.UnionType, super soltype.Type, seen *seenPairs, mutCtx bool) (errs []SolverError, ok bool) {
	req, isObj := super.(*soltype.ObjectType)
	if !isObj || !isFieldReadReq(req) {
		return nil, false
	}
	members := make([]*soltype.ObjectType, 0, len(sub.Types))
	// open[i] records that members[i] may carry members it does not declare. That holds for a
	// structural object written with `...` and for an instance of a class that is not `final`,
	// since a subclass may add members. A primitive's wrapper body is not open, so reading a
	// member a primitive lacks still reads as `undefined`.
	open := make([]bool, 0, len(sub.Types))
	for _, m := range sub.Types {
		carrier := soltype.CarrierOf(m)
		obj, ok := c.readCarrierObject(carrier)
		// A member with no fields to read, such as `undefined` or a bare type variable, sends
		// the read back to the strict rule that every member must carry the property.
		if !ok {
			return nil, false
		}
		members = append(members, obj)
		isOpen := false
		switch t := carrier.(type) {
		case *soltype.ObjectType:
			isOpen = t.Inexact
		case *soltype.ClassType:
			isOpen = !t.Final
		}
		open = append(open, isOpen)
	}
	for _, elem := range req.Elems {
		prop := soltype.AsProperty(elem)
		// The read joins what each member can yield for this property. anyValue records that
		// some member yields a readable value; anyUndefined that the read can also yield
		// undefined, because some member lacks the property, carries it optionally, or exposes
		// it as a write-only setter, so it may be absent at runtime. A member carrying an
		// optional field sets both. anyUnknown records that an open member lacks the property,
		// so the read may yield a value of any type.
		anyValue := false
		anyUndefined := false
		anyUnknown := false
		for i, obj := range members {
			read, hasValue, mayUndef := memberReadContribution(obj, prop.Name)
			if hasValue {
				anyValue = true
				errs = append(errs, c.constrain(read, prop.Type, seen, mutCtx)...)
			}
			if mayUndef {
				anyUndefined = true
			}
			if !hasValue && open[i] {
				anyUnknown = true
			}
		}
		if !anyValue {
			// No listed member yields a readable value, so the read is a constant undefined. Report
			// it like an absent field on a single object. `members` is non-empty here, so
			// members[0] is a valid receiver to blame. When that member is a primitive read
			// through its wrapper class, the error names the primitive too.
			missing := &MissingPropertyError{Sub: members[0], Super: req, Name: prop.Name}
			first := soltype.CarrierOf(sub.Types[0])
			if _, isPrim := c.ownPrimitiveWrapper(first); isPrim {
				missing.Primitive = first
			}
			errs = append(errs, missing)
			continue
		}
		if anyUnknown {
			errs = append(errs, c.constrain(&soltype.UnknownType{}, prop.Type, seen, mutCtx)...)
		} else if anyUndefined {
			errs = append(errs, c.constrain(&soltype.UndefinedType{}, prop.Type, seen, mutCtx)...)
		}
	}
	return errs, true
}

// readCarrierObject returns the ObjectType a carrier's fields are read through. That is a
// structural object itself, a class instance's body projected at its arguments, or the body
// of the wrapper class the standard library declares for a primitive, a literal, or a
// `unique symbol`. It returns `ok` as false for any other carrier, such as a type variable
// or `undefined`.
func (c *Context) readCarrierObject(carrier soltype.Type) (*soltype.ObjectType, bool) {
	switch t := carrier.(type) {
	case *soltype.ObjectType:
		return t, true
	case *soltype.ClassType:
		return c.projectClassBody(t)
	}
	if wrapper, ok := c.ownPrimitiveWrapper(carrier); ok {
		return c.projectClassBody(wrapper)
	}
	return nil, false
}

// constrainThroughWrapper checks `sub`, a primitive, a literal, or a `unique symbol`, against a
// field-read or destructure requirement. It reads the required members from an instance of the
// wrapper class the standard library declares for `sub`, so `1.5` satisfies `{toFixed: β, ...}`
// because `Number` declares `toFixed`. `handled` is false when `super` is not such a requirement,
// when `mutCtx` is set, or when the run has loaded no wrapper class for `sub`. The caller then
// reports the mismatch it reports without this rule.
//
// The test for a requirement is the shape isFieldReadReq checks, an inexact object whose
// members are all properties typed by inference variables. An empty object fails the test here.
// A primitive is not an object, so a primitive checked against an annotation such as `{...}` or
// `{toFixed: fn () -> string, ...}` stays rejected. An annotation whose member types are type
// variables has the requirement's shape and is read through the wrapper class too, such as
// `{valueOf: T, ...}` at a call that instantiates `T`.
func (c *Context) constrainThroughWrapper(sub, super soltype.Type, seen *seenPairs, mutCtx bool) (errs []SolverError, handled bool) {
	sup, isObj := super.(*soltype.ObjectType)
	if mutCtx || !isObj || len(sup.Elems) == 0 || !isFieldReadReq(sup) {
		return nil, false
	}
	wrapper, ok := c.ownPrimitiveWrapper(sub)
	if !ok {
		return nil, false
	}
	errs = c.constrain(wrapper, sup, seen, mutCtx)
	for _, err := range errs {
		if missing, isMissing := err.(*MissingPropertyError); isMissing && missing.Super == sup {
			missing.Primitive = sub
		}
	}
	return errs, true
}

// memberReadContribution reports what reading `name` off one union member yields for the
// field-read join. hasValue is true when the member exposes a readable value — a property,
// getter, or method — and read is that value's type: a property's or getter's declared type,
// or a method's receiver-stripped callable signature, joined into an intersection for an
// overload set, matching memberValue. mayUndef is true when the read can also yield undefined,
// because the member is absent, is an optional property, or is a write-only setter, which reads
// as undefined at runtime. An absent or setter-only member has hasValue false, so a property
// readable on no member surfaces as a missing-property error rather than bare undefined.
func memberReadContribution(obj *soltype.ObjectType, name string) (read soltype.Type, hasValue, mayUndef bool) {
	member, found := obj.ReadMember(name)
	if !found {
		return nil, false, true
	}
	switch m := member.(type) {
	case *soltype.PropertyElem:
		return m.Type, true, m.Optional
	case *soltype.GetterElem:
		return m.Type, true, false
	case *soltype.MethodElem:
		return methodReadType(m), true, false
	case *soltype.SetterElem:
		return nil, false, true
	}
	return nil, false, true
}

// constrainIntoIndexSignature checks an object against a requirement like `{[K: string]?: number}`:
// every key the sub carries must hold the signature's type, covariantly. Two kinds of key are left
// to something else and skipped here:
//
//   - a key the super also declares as a named member, which the depth loop has already checked
//     against that declaration;
//   - a key outside this signature's key set, which a sibling signature over another key set covers.
//
// Inside a `mut` wrapper the keys are invariant and a readonly source cannot fill them. A method,
// getter, or setter is passed over: whether a callable member satisfies a value-typed signature is
// escalier-lang/escalier#864.
func (c *Context) constrainIntoIndexSignature(sub, sup *soltype.ObjectType, superIdx *soltype.MappedElem, seen *seenPairs, mutCtx bool) []SolverError {
	writable := mutCtx && superIdx.Readonly != soltype.ModAdd
	var errs []SolverError
	for _, subElem := range sub.Elems {
		switch subElem := subElem.(type) {
		case *soltype.PropertyElem:
			if _, declared := sup.Member(subElem.Name); declared {
				continue
			}
			if !c.condExtends(c.memberKeyType(subElem.Name), superIdx.Keys, seen) {
				continue
			}
			errs = append(errs, c.constrain(subElem.Type, superIdx.Value, seen, mutCtx)...) // covariant read view
			if writable {
				if subElem.Readonly {
					errs = append(errs, &ReadonlyFieldSubtypeError{Field: subElem.Name})
					continue
				}
				errs = append(errs, c.constrain(superIdx.Value, subElem.Type, seen, mutCtx)...) // contravariant write view
			}
		case *soltype.MappedElem:
			errs = append(errs, c.constrain(subElem.Value, superIdx.Value, seen, mutCtx)...)
			if writable {
				if subElem.Readonly == soltype.ModAdd {
					errs = append(errs, &ReadonlyFieldSubtypeError{Field: subElem.Key.Name})
					continue
				}
				errs = append(errs, c.constrain(superIdx.Value, subElem.Value, seen, mutCtx)...)
			}
		}
	}
	return errs
}

// constrainObjMember checks a method, getter, or setter requirement on an object super
// against the sub's same-named member by variance: a method by its receiver-stripped
// callable signature (first arm; overload dispatch is E1), a getter covariantly, a setter
// contravariantly. An accessor's throws position is covariant in both cases. A property of the
// sub fills any of the three when constrainPropIntoMember admits it. A missing member fails, and
// so does one of any other kind.
//
// A setter requirement resolves the sub's setter half and every other requirement its
// getter half, so a sub carrying an accessor pair satisfies both requirements whichever
// half it declares first. A method requirement is unaffected, since no name is carried by
// both a method and an accessor.
func (c *Context) constrainObjMember(superElem soltype.ObjTypeElem, sub, sup *soltype.ObjectType, seen *seenPairs, mutCtx bool) []SolverError {
	name := soltype.ObjElemName(superElem)
	var lookup memberLookup = (*soltype.ObjectType).ReadMember
	if _, isSetter := superElem.(*soltype.SetterElem); isSetter {
		lookup = (*soltype.ObjectType).WriteMember
	}
	subElem, ok := lookup(sub, name)
	if !ok {
		// An optional method need not be there, so a source that omits it
		// still satisfies the target. Same rule as an optional property.
		if sm, isMethod := superElem.(*soltype.MethodElem); isMethod && sm.Optional {
			return nil
		}
		return []SolverError{&MissingPropertyError{Sub: sub, Super: sup, Name: name}}
	}
	if prop, isProp := subElem.(*soltype.PropertyElem); isProp {
		return c.constrainPropIntoMember(prop, superElem, sub, sup, seen, mutCtx)
	}
	switch se := superElem.(type) {
	case *soltype.MethodElem:
		sm, ok := subElem.(*soltype.MethodElem)
		if !ok || len(sm.Signatures) == 0 || len(se.Signatures) == 0 {
			break
		}
		// A source that may omit the method cannot fill a target that
		// requires one, the method counterpart of the optional-property
		// check in constrainObj.
		if sm.Optional && !se.Optional {
			return []SolverError{&OptionalPropertyError{Sub: sub, Super: sup, Name: name}}
		}
		// Compares only the first arm of each overload set; full overload-set
		// reconciliation is escalier-lang/escalier#865.
		return c.constrain(callableView(sm.Signatures[0]), callableView(se.Signatures[0]), seen, mutCtx)
	case *soltype.GetterElem:
		if sg, ok := subElem.(*soltype.GetterElem); ok {
			errs := c.constrain(sg.Type, se.Type, seen, mutCtx) // covariant read
			// What a read raises flows out to the reader, so the throws position is
			// covariant like the read. The source may raise no more than the target admits.
			return append(errs, c.constrain(sg.ThrowsOrNever(), se.ThrowsOrNever(), seen, mutCtx)...)
		}
	case *soltype.SetterElem:
		if ss, ok := subElem.(*soltype.SetterElem); ok {
			errs := c.constrain(se.Param.Type, ss.Param.Type, seen, mutCtx) // contravariant write
			// The written value is contravariant, but what the write raises flows out to
			// the writer, so the throws position stays covariant.
			return append(errs, c.constrain(ss.ThrowsOrNever(), se.ThrowsOrNever(), seen, mutCtx)...)
		}
	}
	return []SolverError{&CannotConstrainError{Sub: sub, Super: sup, wantMember: superElem, gotMember: subElem}}
}

// boundHiddenLifetimes bounds each borrow that an instance of ct holds and target does not
// expose. target exposes a borrow when both of these hold:
//
//   - The return type of one of target's methods writes a lifetime the borrow outlives.
//   - That lifetime is not DeclOwned, so the type of a value stored as target writes it too.
//
// For example, `Iterable<&'b T>` exposes what an `Array<&'a T>` holds. One method exposing the
// borrow is enough for all of target's methods, since the lifetime is in the value's type.
//
// A borrow that is not exposed has to outlive the lifetime of every method target declares. A
// method reads the instance it was called on, so it holds what the instance holds. A method with
// no lifetime is 'static. A target with no methods bounds nothing, since only a method carries a
// lifetime.
//
// The borrows are the ones ct's lifetime and type arguments write. A type argument that is still
// a type variable contributes what its lower bounds hold. body is ct's projected members.
//
// Call this after constraining body into target, which records those bounds.
func (c *Context) boundHiddenLifetimes(ct *soltype.ClassType, body, target *soltype.ObjectType) {
	held := newHeldLifetimeCollector()
	ct.Accept(held, soltype.Positive)
	if len(held.lts) == 0 {
		return
	}
	exposed := newHeldLifetimeCollector()
	// passed gathers what body's methods return where target returns a class whose type
	// arguments can carry a borrow.
	passed := newHeldLifetimeCollector()
	var slots []soltype.Lifetime
	for _, elem := range target.Elems {
		method, isMethod := elem.(*soltype.MethodElem)
		if !isMethod {
			continue
		}
		member, _ := body.ReadMember(method.Name)
		filler, _ := member.(*soltype.MethodElem)
		for _, sig := range method.Signatures {
			sig.Ret.Accept(exposed, soltype.Positive)
			// Comparing two instances of a class records nothing for a parameter only its
			// `&mut self` methods use, as `Iterator<T>` uses T. The borrow is then read from
			// the type arguments themselves.
			if filler != nil && classArgsCarryBorrow(sig.Ret) {
				for _, fill := range filler.Signatures {
					fill.Ret.Accept(passed, soltype.Positive)
				}
			}
			if sig.Lt == nil {
				slots = append(slots, soltype.Static)
			} else {
				slots = append(slots, sig.Lt)
			}
		}
	}
	exposedLts, passedLts := set.FromSlice(exposed.lts), set.FromSlice(passed.lts)
	for _, lt := range held.lts {
		if passedLts.Contains(lt) || outlivesAny(lt, exposedLts, set.NewSet[soltype.Lifetime]()) {
			continue
		}
		for _, slot := range slots {
			c.constrainLt(lt, slot)
		}
	}
}

// classArgsCarryBorrow reports whether t is a class instance with a type argument that writes a
// lifetime variable other than a DeclOwned one, or is a type variable, which can stand for a
// borrow.
func classArgsCarryBorrow(t soltype.Type) bool {
	ct, isClass := t.(*soltype.ClassType)
	if !isClass {
		return false
	}
	for _, arg := range ct.TypeArgs {
		if _, isVar := arg.(*soltype.TypeVarType); isVar {
			return true
		}
		col := newHeldLifetimeCollector()
		arg.Accept(col, soltype.Positive)
		for _, lt := range col.lts {
			if lv, isVar := lt.(*soltype.LifetimeVar); isVar && !lv.DeclOwned {
				return true
			}
		}
	}
	return false
}

// outlivesAny reports whether lt is a variable in lts or has one among its upper bounds,
// directly or through another variable. A DeclOwned variable counts as neither. visited holds the lifetimes already checked.
func outlivesAny(lt soltype.Lifetime, lts, visited set.Set[soltype.Lifetime]) bool {
	lv, isVar := lt.(*soltype.LifetimeVar)
	if !isVar || lv.DeclOwned || visited.Contains(lt) {
		return false
	}
	if lts.Contains(lt) {
		return true
	}
	visited.Add(lt)
	for _, ub := range lv.UpperBounds {
		if outlivesAny(ub, lts, visited) {
			return true
		}
	}
	return false
}

// heldLifetimeCollector gathers the lifetimes inputLifetimeCollector does, and those in the lower
// bounds of each type variable it reaches. vars holds the variables already entered.
type heldLifetimeCollector struct {
	inputLifetimeCollector
	vars set.Set[*soltype.TypeVarType]
}

func newHeldLifetimeCollector() *heldLifetimeCollector {
	return &heldLifetimeCollector{vars: set.NewSet[*soltype.TypeVarType]()}
}

func (c *heldLifetimeCollector) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	if tv, isVar := t.(*soltype.TypeVarType); isVar && c.depth == 0 && !c.vars.Contains(tv) {
		c.vars.Add(tv)
		for _, b := range tv.LowerBounds {
			b.Accept(c, pol)
		}
	}
	return c.inputLifetimeCollector.EnterType(t, pol)
}

// constrainPropIntoMember checks the sub's property prop against a method, getter, or setter
// requirement superElem, which names the same member. A property read or write raises nothing and
// binds no receiver, so it meets whatever throws clause and receiver the requirement declares.
//
//   - A method is called through the property, so the property's type must be a function that
//     covers every arm of the method.
//   - A getter reads the property, so the property's type is checked covariantly. An optional
//     property may read as `undefined`, which the getter's type must then admit.
//   - A setter writes the property, so its parameter flows into the property's type. A readonly
//     property fills no setter.
func (c *Context) constrainPropIntoMember(
	prop *soltype.PropertyElem, superElem soltype.ObjTypeElem, sub, sup *soltype.ObjectType, seen *seenPairs, mutCtx bool,
) []SolverError {
	switch se := superElem.(type) {
	case *soltype.MethodElem:
		if prop.Optional && !se.Optional {
			return []SolverError{&OptionalPropertyError{Sub: sub, Super: sup, Name: prop.Name}}
		}
		if len(se.Signatures) > 0 {
			return c.constrain(prop.Type, methodReadType(se), seen, mutCtx)
		}
	case *soltype.GetterElem:
		errs := c.constrain(prop.Type, se.Type, seen, mutCtx)
		if prop.Optional {
			errs = append(errs, c.constrain(&soltype.UndefinedType{}, se.Type, seen, mutCtx)...)
		}
		return errs
	case *soltype.SetterElem:
		if prop.Readonly {
			return []SolverError{&ReadonlyFieldSubtypeError{Field: prop.Name}}
		}
		return c.constrain(se.Param.Type, prop.Type, seen, mutCtx)
	}
	return []SolverError{&CannotConstrainError{Sub: sub, Super: sup, wantMember: superElem, gotMember: prop}}
}

// missingSignature returns the error for an object sub that lacks want, a call or construct
// signature that sup requires. When sub carries the other signature and sup does not require
// that one, the error names it as what sub declares instead.
func missingSignature(sub, sup *soltype.ObjectType, want soltype.ObjTypeElem) *CannotConstrainError {
	err := &CannotConstrainError{Sub: sub, Super: sup, wantMember: want}
	switch want.(type) {
	case *soltype.CallableElem:
		ctor, has := sub.Constructor()
		if _, required := sup.Constructor(); has && !required {
			err.gotMember = ctor
		}
	case *soltype.ConstructorElem:
		call, has := sub.Callable()
		if _, required := sup.Callable(); has && !required {
			err.gotMember = call
		}
	}
	return err
}

// constrainGetterIntoProp checks the sub's getter g against the property requirement prop,
// which names the same member. g must satisfy getterReadsAsProperty. A read of prop runs the
// getter, so the getter's type flows into prop's type.
//
// Inside a mutable wrapper, a writable prop is also written through. The sub's setter for the
// name then takes prop's type. A sub with no setter, or one whose setter raises, reports
// ReadonlyFieldSubtypeError the way a readonly field does, since a property write raises
// nothing.
func (c *Context) constrainGetterIntoProp(
	g *soltype.GetterElem, sub *soltype.ObjectType, prop *soltype.PropertyElem, seen *seenPairs, mutCtx bool,
) []SolverError {
	errs := c.constrain(g.Type, prop.Type, seen, mutCtx)
	if !mutCtx || prop.Readonly {
		return errs
	}
	setter, _ := sub.WriteMember(prop.Name)
	s, isSetter := setter.(*soltype.SetterElem)
	if !isSetter {
		return append(errs, &ReadonlyFieldSubtypeError{Field: prop.Name})
	}
	if _, never := s.ThrowsOrNever().(*soltype.NeverType); !never {
		return append(errs, &ReadonlyFieldSubtypeError{Field: prop.Name})
	}
	return append(errs, c.constrain(prop.Type, s.Param.Type, seen, mutCtx)...)
}

// constrainStrLitToRegex checks a literal against a regex type. A string literal is a value
// of the type when the pattern matches it. The text each of the type's groups matched then
// flows into that group's type, which is how a conditional captures it. A group that took no
// part in the match contributes `undefined`, the value JavaScript gives it.
func (c *Context) constrainStrLitToRegex(sub *soltype.LitType, sup *soltype.RegexType, seen *seenPairs, mutCtx bool) []SolverError {
	s, isStr := sub.Lit.(*soltype.StrLit)
	if !isStr {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
	}
	if len(sup.Groups) == 0 {
		if sup.Pattern.MatchString(s.Value) {
			return nil
		}
		return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
	}
	captures, matched := sup.Pattern.Captures(s.Value)
	if !matched {
		return []SolverError{&CannotConstrainError{Sub: sub, Super: sup}}
	}
	var errs []SolverError
	for _, group := range sup.Groups {
		var text soltype.Type = &soltype.UndefinedType{}
		if captured, took := captures[group.Name]; took {
			text = &soltype.LitType{Lit: &soltype.StrLit{Value: captured}}
		}
		errs = append(errs, c.constrain(text, group.Type, seen, mutCtx)...)
	}
	return errs
}

// constrainRegexGroups flows the text a value of a regex type captures into each of sup's
// groups, for a sub written as the same pattern. Nothing records which string the value holds,
// so each group captures captureType's strings, joined with `undefined` when the group can
// take no part in a match.
func (c *Context) constrainRegexGroups(sup *soltype.RegexType, seen *seenPairs, mutCtx bool) []SolverError {
	var errs []SolverError
	for _, group := range sup.Groups {
		g := sup.Pattern.Groups[patternGroupIndex(sup.Pattern, group.Name)]
		text := c.captureType(sup.Pattern, g)
		if g.Optional {
			text = newUnion(nil, []soltype.Type{text, &soltype.UndefinedType{}})
		}
		errs = append(errs, c.constrain(text, group.Type, seen, mutCtx)...)
	}
	return errs
}

// captureType returns the type of the strings the group g of p can capture. Each group using
// g's name contributes the regex type of its body, so `(?<y>\d{4})` captures `/^\d{4}$/`. It
// returns `string` when no regex type describes a group's captures.
func (c *Context) captureType(p *jsregex.Pattern, g jsregex.Group) soltype.Type {
	str := &soltype.PrimType{Prim: soltype.StrPrim}
	sources, ok := p.CaptureSources(g)
	if !ok {
		return str
	}
	types := make([]soltype.Type, len(sources))
	for i, source := range sources {
		pattern, _ := jsregex.Compile(source)
		if pattern == nil {
			return str
		}
		types[i] = &soltype.RegexType{Source: source, Pattern: pattern}
	}
	return newUnion(c, types)
}

// patternGroupIndex returns the position of the group named name in p.Groups. Every group a
// RegexType carries is one of its pattern's.
func patternGroupIndex(p *jsregex.Pattern, name string) int {
	for i, g := range p.Groups {
		if g.Name == name {
			return i
		}
	}
	panic("patternGroupIndex: " + name + " is not a group of the pattern")
}

// getterReadsAsProperty reports whether a read of g can stand in for a property read. A
// property read holds no receiver to borrow mutably or consume, so g must declare no receiver
// or take it as an immutable borrow, as `get x(&self)` does. A property read also raises
// nothing, so g must raise nothing either.
func getterReadsAsProperty(g *soltype.GetterElem) bool {
	return isNeverType(g.ThrowsOrNever()) && getterBorrowsSelfImmut(g)
}

// getterBorrowsSelfImmut reports whether g declares no receiver or takes it as an immutable
// borrow, as `get x(&self)` does.
func getterBorrowsSelfImmut(g *soltype.GetterElem) bool {
	if g.SelfParam == nil {
		return true
	}
	ref, isRef := g.SelfParam.Type.(*soltype.RefType)
	return isRef && !ref.Mut
}

// methodReadType returns the value a read of a method member yields. A single signature reads
// as its callable view, and an overload set as the intersection of its arms, so a caller must
// satisfy every arm. Comparing intersections rather than arm against arm is what keeps a
// comparison independent of the order the arms are written in. A member whose signature list
// never landed reads as the error sentinel.
func methodReadType(elem *soltype.MethodElem) soltype.Type {
	switch len(elem.Signatures) {
	case 0:
		return &soltype.ErrorType{}
	case 1:
		return callableView(elem.Signatures[0])
	}
	arms := make([]soltype.Type, len(elem.Signatures))
	for i, sig := range elem.Signatures {
		arms[i] = callableView(sig)
	}
	return &soltype.IntersectionType{Types: arms}
}

// borrowsSelfImmut reports whether every signature of `method` either declares no receiver
// or takes it as an immutable borrow, as `&self` does.
func borrowsSelfImmut(method *soltype.MethodElem) bool {
	for _, sig := range method.Signatures {
		if sig.SelfParam == nil {
			continue
		}
		ref, isRef := sig.SelfParam.Type.(*soltype.RefType)
		if !isRef || ref.Mut || ref.Lt == nil {
			return false
		}
	}
	return true
}

// decidingSignatures returns the arms of the unnamed callable member an object answers a call
// with, and nil when it carries neither. A constructor decides when the object carries one, for
// the reason soleCallableSignature gives: Escalier writes construction as `Point(1, 2)` and has
// no `new` expression, so a call signature beside a constructor cannot take that spelling over.
func decidingSignatures(obj *soltype.ObjectType) []*soltype.FuncType {
	if ctor, ok := obj.Constructor(); ok {
		return ctor.Signatures
	}
	if call, ok := obj.Callable(); ok {
		return call.Signatures
	}
	return nil
}

// overloadReadType returns the callable value an unnamed overload set stands for, the arms a
// class value's constructor or an object's call signature carries. A single signature reads as
// itself, and an overload set as the intersection of its arms, so a comparison against it
// weighs the arms together through the arrow-decomposition rule rather than picking one. It is
// the twin of methodReadType, without the receiver strip, since neither member declares a
// receiver in its callable signature. An empty set reads as the error sentinel.
//
// This is the lattice's reading, which is what an assignment and a `super(…)` call take. A
// direct call picks one arm instead, through resolveOverload.
func overloadReadType(sigs []*soltype.FuncType) soltype.Type {
	switch len(sigs) {
	case 0:
		return &soltype.ErrorType{}
	case 1:
		return sigs[0]
	}
	arms := make([]soltype.Type, len(sigs))
	for i, sig := range sigs {
		arms[i] = sig
	}
	return &soltype.IntersectionType{Types: arms}
}

// callableView returns a method signature as the callable value a member read yields:
// the signature with its receiver dropped, since `p.m` binds the receiver and returns a
// function of the remaining parameters. Both binders stay, since each call instantiates
// them. The receiver's own ownership is checked separately at member access as a
// `receiver <: SelfParam` constraint. memberValue and the subtyping rule for a method
// element both read it.
func callableView(ft *soltype.FuncType) *soltype.FuncType {
	return &soltype.FuncType{
		Params:         ft.Params,
		Ret:            ft.Ret,
		Throws:         ft.Throws,
		Inexact:        ft.Inexact,
		TypeParams:     ft.TypeParams,
		LifetimeParams: ft.LifetimeParams,
		Lt:             ft.Lt,
		ElidedIn:       ft.ElidedIn,
	}
}

// quantified reports whether ft carries a binder of either sort, which a call instantiates
// and a subtype check instantiates on the sub side.
func quantified(ft *soltype.FuncType) bool {
	return len(ft.TypeParams) > 0 || len(ft.LifetimeParams) > 0
}

// binderLevel returns the level ft's binder variables were minted at, read from the first
// type parameter or, for a lifetime-only binder, the first lifetime parameter. ft must be
// quantified.
func binderLevel(ft *soltype.FuncType) int {
	if len(ft.TypeParams) > 0 {
		return ft.TypeParams[0].Var.Level
	}
	return ft.LifetimeParams[0].Var.Level
}

// isNeverType reports whether t is `never`, the bottom of the subtype lattice.
func isNeverType(t soltype.Type) bool {
	_, never := t.(*soltype.NeverType)
	return never
}

// skolemizeFuncBinder replaces ft's own type parameters with fresh skolems, so a term checked
// against ft as a supertype must satisfy it for every instantiation. `<T>(x: T) -> T` becomes
// `(x: sk) -> sk` for a fresh skolem sk, which `fn (x) { return 5 }` fails but a polymorphic
// identity satisfies. Its lifetime parameters become fresh variables carrying their declared
// bounds, which absorb what the check records without touching the declared binder, and a
// check is queued that reads them back once the enclosing component has solved.
func (c *Context) skolemizeFuncBinder(ft *soltype.FuncType) *soltype.FuncType {
	sub := c.skolemizeParams(ft.TypeParams)
	if len(ft.LifetimeParams) > 0 {
		lts := c.freshLifetimeArgs(ft, binderLevel(ft))
		fresh := make([]*soltype.LifetimeVar, len(lts))
		for i, lt := range lts {
			sub.lifetimes[ft.LifetimeParams[i].Var] = lt
			fresh[i] = lt.(*soltype.LifetimeVar)
		}
		c.queueRigidLifetimeCheck(ft.LifetimeParams, fresh)
	}
	return substFuncBinder(ft, sub)
}

// queueRigidLifetimeCheck records the fresh lifetimes a super binder was instantiated with,
// for checkRigidLifetimes. The entry rolls back with the probe that recorded it, so a
// discarded trial leaves no check behind. The checker's constrain wrapper stamps the site and
// the mark afterwards.
func (c *Context) queueRigidLifetimeCheck(params []*soltype.LifetimeParam, fresh []*soltype.LifetimeVar) {
	if probe := c.probe; probe != nil {
		queueLen := len(c.pendingRigidLts)
		probe.onRollback(func() { c.pendingRigidLts = c.pendingRigidLts[:queueLen] })
	}
	c.pendingRigidLts = append(c.pendingRigidLts, &rigidLtCheck{params: params, fresh: fresh, mark: -1})
}

// skolemizeParams mints one fresh skolem per parameter and returns the substitution replacing
// each parameter's variable with its own. A skolem is opaque and no constraint can bind it, so
// whatever is checked through the result has to hold for every instantiation. An empty
// parameter list yields an empty substitution rather than nil, so a caller can apply the
// result unconditionally.
//
// Each parameter's declared upper bound becomes its skolem's upper bound and its declared
// lower bound the skolem's lower bound, each seeded through the same substitution so a bound
// naming a sibling reaches that sibling's skolem. A function's own binder and a class's own
// parameters are skolemized alike.
func (c *Context) skolemizeParams(params []*soltype.TypeParam) *typeSubst {
	sks := make([]*soltype.SkolemType, len(params))
	args := make([]soltype.Type, len(params))
	for i, tp := range params {
		sks[i] = c.freshSkolem(tp.Name)
		args[i] = sks[i]
	}
	sub := newTypeSubst(params, args, nil, nil)
	for i, tp := range params {
		// DeclaredUpperBounds yields at most one bound for a resolved parameter, itself an
		// IntersectionType for a `<T: A & B>` bound, so the first bound is the whole declared
		// upper bound.
		if bounds := tp.DeclaredUpperBounds(); len(bounds) > 0 {
			sks[i].Upper = bounds[0].Accept(sub, soltype.Positive)
		}
		if lowers := tp.DeclaredLowerBounds(); len(lowers) > 0 {
			sks[i].Lower = lowers[0].Accept(sub, soltype.Positive)
		}
	}
	return sub
}

// instantiateFuncBinder replaces ft's own type parameters and lifetime parameters with fresh
// inference vars at lvl, so the sub side of a subtype check picks the instantiation. Each
// fresh var carries its bounds. For example a call `cb(5)` instantiates `cb: <T>(x: T) -> T`
// to `(x: T0) -> T0` for a fresh var T0, which `5` then binds, so a later `cb("hi")` gets its
// own T1 rather than reusing T0. A lifetime parameter is instantiated the same way, so two
// calls of one `<'a>(x: &'a T) -> &'a T` relate each argument to its own result. Each
// parameter of the result typed by one of the fresh vars counts for isTypeArgParam.
func (c *Context) instantiateFuncBinder(ft *soltype.FuncType, lvl int) *soltype.FuncType {
	lts := c.freshLifetimeArgs(ft, lvl)
	args := c.freshTypeArgs(ft, lvl, lts)
	inst := substFuncBinder(ft, newTypeSubst(ft.TypeParams, args, ft.LifetimeParams, lts))
	c.markTypeArgParams(inst, args)
	return inst
}

// markTypeArgParams records in typeArgParams each parameter of ft whose type is one of
// typeArgs or a union with a member that is one, such as `T | null`. A rest parameter is
// recorded when its element type is such a type. typeArgs are the types an instantiation of
// ft's binder substituted for its type parameters.
func (c *Context) markTypeArgParams(ft *soltype.FuncType, typeArgs []soltype.Type) {
	for _, p := range ft.Params {
		t := p.Type
		if p.Rest {
			elem, isArray := c.restSlotElem(t)
			if !isArray {
				continue
			}
			t = elem
		}
		members := []soltype.Type{t}
		if u, ok := t.(*soltype.UnionType); ok {
			members = u.Types
		}
		if !slices.ContainsFunc(members, func(m soltype.Type) bool { return slices.Contains(typeArgs, m) }) {
			continue
		}
		if c.typeArgParams == nil {
			c.typeArgParams = set.NewSet[*soltype.FuncParam]()
		}
		c.typeArgParams.Add(p)
	}
}

// isTypeArgParam reports whether markTypeArgParams recorded p.
func (c *Context) isTypeArgParam(p *soltype.FuncParam) bool {
	return c.typeArgParams.Contains(p)
}

// binderMintedAt reports whether ft has no lifetime parameters and each of its type
// parameters' variables is a variable minted at lvl that is not rigid. An instantiation at
// lvl mints its copies that way.
func (c *Context) binderMintedAt(ft *soltype.FuncType, lvl int) bool {
	if len(ft.LifetimeParams) > 0 {
		return false
	}
	for _, tp := range ft.TypeParams {
		if tp.Var.Level != lvl || tp.Var.Rigid != nil {
			return false
		}
	}
	return true
}

// bindFuncBinderInPlace returns ft instantiated at its own type-parameter variables. Its type
// binder is dropped, so each variable stands for the one choice a single use makes. Each
// parameter's default moves onto its variable the way freshTypeArgs attaches one, and the
// variable stops counting as a type parameter's copy for isParamVar. Each parameter typed by
// one of those variables counts for isTypeArgParam. ft's type-parameter
// variables must be read by this use alone, and binderMintedAt must hold for ft. A lifetime
// parameter can appear in a type parameter's bounds, and this function rewrites no bound.
func (c *Context) bindFuncBinderInPlace(ft *soltype.FuncType) *soltype.FuncType {
	for _, tp := range ft.TypeParams {
		if tp.Default != nil && tp.Var.Default == nil {
			c.checkThawed(tp.Var, "bindFuncBinderInPlace")
			tp.Var.Default = &soltype.VarDefault{
				Type:  tp.Default,
				Lower: len(tp.Var.LowerBounds),
				Upper: len(tp.Var.UpperBounds),
			}
		}
		if c.paramVars != nil {
			c.paramVars.Remove(tp.Var)
		}
	}
	cp := *ft
	cp.TypeParams = nil
	// markTypeArgParams records parameters by pointer. Copying them first keeps the record
	// to this use, so another reader of ft does not see it.
	cp.Params = make([]*soltype.FuncParam, len(ft.Params))
	for i, p := range ft.Params {
		np := *p
		cp.Params[i] = &np
	}
	typeArgs := make([]soltype.Type, len(ft.TypeParams))
	for i, tp := range ft.TypeParams {
		typeArgs[i] = tp.Var
	}
	c.markTypeArgParams(&cp, typeArgs)
	return &cp
}

// freshTypeArgs mints a fresh type variable at lvl for each of ft's type parameters and
// returns them in the parameters' order, or nil when ft has none. lts are the lifetimes
// standing in for ft's lifetime parameters, in their order, since a bound may name one.
// Each variable carries every bound its parameter's variable has, the declared bound and
// what the signature and body linked onto it, rewritten so a bound naming a sibling
// parameter or a lifetime parameter names its fresh stand-in. The body of a generic function
// is checked against the binder's own variables, so the links it records are part of what an
// instantiation has to respect. Each variable also carries its parameter's default, rewritten
// the same way, so `<T, U = T>` gives `U`'s variable `T`'s variable as its default.
func (c *Context) freshTypeArgs(ft *soltype.FuncType, lvl int, lts []soltype.Lifetime) []soltype.Type {
	if len(ft.TypeParams) == 0 {
		return nil
	}
	nvs := make([]*soltype.TypeVarType, len(ft.TypeParams))
	args := make([]soltype.Type, len(ft.TypeParams))
	for i := range ft.TypeParams {
		nvs[i] = c.freshVar(lvl)
		args[i] = nvs[i]
	}
	sub := newTypeSubst(ft.TypeParams, args, ft.LifetimeParams, lts)
	for i, tp := range ft.TypeParams {
		// Read each declared bound from its field so an instance's substitution reaches it.
		// The variable's first bound would leave `U: T` or `where T: B` naming the class's `T`,
		// and a call would then record its argument on that class variable.
		nvs[i].LowerBounds = acceptBounds(tp.AllLowerBounds(), sub)
		nvs[i].UpperBounds = acceptBounds(tp.AllUpperBounds(), sub)
		if tp.Default != nil {
			nvs[i].Default = &soltype.VarDefault{
				Type:  sub.apply(tp.Default),
				Lower: len(nvs[i].LowerBounds),
				Upper: len(nvs[i].UpperBounds),
			}
		}
	}
	return args
}

// freshLifetimeArgs mints a fresh lifetime at lvl for each of ft's lifetime parameters and
// returns them in the parameters' order, or nil when ft has none. Each carries the bounds its
// parameter declares and nothing else, rewritten so a bound naming a sibling parameter names
// the sibling's fresh lifetime. Unlike freshTypeArgs it does not copy the binder variable's
// own inference state. The relations a body established were checked against the declared
// bounds, and what an access recorded against a receiver was fixed at the access. Minting the
// lifetimes rather than exposing the binder's keeps a declared signature shared by several
// sites, as an alias body is, from carrying one site's constraints into another's.
func (c *Context) freshLifetimeArgs(ft *soltype.FuncType, lvl int) []soltype.Lifetime {
	if len(ft.LifetimeParams) == 0 {
		return nil
	}
	fresh := make([]*soltype.LifetimeVar, len(ft.LifetimeParams))
	lts := make([]soltype.Lifetime, len(ft.LifetimeParams))
	for i, lp := range ft.LifetimeParams {
		fresh[i] = c.freshLifetime(lvl)
		fresh[i].Join = lp.Var.Join
		lts[i] = fresh[i]
	}
	sub := newTypeSubst(nil, nil, ft.LifetimeParams, lts)
	for i, lp := range ft.LifetimeParams {
		for _, b := range lp.Bounds {
			fresh[i].UpperBounds = append(fresh[i].UpperBounds, sub.lifetime(b))
		}
	}
	return lts
}

// substFuncBinder rebuilds ft with sub applied to its parameters and return and its own
// TypeParams and LifetimeParams dropped, since the instantiation stands for one choice of
// each. A nested generic function's own binder passes through unchanged.
func substFuncBinder(ft *soltype.FuncType, sub *typeSubst) *soltype.FuncType {
	cp := *ft
	cp.TypeParams = nil
	cp.LifetimeParams = nil
	cp.Params = make([]*soltype.FuncParam, len(ft.Params))
	for i, p := range ft.Params {
		np := *p
		np.Type = p.Type.Accept(sub, soltype.Negative)
		cp.Params[i] = &np
	}
	cp.Ret = ft.Ret.Accept(sub, soltype.Positive)
	// Substituted at the return's polarity, so a `throws E` clause binds to the same fresh
	// variable or skolem the parameters got rather than naming the unsubstituted binder.
	if ft.Throws != nil {
		cp.Throws = ft.Throws.Accept(sub, soltype.Positive)
	}
	if ft.SelfParam != nil {
		ns := *ft.SelfParam
		ns.Type = ft.SelfParam.Type.Accept(sub, soltype.Negative)
		cp.SelfParam = &ns
	}
	return &cp
}

// acceptBounds applies sub to each bound in a var's bound list, preserving the nil-for-empty
// shape.
func acceptBounds(bounds []soltype.Type, sub *typeSubst) []soltype.Type {
	if len(bounds) == 0 {
		return nil
	}
	out := make([]soltype.Type, len(bounds))
	for i, b := range bounds {
		out[i] = b.Accept(sub, soltype.Positive)
	}
	return out
}

// ltPair keys constrainLt's coinductive seen-set by (sub, super) lifetime
// identity so a transitive cycle (`'a <: 'b`, `'b <: 'a`, or a longer chain back
// to 'a) terminates: the same pair is never re-entered. Pointer equality on the
// soltype lifetime concretes is the identity here, matching constraintKey.
type ltPair struct{ sub, super soltype.Lifetime }

// constrainLt asserts the outlives relation sub <: super between lifetimes,
// mirroring constrain for the type sort. It is the M4 D1 lifetime-sort solver: a
// variable on the left gains an upper bound, a variable on the right a lower
// bound, and a var-to-var constraint records BOTH directions so each variable
// sees the full relationship at coalescing — the type sort gets symmetry from a
// separate pass, but lifetimes record it directly here. 'static is the bottom of the
// lattice: `'static <: X` always holds, while `X <: 'static` is the forcing escape
// constraint, satisfiable only by X = 'static. The latter records 'static as X's
// upper bound, and since 'static is the bottom it absorbs the meet at a
// negative-position variable, so X coalesces to 'static regardless of any other upper
// bound. The bound is deduped by value through ContainsLifetime, so repeating the
// constraint does not pile up duplicate 'static bounds.
//
// Bound appends route through addLowerLtBound/addUpperLtBound so a speculation
// trial journals them; the (sub, super)-keyed seen-set terminates cycles. The
// rule is written and unit-tested now; the RefType constrain arm activates it in
// D2 (its lifetime step is inert while every Lt is nil).
func (c *Context) constrainLt(sub, super soltype.Lifetime) {
	c.constrainLtSeen(sub, super, set.NewSet[ltPair]())
}

func (c *Context) constrainLtSeen(sub, super soltype.Lifetime, seen set.Set[ltPair]) {
	if sub == super {
		return
	}
	key := ltPair{sub, super}
	if seen.Contains(key) {
		return
	}
	seen.Add(key)

	subVar, subIsVar := sub.(*soltype.LifetimeVar)
	superVar, superIsVar := super.(*soltype.LifetimeVar)
	if subIsVar {
		// Maintain the level invariant: a bound's level must not exceed the var's, or
		// the freshener/extruder level prune over the lifetime sort becomes unsound (M4
		// D2.5). super sits in subVar's upper bounds, a negative position, so when
		// it is inner to subVar extrude it out before recording, mirroring constrain's
		// var arm. extrudeOuterAsUpper reuses an existing outer-extruded proxy of super
		// if one is already a bound, so a repeated constraint does not mint a second
		// proxy and defeat the ContainsLifetime dedup.
		recSuper := c.extrudeOuterAsUpper(super, subVar)
		if !soltype.ContainsLifetime(subVar.UpperBounds, recSuper) {
			c.addUpperLtBound(subVar, recSuper)
		}
		// Propagate to existing lower bounds: lb <: sub <: super.
		for _, lb := range subVar.LowerBounds {
			c.constrainLtSeen(lb, recSuper, seen)
		}
	}
	if superIsVar {
		// sub sits in superVar's lower bounds, a positive position; extrude it out
		// to superVar's level for the same invariant, reusing an existing proxy.
		recSub := c.extrudeOuterAsLower(sub, superVar)
		if !soltype.ContainsLifetime(superVar.LowerBounds, recSub) {
			c.addLowerLtBound(superVar, recSub)
		}
		// Propagate to existing upper bounds: sub <: super <: ub.
		for _, ub := range superVar.UpperBounds {
			c.constrainLtSeen(recSub, ub, seen)
		}
	}
}

// extrudeOuterAsUpper returns the lifetime to record as v's upper bound when
// constraining v <: lt (M4 D2.5). lt is shared when it is not inner to v. When it
// is, it is extruded out to v's level so v's bound is never inner to v. A repeated
// constraint must not mint a fresh proxy each time, or the ContainsLifetime dedup —
// which keys on identity — never matches and bounds accumulate. So an existing
// outer-extruded proxy of lt already among v's upper bounds is reused. This is
// probe-safe: the scan reads v's current journal-managed bounds, so a proxy from a
// discarded trial is already gone and a fresh one is minted.
func (c *Context) extrudeOuterAsUpper(lt soltype.Lifetime, v *soltype.LifetimeVar) soltype.Lifetime {
	if soltype.LevelOfLifetime(lt) <= v.Level {
		return lt
	}
	if proxy := c.findLtProxy(v.UpperBounds, lt); proxy != nil {
		return proxy
	}
	return c.extrudeLt(lt, soltype.Negative, v.Level, map[ltExtrudeKey]*soltype.LifetimeVar{})
}

// extrudeOuterAsLower is the lower-bound counterpart of extrudeOuterAsUpper, for
// constraining lt <: v: it reuses an existing outer-extruded proxy of lt among v's
// lower bounds, else extrudes lt out in positive position.
func (c *Context) extrudeOuterAsLower(lt soltype.Lifetime, v *soltype.LifetimeVar) soltype.Lifetime {
	if soltype.LevelOfLifetime(lt) <= v.Level {
		return lt
	}
	if proxy := c.findLtProxy(v.LowerBounds, lt); proxy != nil {
		return proxy
	}
	return c.extrudeLt(lt, soltype.Positive, v.Level, map[ltExtrudeKey]*soltype.LifetimeVar{})
}

// unfoldRecursive unfolds a μ-knot one level: it returns the knot's body with the whole knot
// substituted for every reference to its binder, so `μX0.{next: X0}` unfolds to
// `{next: μX0.{next: X0}}`. That is how a knot is compared against a structural type. The
// pre-switch treats it as a transparent operator and recurses on the unfolding.
//
// The substituted node is the knot itself rather than a copy, which is what makes a recursive
// comparison terminate. Unfolding both sides of `knot <: knot` reaches the same pair of pointers
// one level down, and constrain's seen-set already holds it, so the derivation closes
// coinductively instead of unfolding forever.
func unfoldRecursive(t *soltype.RecursiveType) soltype.Type {
	// Substitution is polarity-blind, so the root polarity handed to Accept is arbitrary.
	return t.Body.Accept(&recursiveUnfolder{id: t.Binder.ID, knot: t}, soltype.Positive)
}

// recursiveUnfolder replaces every reference to one μ-binder with the knot that binds it. A nested
// knot rebinding the same id shadows the outer binding, so its subtree is skipped and its own
// references stay bound to it. That guard is what keeps the substitution correct without relying on
// globally unique ids. Coalescing numbers binders per walk, so two walks whose display types are
// later composed into one type can each contribute a knot bound to id 0.
type recursiveUnfolder struct {
	id   int
	knot *soltype.RecursiveType
}

func (u *recursiveUnfolder) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.RecursiveVarType:
		if t.ID == u.id {
			return soltype.EnterResult{Type: u.knot, SkipChildren: true}
		}
	case *soltype.RecursiveType:
		if t.Binder.ID == u.id {
			return soltype.EnterResult{Type: t, SkipChildren: true}
		}
	}
	return soltype.EnterResult{}
}

func (u *recursiveUnfolder) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// extrude copies t so that variables inner to lvl are replaced by fresh variables
// at lvl, wired to the originals through the polarity-appropriate bound
// direction. The cache is keyed by (var ID, polarity): a variable reached in
// both polarities during a single extrusion must yield two distinct fresh vars
// with opposite bound wiring (matching canonical Simple-sub's PolarVariable
// cache). Keying by ID alone would reuse a Negative-polarity copy in Positive
// position — skipping its covariant bounds — and vice versa.
func (c *Context) extrude(t soltype.Type, pol soltype.Polarity, lvl int, cache map[extrudeKey]*soltype.TypeVarType) soltype.Type {
	// ltCache is left nil and lazily allocated on the first borrow encountered (see
	// the RefType arm in EnterType), so a borrow-free extrusion pays no allocation.
	return t.Accept(&extruder{c: c, lvl: lvl, cache: cache}, pol)
}

// extrudeLt copies a lifetime so a LifetimeVar inner to lvl is replaced by a fresh
// lifetime at lvl, wired to the original through the polarity-appropriate outlives
// bound (M4 D2.5) — the lifetime-sort twin of extrude's var node. The cache is
// keyed by (var ID, polarity) for the same reason the type-var cache is. A
// 'static, nil lifetime, or lifetime at lvl or outside it extrudes to itself. Bound
// appends route through the journaling helpers; mutating the ORIGINAL var's bound is
// the append a Discard must truncate. The fresh var's appends are a harmless no-op,
// since a fresh var is unreachable after a Discard.
func (c *Context) extrudeLt(lt soltype.Lifetime, pol soltype.Polarity, lvl int, cache map[ltExtrudeKey]*soltype.LifetimeVar) soltype.Lifetime {
	lv, ok := lt.(*soltype.LifetimeVar)
	if !ok || lv.Level <= lvl {
		return lt
	}
	key := ltExtrudeKey{id: lv.ID, pol: pol}
	if nlv, ok := cache[key]; ok {
		return nlv
	}
	nlv := c.freshLifetime(lvl)
	nlv.Join = lv.Join // an extruded proxy keeps the origin's join-vs-param nature
	cache[key] = nlv
	// Remember which lifetime nlv is an outer-extruded proxy of, so a repeated outlives
	// constraint can reuse this proxy instead of minting a second one (constrainLt's
	// findExtrudedLtBound dedup, M4 D2.5).
	c.recordLtProxy(nlv, lv)
	if pol == soltype.Positive {
		c.addUpperLtBound(lv, nlv)
		for _, lb := range lv.LowerBounds {
			c.addLowerLtBound(nlv, c.extrudeLt(lb, pol, lvl, cache))
		}
	} else {
		c.addLowerLtBound(lv, nlv)
		for _, ub := range lv.UpperBounds {
			c.addUpperLtBound(nlv, c.extrudeLt(ub, pol, lvl, cache))
		}
	}
	return nlv
}

// extruder is the soltype-visitor form of extrude. The structural arms and the
// variance flip come from soltype.Accept; the level prune and the var node — which
// mints a fresh var, wires it to the original through the polarity-appropriate
// bound direction, and mutates the original mid-walk — are the bespoke content,
// handled in EnterType.
type extruder struct {
	c     *Context
	lvl   int
	cache map[extrudeKey]*soltype.TypeVarType
	// ltCache is the lifetime-sort twin of cache (M4 D2.5); see extrudeLt.
	ltCache map[ltExtrudeKey]*soltype.LifetimeVar
}

func (e *extruder) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	// A subtree with no variable inner to lvl extrudes to itself (identity-shared).
	if soltype.LevelOf(t) <= e.lvl {
		return soltype.EnterResult{Type: t, SkipChildren: true}
	}
	if r, ok := t.(*soltype.RefType); ok {
		// A borrow's lifetime is covariant on the wrapper and never walked by Accept, so
		// extrude it here in the wrapper's polarity (M4 D2.5). rewriteRefLifetime then
		// hands back a RefType carrying the fresh lifetime for the descend path to
		// rebuild Inner around, or signals an ordinary rebuild when no extrusion was
		// needed.
		return rewriteRefLifetime(r, e.extrudeLifetime(r.Lt, pol))
	}
	if ft, ok := t.(*soltype.FuncType); ok && ft.Lt != nil {
		// A function's retention lifetime is never walked by Accept either, so it
		// extrudes here in the function's polarity, the same way a borrow's does.
		if lt := e.extrudeLifetime(ft.Lt, pol); lt != ft.Lt {
			repl := *ft
			repl.Lt = lt
			return soltype.EnterResult{Type: &repl}
		}
		return soltype.EnterResult{}
	}
	v, ok := t.(*soltype.TypeVarType)
	if !ok {
		return soltype.EnterResult{} // structural node: let Accept rebuild it
	}
	key := extrudeKey{id: v.ID, pol: pol}
	if nv, ok := e.cache[key]; ok {
		return soltype.EnterResult{Type: nv, SkipChildren: true}
	}
	nv := e.c.freshVar(e.lvl)
	e.c.copyParamMark(nv, v)
	e.c.copyRigidReadMark(nv, v)
	e.cache[key] = nv
	// A default that applies to v carries over to the copy, counted against the bounds the
	// copy holds once they are copied, so the copy takes the default for as long as no
	// further bound reaches it. It is read before v is linked to the copy, since that link
	// is itself a bound of v. `val ws = cb()` at module level reads a generic call's result
	// through such a copy, and the call's `<T = number>` still settles it.
	def, hasDefault := v.DefaultApplies()
	// v is the original (possibly pre-probe) var — its append is the one a Discard
	// must truncate. nv was just minted here, so journaling it is a harmless no-op
	// (a fresh var is unreachable after a Discard); it goes through the helpers
	// only to keep a single uniform append path.
	if pol == soltype.Positive {
		e.c.addUpperBound(v, nv)
		for _, lb := range v.LowerBounds {
			e.c.addLowerBound(nv, lb.Accept(e, pol))
		}
	} else {
		e.c.addLowerBound(v, nv)
		for _, ub := range v.UpperBounds {
			e.c.addUpperBound(nv, ub.Accept(e, pol))
		}
		// A value that reaches nv reaches v only through nv, so nv widens it as v would.
		if mode, isSlot := e.c.slotModes[v]; isSlot {
			e.c.setSlotMode(nv, mode)
		}
		// nv is a lower bound of v, but v is not an upper bound of nv. A concrete bound that
		// later reaches nv therefore never reaches v, so nv takes v's pending borrowed reads
		// the way it takes v's upper bounds.
		for _, r := range e.c.borrowedReads[v] {
			extruded := (&soltype.RefType{Mut: r.borrow.Mut, Lt: r.borrow.Lt, Inner: r.req}).Accept(e, pol).(*soltype.RefType)
			e.c.addBorrowedRead(nv, borrowedRead{
				borrow: extruded,
				req:    extruded.Inner.(*soltype.ObjectType),
				shape:  r.shape.Accept(e, pol).(*soltype.ObjectType),
			})
		}
	}
	if hasDefault {
		nv.Default = &soltype.VarDefault{Type: def.Accept(e, pol), Lower: len(nv.LowerBounds), Upper: len(nv.UpperBounds)}
	}
	return soltype.EnterResult{Type: nv, SkipChildren: true}
}

func (e *extruder) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// extrudeLifetime extrudes lt to the extruder's level at polarity pol through extrudeLt,
// sharing one cache across the walk. The cache is allocated on first use, so a pass that
// meets no lifetime allocates nothing.
func (e *extruder) extrudeLifetime(lt soltype.Lifetime, pol soltype.Polarity) soltype.Lifetime {
	if e.ltCache == nil {
		e.ltCache = map[ltExtrudeKey]*soltype.LifetimeVar{}
	}
	return e.c.extrudeLt(lt, pol, e.lvl, e.ltCache)
}

// staticFuncMember returns the first member of u that is a function type whose lifetime is
// 'static and that freed fits, or nil when no member is. freed is a function with no lifetime.
func (c *Context) staticFuncMember(freed *soltype.FuncType, u *soltype.UnionType) *soltype.FuncType {
	for _, member := range u.Types {
		if ft, ok := member.(*soltype.FuncType); ok && isStaticFuncLt(ft.Lt) && !hasHardError(c.trialUnderProbe(freed, ft)) {
			return ft
		}
	}
	return nil
}
