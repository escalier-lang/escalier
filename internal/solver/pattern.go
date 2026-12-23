package solver

import (
	"fmt"
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/provenance"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// bindPattern types an ast.Pat against a scrutinee type, binding every leaf
// identifier the pattern introduces into scope and returning the soltype.Pat
// mirror used to render a destructured parameter (M4 E1). It is the
// structural-pattern path shared by `val`/`var` destructuring and function-param
// destructuring. E2's `match` arms reuse it too.
//
// A pattern dispatches through the member-lookup constraint path, not subtyping.
// An ObjectPat `{x, y}` against a scrutinee `s` emits `s <: {x: βx, ...}` and
// `s <: {y: βy, ...}`, then binds x/y to βx/βy. Each requirement is the inexact,
// one-property requirement inferMember mints for a field read, so a pattern may
// bind a SUBSET of the scrutinee's fields. A TuplePat `[a, b]` emits
// `s <: [αa, αb]`, an exact tuple whose wrong arity is rejected. A trailing
// `...rest` relaxes that to an inexact prefix requirement. Only a field the
// scrutinee lacks, or a wrong tuple arity, is rejected, surfacing
// MissingPropertyError or TuplePatternArityError. The scrutinee's borrow
// wrapper is peeled first via CarrierOf, so a destructured borrow binds the
// borrowed contents, just as a member read does.
//
// leafTypes, when non-nil, receives each leaf binding's type keyed by name. The
// function-param path passes its paramTypes map so the liveness pre-pass can seed
// each leaf's alias mutability. Other callers pass nil.
//
// bindPattern places each leaf as a monomorphic binding in scope, the body-level
// and function-param strategy. The top-level driver needs the leaves constrained
// into pre-bound binding vars instead, so it calls bindPatternWith with its own
// emit (M4 E3).
func (c *checker) bindPattern(scope *Scope, lvl int, pat ast.Pat, scrutinee soltype.Type, leafTypes map[string]soltype.Type) soltype.Pat {
	return c.bindPatternWith(scope, lvl, pat, scrutinee, leafTypes, defineLeafMono, forBinding)
}

// leafEmit places one bound leaf: it receives the leaf's name, its projected type,
// and its pattern node. defineLeafMono defines a fresh monomorphic binding in scope
// for the body-level and function-param paths. The top-level driver passes an emit
// that constrains the leaf's type into a pre-bound binding var instead (M4 E3).
type leafEmit func(scope *Scope, name string, t soltype.Type, node ast.Node)

// bindPurpose says what one walk over a pattern is for.
//
// forBinding is the ordinary walk. Each leaf lands at the type the name takes, with its
// annotation, default, and `mut` marker applied, and every node the walk visits records
// that type for an editor to read.
//
// forProjection resolves the same leaf types out of the scrutinee, reports them to the
// emit, and does nothing else. It runs over a pattern a binding walk has already walked, to
// ask what a SECOND value supplies for each name the pattern binds. Three things follow
// from that:
//
//   - No leaf extra is applied. The annotation, default, and `mut` marker shape what the
//     name binds at, which the binding walk settled. Re-applying them would infer a
//     default's expression a second time.
//   - No type is recorded. The node's type is what the name binds at, not what this second
//     value supplies for it.
//   - Nothing is reported. Every fault in the pattern is one the binding walk already
//     reported, so reporting again would double each message.
type bindPurpose byte

const (
	forBinding bindPurpose = iota
	forProjection
)

// leafMut reports whether a leaf's `mut` marker applies at this walk. A projection walk
// answers false however the leaf was written, for two reasons. The marker's only effect on
// an owned scrutinee is to thaw the leaf into a cell, which is a binding's business and not
// a projection's. Against a borrowed one it reports MutLeafThroughSharedBorrowError, which
// the binding walk over the same pattern already reported.
func leafMut(marked bool, purpose bindPurpose) bool {
	return marked && purpose == forBinding
}

// defineLeafMono is the default leaf-placement strategy: it defines the leaf as a
// monomorphic projection of the scrutinee. Used by every body-level and
// function-param destructuring path.
func defineLeafMono(scope *Scope, name string, t soltype.Type, node ast.Node) {
	defineLeafMonoOfKind(ast.ValKind)(scope, name, t, node)
}

// defineLeafMonoOfKind returns a leafEmit that defines each leaf as defineLeafMono does,
// with the binding's Kind set to kind. A VarKind leaf is reassignable.
func defineLeafMonoOfKind(kind ast.VariableKind) leafEmit {
	return func(scope *Scope, name string, t soltype.Type, node ast.Node) {
		scope.defineValue(name, ValueBinding{
			Schemes: []TypeScheme{monoScheme(t)},
			Sources: []provenance.Provenance{&ast.NodeProvenance{Node: node}},
			Kind:    kind,
			Mut:     leafMutable(node),
		})
	}
}

// bindMode records how a pattern's leaves bind to the scrutinee. It is derived from
// the scrutinee's outermost borrow and propagated unchanged into nested sub-patterns,
// following Rust's match ergonomics. An owned scrutinee moves each leaf out. A
// borrowed scrutinee projects a receiver-bounded borrow of each leaf and never moves.
// lt is the scrutinee's borrow lifetime. Every projected leaf borrow shares it, so a
// leaf cannot outlive the scrutinee. readThrough is true for an immutable borrow whose
// inner is a variable in readThroughVars, such as the type of a destructuring parameter
// the body only reads through.
type bindMode struct {
	borrow      borrowMode
	lt          soltype.Lifetime
	readThrough bool
}

type borrowMode byte

const (
	// bmOwned marks an owned scrutinee. Each leaf is moved out and takes its declared
	// mutability. A plain leaf is owned-immutable. A `mut` leaf is owned-mutable.
	bmOwned borrowMode = iota
	// bmImm marks an immutable `&` borrow scrutinee. Each leaf is a shared borrow
	// bounded by the scrutinee's lifetime. A `mut` leaf is an error. Mutable access
	// cannot be obtained through an immutable borrow.
	bmImm
	// bmMut marks a `&mut` borrow scrutinee. Each leaf is a mutable borrow bounded by
	// the scrutinee's lifetime, following Rust's match ergonomics. A `mut` marker is
	// redundant here.
	bmMut
)

// bindModeOf derives the binding mode from the scrutinee's outermost borrow. Only a
// borrow with a real lifetime is a reference. An owned-mutable cell has a nil lifetime
// and is an owned value. Its leaves move out and take their own declared mutability
// rather than projecting a borrow.
//
// A union whose members are all borrows carries no outermost borrow to read, so it takes
// peelBorrowUnion instead. Callers reach both through scrutineeBinding.
func bindModeOf(scrutinee soltype.Type) bindMode {
	if r, ok := scrutinee.(*soltype.RefType); ok && r.Lt != nil {
		if r.Mut {
			return bindMode{borrow: bmMut, lt: r.Lt}
		}
		return bindMode{borrow: bmImm, lt: r.Lt}
	}
	return bindMode{borrow: bmOwned}
}

// scrutineeBinding splits a scrutinee into the two things a pattern walk needs from it:
// the carrier its leaves project out of, and the mode they bind through. The carrier
// never holds the borrow, since the mode records it instead.
//
// A single `&{…}` is peeled by CarrierOf and read by bindModeOf. A union of borrows has
// no outermost borrow for either to see, so peelBorrowUnion peels it per member. Every
// other scrutinee keeps CarrierOf's answer and binds owned.
func (c *checker) scrutineeBinding(lvl int, scrutinee soltype.Type) (soltype.Type, bindMode) {
	carrier := soltype.CarrierOf(scrutinee)
	if inner, mode, ok := c.peelBorrowUnion(lvl, carrier); ok {
		return inner, mode
	}
	mode := bindModeOf(scrutinee)
	if v, isVar := carrier.(*soltype.TypeVarType); isVar && mode.borrow == bmImm {
		mode.readThrough = c.readThroughVars.Contains(v)
	}
	return carrier, mode
}

// peelBorrowUnion peels a union of borrows into the union of the members' carriers, plus the
// mode a leaf of that union binds through. So `&'a {x: number} | &'b {y: string}` peels to
// `{x: number} | {y: string}`, and a leaf projects out of an owned member while the borrow
// rides the mode. The union may also hold `null` and `undefined`, which the result keeps.
//
// `ok` is false for every other type, including a union holding any other non-borrow member and
// an INEXACT union whose unlisted tail may be owned.
//
// The mode is mutable only when every member is, since a leaf reached through an immutable
// member cannot be written. Its lifetime is the members' join.
//
// TODO(#1087): narrow the mode along with the members. It is fixed here, at the whole
// scrutinee, before any branch's tag test drops members from it, so a branch of
// `&mut {x: …} | &{y: …}` testing for `x` binds immutable leaves and rejects a legal write.
func (c *checker) peelBorrowUnion(lvl int, t soltype.Type) (soltype.Type, bindMode, bool) {
	u, isUnion := t.(*soltype.UnionType)
	if !isUnion {
		return nil, bindMode{}, false
	}
	present, nullish := splitNullish(u)
	inners, lts, allMut, ok := soltype.UnwrapRefs(present)
	if !ok {
		return nil, bindMode{}, false
	}
	borrow := bmImm
	if allMut {
		borrow = bmMut
	}
	// The peel goes through the lattice's one union constructor, so a member that is itself
	// a union is flattened into the result. Building the node by hand would nest it, and
	// narrowing reads only a union's top-level members, so `&({a} | {b}) | &{c}` would
	// destructure as though `{a}` and `{b}` were not there.
	//
	// No Context, so subsumption does not run. It trials one member against another under a
	// probe and drops the subtype, which would change the member set narrowing reads.
	peeled := newUnion(nil, append(inners, nullish...))
	return peeled, bindMode{borrow: borrow, lt: c.ctx.joinLifetimes(lvl, lts)}, true
}

// bindPatternWith is bindPattern parameterized by the leaf-placement strategy. See
// bindPattern for the pattern-typing contract. The emit decides where each bound
// leaf lands. The binding mode is derived from the scrutinee here and threaded into
// the recursive walk so nested leaves inherit the scrutinee's borrow.
func (c *checker) bindPatternWith(scope *Scope, lvl int, pat ast.Pat, scrutinee soltype.Type, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) soltype.Pat {
	carrier, mode := c.scrutineeBinding(lvl, scrutinee)
	return c.bindPatMode(scope, lvl, pat, carrier, carrier, mode, leafTypes, emit, purpose)
}

// projectLeaves resolves each leaf pat names out of scrutinee and reports it to found. It
// binds nothing, records nothing, and reports nothing. See bindPurpose. A `val … else` reads
// it to find what the `else`'s fallback value supplies for each name the declaration binds.
//
// concrete is the scrutinee's statically known shape. A caller whose value has not yet
// flowed into scrutinee passes that value here, so a `...rest` leaf resolves the leftover
// members it really has rather than an opaque `{...}`.
func (c *checker) projectLeaves(scope *Scope, lvl int, pat ast.Pat, scrutinee, concrete soltype.Type, found leafEmit) {
	shape, mode := c.scrutineeBinding(lvl, concrete)
	c.bindPatMode(scope, lvl, pat, scrutinee, shape, mode, nil, found, forProjection)
}

// bindPatMode is bindPatternWith's recursive core, carrying the binding mode the
// top-level scrutinee fixed. The mode propagates unchanged into every sub-pattern, so
// a leaf of `&mut [a, [b]]` binds `b` as a `&mut` borrow just as it binds `a`.
//
// concrete is the scrutinee's resolved type for this level when it is statically
// known. It is the tuple element or object field a leaf projects, not the fresh
// projection variable carried in scrutinee. An owned `mut` leaf widens concrete, so it
// renders as a clean `{…}` rather than as a variable. concrete is nil when the
// scrutinee's shape is not statically known. The widening then falls back to the
// projection variable.
func (c *checker) bindPatMode(scope *Scope, lvl int, pat ast.Pat, scrutinee soltype.Type, concrete soltype.Type, scrutineeMode bindMode, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) soltype.Pat {
	scrutinee = soltype.CarrierOf(scrutinee)
	switch p := pat.(type) {
	case *ast.IdentPat:
		t := scrutinee
		if purpose == forBinding {
			t, concrete = c.applyLeafExtras(scope, lvl, p, scrutinee, concrete, p.TypeAnn, p.Default)
		}
		t = c.applyBindMode(lvl, p, leafMut(p.Mutable, purpose), t, c.concreteLeaf(concrete, p.TypeAnn), scrutineeMode)
		c.bindLeaf(scope, p.Name, t, p, leafTypes, emit, purpose)
		return &soltype.IdentPat{Name: p.Name}

	case *ast.WildcardPat:
		c.recordPatType(purpose, p, scrutinee)
		return &soltype.WildcardPat{}

	case *ast.LitPat:
		if atom, atomPat, isAtom := atomLitOf(p.Lit); isAtom {
			// A `null` or `undefined` arm asserts the atom is an admissible value of the
			// scrutinee, the same direction as the literal case below, and binds nothing.
			c.constrain(p, atom, scrutinee)
			c.recordPatType(purpose, p, atom)
			return atomPat
		}
		lt, ok := c.litTypeOf(p.Lit)
		if !ok {
			c.reportPatUnsupported(purpose, p.Lit)
			return &soltype.WildcardPat{}
		}
		// A literal pattern asserts the literal is an admissible value of the
		// scrutinee, so the literal flows INTO the scrutinee. `5 <: number` checks.
		// The check is exact against a concrete scrutinee such as a top-level `match`
		// arm. For a NESTED field the scrutinee here is the field's covariant result
		// var, which carries no upper bound. So a kind mismatch like `{x: "hi"}`
		// against `{x: number}` is not yet rejected. The refutable literal-pattern
		// check lands with E2's `match`, which this path is laid out to extend. A
		// literal pattern binds nothing.
		c.constrain(p, lt, scrutinee)
		c.recordPatType(purpose, p, lt)
		return &soltype.LitPat{Lit: lt.Lit}

	case *ast.TuplePat:
		// A trailing `...rest` element makes the pattern match any tuple at least as
		// long as the fixed prefix, so the requirement becomes an INEXACT tuple over
		// the fixed elements. Without a rest the requirement stays exact and a wrong
		// arity is a TuplePatternArityError. Only a trailing rest has a suffix to
		// bind. splitTupleRest returns any other one as recovered.
		fixed, rest, recovered := splitTupleRest(p.Elems)
		if len(recovered) > 0 {
			c.reportPatUnsupported(purpose, recovered[0])
		}
		inexact := rest != nil || len(recovered) > 0
		// Each element sub-pattern blames its own node for the upper-bound pin, so
		// `[a, "hi"]` against `[number, number]` underlines the literal rather than the
		// whole pattern.
		elemTypes, scrutTup, concreteTup := c.projectTuple(p, lvl, scrutinee, concrete, len(fixed), inexact, func(i int) ast.Node { return fixed[i] }, purpose)
		subs := make([]soltype.Pat, 0, len(p.Elems))
		for i, e := range fixed {
			var elemConcrete soltype.Type
			if concreteTup != nil && i < len(concreteTup.Elems) {
				elemConcrete = concreteTup.Elems[i]
			}
			subs = append(subs, c.bindPatMode(scope, lvl, e, elemTypes[i], elemConcrete, scrutineeMode, leafTypes, emit, purpose))
		}
		if rest != nil {
			// The rest's sub-pattern binds through the same walk a fixed element does, so
			// it inherits the scrutinee's borrow and `[a, ...[b, c]]` destructures the
			// suffix in turn.
			suffix, suffixConcrete := c.tupleRestType(lvl, rest, scrutinee, scrutTup, concreteTup, len(fixed))
			sub := c.bindPatMode(scope, lvl, rest.Pattern, suffix, suffixConcrete, scrutineeMode, leafTypes, emit, purpose)
			subs = append(subs, &soltype.RestPat{Pattern: sub})
		}
		for _, e := range recovered {
			subs = append(subs, c.bindRecoveredElem(scope, lvl, e, scrutineeMode, leafTypes, emit, purpose))
		}
		c.recordPatType(purpose, p, scrutinee)
		return &soltype.TuplePat{Elems: subs}

	case *ast.ObjectPat:
		fields := make([]*soltype.ObjectPatField, 0, len(p.Elems))
		// A rest takes every property outside named, so it binds after this loop, once
		// the key set is complete.
		named := set.NewSet[string]()
		var rest *ast.ObjRestPat
		var recovered []ast.Pat
		for i, elem := range p.Elems {
			switch e := elem.(type) {
			case *ast.ObjShorthandPat:
				// A default makes the field optional. `{x = 0}` binds even when x is
				// absent, so the requirement must not demand it.
				beta := c.readPatternField(e, lvl, scrutinee, e.Key.Name, e.Default != nil, purpose)
				var t soltype.Type = beta
				leafConcrete := fieldConcrete(concrete, e.Key.Name)
				if purpose == forBinding {
					t, leafConcrete = c.applyLeafExtras(scope, lvl, e, beta, leafConcrete, e.TypeAnn, e.Default)
				}
				t = c.applyBindMode(lvl, e, leafMut(e.Mutable, purpose), t, c.concreteLeaf(leafConcrete, e.TypeAnn), scrutineeMode)
				c.bindLeaf(scope, e.Key.Name, t, e, leafTypes, emit, purpose)
				named.Add(e.Key.Name)
				fields = append(fields, &soltype.ObjectPatField{
					Name:  e.Key.Name,
					Value: &soltype.IdentPat{Name: e.Key.Name},
				})
			case *ast.ObjKeyValuePat:
				// A default on the value sub-pattern, as in `{x: a = 0}`, likewise makes
				// the field optional.
				beta, betaConcrete := c.projectField(e, lvl, scrutinee, concrete, e.Key.Name, patternDefaultsField(e.Value), purpose)
				sub := c.bindPatMode(scope, lvl, e.Value, beta, betaConcrete, scrutineeMode, leafTypes, emit, purpose)
				named.Add(e.Key.Name)
				fields = append(fields, &soltype.ObjectPatField{Name: e.Key.Name, Value: sub})
			case *ast.ObjRestPat:
				// One rest takes every unnamed property, so a second has nothing left. It
				// must also come last, the position JavaScript itself requires.
				if rest == nil && i == len(p.Elems)-1 {
					rest = e
				} else {
					c.reportPatUnsupported(purpose, elem)
					recovered = append(recovered, e.Pattern)
				}
			default:
				c.reportPatUnsupported(purpose, elem)
			}
		}
		var restPat soltype.Pat
		// A rest binds the properties the fields do not, so a parameter it destructures has to
		// admit an argument that carries them. Policy A would otherwise close the
		// usage-inferred object to exact and reject every such argument. `fn f({x, ...rest})`
		// would infer the parameter `{x: T0}` and reject `f({x: 1, y: 2})` for the extra y.
		// Marking the parameter's variable open keeps the folded object inexact, the same
		// shape the written `open` marker produces. The rule is the same whether the pattern
		// sits in the parameter list or in a `val` over the parameter in the body. A tuple
		// pattern needs no marking, since the requirement its fixed prefix emits is already
		// inexact.
		if v, isVar := scrutinee.(*soltype.TypeVarType); isVar && rest != nil && purpose == forBinding && c.unannotatedParamVars.Contains(v) {
			v.Open = true
		}
		if rest != nil && named.Len() == 0 {
			// Each named field requires the scrutinee to be an object. A pattern made only of
			// a rest names none, so it states the requirement itself. Without it, the
			// scrutinee of `fn f({...r})` is left with no upper bound and renders `unknown`.
			// The requirement applies for every purpose, as readPatternField's does, so
			// `{...r}` accepts and rejects the same scrutinees as `{a}`.
			c.constrain(p, scrutinee, &soltype.ObjectType{Inexact: true})
		}
		if rest != nil {
			// The rest binds through the same walk a field does, so it inherits the
			// scrutinee's borrow.
			leftover, leftoverConcrete := c.objectRestType(lvl, rest, scrutinee, concrete, named)
			restPat = c.bindPatMode(scope, lvl, rest.Pattern, leftover, leftoverConcrete, scrutineeMode, leafTypes, emit, purpose)
		}
		// A reported rest still binds against a fresh variable, so a later reference to one
		// of its leaves resolves instead of cascading into an unknown-identifier error.
		for _, sub := range recovered {
			c.bindPatMode(scope, lvl, sub, c.freshAt(lvl), nil, scrutineeMode, leafTypes, emit, purpose)
		}
		c.recordPatType(purpose, p, scrutinee)
		return &soltype.ObjectPat{Fields: fields, Rest: restPat}

	case *ast.InstancePat:
		return c.bindInstancePat(scope, lvl, p, scrutinee, concrete, scrutineeMode, leafTypes, emit, purpose)

	case *ast.ExtractorPat:
		return c.bindExtractorPat(scope, lvl, p, scrutinee, scrutineeMode, leafTypes, emit, purpose)

	default:
		// A bare RestPat is only meaningful inside a tuple or object. Report and bind
		// nothing.
		c.reportPatUnsupported(purpose, pat)
		return &soltype.WildcardPat{}
	}
}

// projectField lowers the scrutinee's `name` field into a fresh variable through the
// member-lookup requirement, returning that variable and the concrete field type to thread
// beside it. It is the one field projection, shared by an object pattern's key-value arm
// and the UCS IR's field step, so the two cannot drift.
//
// optional relaxes the requirement to tolerate an absent field, which a destructuring
// default asks for. blame is the node the requirement is anchored to.
//
// An object pattern's SHORTHAND arm does not call this. It binds the projection as the leaf
// itself rather than handing it to a sub-pattern, so it needs neither the concrete field
// type nor the upper bound below, and pinning there would make a `&mut` leaf invariantly
// exact against the scrutinee's element. See applyBindMode's bmMut arm.
func (c *checker) projectField(
	blame ast.Node, lvl int, scrutinee, concrete soltype.Type, name string, optional bool, purpose bindPurpose,
) (proj, projConcrete soltype.Type) {
	beta := c.readPatternField(blame, lvl, scrutinee, name, optional, purpose)
	// When the scrutinee is a concrete object, pin beta's upper bound to the field type.
	// propReq gives beta the field only as a lower bound, which cannot reject a refutable
	// literal sub-pattern of the wrong kind. The upper bound makes a nested literal flow
	// against the real field type, so `{x: "hi"}` against `{x: number}` reports the
	// mismatch.
	//
	// An optional property gets no pin. Reading `x` off `{x?: number}` produces
	// `number | undefined`, so a bound of `number` would reject the `undefined` half of the
	// value the field actually holds.
	if obj, ok := scrutinee.(*soltype.ObjectType); ok {
		if prop, found := obj.Prop(name); found && !prop.Optional {
			c.constrain(blame, beta, prop.Type)
		}
	}
	return beta, fieldConcrete(concrete, name)
}

// arityErrorSpan returns the span a TuplePatternArityError underlines. got is the value's
// element count and count is the number of fixed elements in the pattern. When the value is
// shorter and elemAt is non-nil, the span runs from the first pattern element the value has no
// element for through the last fixed element, so `val [a, b, c] = [1]` underlines `b, c`.
// Otherwise it is the span of whole.
func arityErrorSpan(whole ast.Node, elemAt func(int) ast.Node, got, count int) ast.Span {
	if elemAt == nil || got >= count {
		return whole.Span()
	}
	return ast.MergeSpans(elemAt(got).Span(), elemAt(count-1).Span())
}

// projectTuple lowers the scrutinee's first count elements into fresh variables through one
// whole-tuple requirement, returning those variables and the grounded scrutinee and concrete
// tuples a `...rest` reads its suffix out of. It is the one tuple projection, shared by a
// tuple pattern and the UCS IR's tuple test, so the two cannot drift.
//
// inexact relaxes the requirement to "a tuple at least this long", which a trailing rest
// asks for. An exact requirement is what rejects a wrong arity. blame anchors the
// requirement, and blameElem anchors each element's upper bound, so a caller holding
// sub-patterns can underline the offending element rather than the whole shape. Pass nil for
// blameElem to anchor every pin to blame.
//
// A wrong arity in a binding walk is a TuplePatternArityError. It underlines the pattern
// elements the value has no element for when blameElem is non-nil and the value is too short,
// and blame otherwise. In a projection it is the engine's TupleLengthMismatchError, which
// underlines the value's source.
func (c *checker) projectTuple(
	blame ast.Node, lvl int, scrutinee, concrete soltype.Type, count int, inexact bool, blameElem func(int) ast.Node, purpose bindPurpose,
) (elems []soltype.Type, scrutTup, concreteTup *soltype.TupleType) {
	elems = make([]soltype.Type, count)
	for i := range elems {
		elems[i] = c.freshAt(lvl)
	}
	// Each αi lowers from the scrutinee's matching element, so a sub-pattern binds at that
	// element's type.
	req := &soltype.TupleType{Elems: elems, Inexact: inexact}
	queued := len(c.ctx.pendingRigidLts)
	errs := c.ctx.Constrain(scrutinee, req)
	// A length mismatch against req means the pattern's arity is wrong for the value. In a
	// binding walk the value's source can sit far from here, as with `val [a, b, c] = t`
	// where t's tuple annotation is on a parameter, so the error names the pattern instead.
	// A projection checks a second value such as a val-else fallback against a pattern the
	// binding walk already accepted, so the fallback is the thing to fix and keeps the blame.
	if purpose == forBinding {
		for i, e := range errs {
			if mismatch, ok := e.(*TupleLengthMismatchError); ok && mismatch.Super == req {
				errs[i] = &TuplePatternArityError{
					At:       arityErrorSpan(blame, blameElem, len(mismatch.Sub.Elems), count),
					Value:    mismatch.Sub,
					Expected: count,
					AtLeast:  inexact,
					prov:     c.prov,
				}
			}
		}
	}
	c.blameConstraintErrors(blame, errs)
	c.siteRigidLifetimeChecks(blame, queued)
	// Both shapes are spliced once, since every read by the caller is by index. See
	// groundedTuple.
	scrutTup, _ = c.groundedTuple(scrutinee)
	// Child concrete types come from the threaded concrete tuple, not from the scrutinee. At
	// a nested level the scrutinee is the parent's element variable, so only the threaded
	// concrete still carries the element shape a borrowed leaf must inspect to decide
	// whether to borrow.
	concreteTup = c.concreteTupleShape(concrete)
	// When the scrutinee is a concrete tuple, pin each αi's upper bound to the matching
	// element. The requirement above gives αi the element only as a lower bound, which
	// cannot reject a refutable literal sub-pattern of the wrong kind. The upper bound makes
	// a nested literal flow against the real element type, so `[a, "hi"]` against
	// `[number, number]` reports the mismatch.
	if scrutTup != nil {
		for i := range elems {
			if i >= len(scrutTup.Elems) {
				continue
			}
			node := blame
			if blameElem != nil {
				node = blameElem(i)
			}
			c.constrain(node, elems[i], scrutTup.Elems[i])
		}
	}
	return elems, scrutTup, concreteTup
}

// splitTupleRest splits a tuple pattern's elements at its first `...rest`. fixed holds the
// elements before it, which bind positionally. rest is that element when it is the
// pattern's last, the only position with a suffix to bind. Otherwise recovered holds it
// and everything after, none of which sits at a known index: the rest stands for a run of
// elements whose length nothing pins down. A pattern with no rest is all fixed.
func splitTupleRest(elems []ast.Pat) (fixed []ast.Pat, rest *ast.RestPat, recovered []ast.Pat) {
	for i, e := range elems {
		r, isRest := e.(*ast.RestPat)
		if !isRest {
			continue
		}
		if i == len(elems)-1 {
			return elems[:i], r, nil
		}
		return elems[:i], nil, elems[i:]
	}
	return elems, nil, nil
}

// reportInteriorRests reports, as unsupported, each tuple or extractor pattern in p whose
// rest is not its last element. Only a trailing rest has a suffix to bind.
func (c *checker) reportInteriorRests(p ast.Pat) {
	if p != nil {
		p.Accept(&interiorRestReporter{c: c})
	}
}

// interiorRestReporter is the walk reportInteriorRests runs over a pattern.
type interiorRestReporter struct {
	ast.DefaultVisitor
	c *checker
}

func (r *interiorRestReporter) EnterPat(p ast.Pat) bool {
	var elems []ast.Pat
	switch p := p.(type) {
	case *ast.TuplePat:
		elems = p.Elems
	case *ast.ExtractorPat:
		elems = p.Args
	}
	if _, _, recovered := splitTupleRest(elems); len(recovered) > 0 {
		r.c.reportUnsupported(recovered[0])
	}
	return true
}

// bindRecoveredElem binds a tuple element the walk could not place, reached only after a
// non-trailing `...rest` was reported. A fresh variable keeps its leaves defined so a later
// reference does not cascade. A rest is unwrapped, since bindPatMode rejects a bare one.
func (c *checker) bindRecoveredElem(scope *Scope, lvl int, e ast.Pat, scrutineeMode bindMode, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) soltype.Pat {
	if r, isRest := e.(*ast.RestPat); isRest {
		sub := c.bindPatMode(scope, lvl, r.Pattern, c.freshAt(lvl), nil, scrutineeMode, leafTypes, emit, purpose)
		return &soltype.RestPat{Pattern: sub}
	}
	return c.bindPatMode(scope, lvl, e, c.freshAt(lvl), nil, scrutineeMode, leafTypes, emit, purpose)
}

// tupleRestType resolves what a trailing `...rest` binds: the scrutinee's elements past the
// fixed prefix, re-gathered into a tuple. An inexact scrutinee hands its open tail on. With
// no tuple shape, as for an un-annotated parameter, the leftover is still SOME tuple, so it
// binds a variable bounded below by `[...]`. Unbounded it would coalesce to `never`, which
// lets a caller assign the result to anything. restConcrete drives the borrow wrap.
func (c *checker) tupleRestType(lvl int, node ast.Node, scrutinee soltype.Type, scrutTup, concreteTup *soltype.TupleType, prefix int) (bind, restConcrete soltype.Type) {
	// A variadic scrutinee's rest holds the fixed values past the pattern's prefix and then
	// its middle, so `[a, ...rest]` over `[number, ...Array<string>]` binds `Array<string>`.
	// A prefix reaching into the middle is rejected by the requirement projectTuple emits,
	// since the middle may be empty.
	if shape, ok := c.ctx.variadicShape(scrutinee); ok && prefix <= len(shape.prefix) {
		rest := c.ctx.variadicTuple(shape.prefix[prefix:], shape.rest, shape.suffix)
		return rest, rest
	}
	// A prefix reaching into the middle of a variadic scrutinee with no fixed suffix leaves
	// the rest of the middle, so `[a, b, ...rest]` over `[number, ...Array<string>]` binds
	// `Array<string>`. A match arm reaches this, since its tuple test checks the length.
	if shape, ok := c.ctx.variadicShape(scrutinee); ok && len(shape.suffix) == 0 && shape.rest != nil {
		rest := c.ctx.variadicTuple(nil, shape.rest, nil)
		return rest, rest
	}
	if rest, ok := c.unionTupleRest(scrutinee, prefix); ok {
		return rest, rest
	}
	tup, ok := c.restTupleShape(scrutinee, scrutTup, concreteTup)
	if !ok || len(tup.Elems) < prefix {
		v := c.freshAt(lvl)
		c.constrain(node, &soltype.TupleType{Inexact: true}, v)
		return v, nil
	}
	suffix := &soltype.TupleType{
		Elems:   slices.Clone(tup.Elems[prefix:]),
		Inexact: tup.Inexact,
	}
	return suffix, suffix
}

// unionTupleRest returns the suffix from index `prefix` of each tuple member of `scrutinee`, a
// union of tuples, joined into one union. So `[a, ...rest]` over `[number] | [number, string]`
// binds `[] | [string]`. A member too short for `prefix` is left out, since a tuple test of
// that arity passes no such member. It reports false when `scrutinee` is not a union, when a
// member is not a tuple it can read, or when no member is long enough.
func (c *checker) unionTupleRest(scrutinee soltype.Type, prefix int) (soltype.Type, bool) {
	u, isUnion := groundedCarrier(scrutinee).(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	var rests []soltype.Type
	for _, member := range u.Types {
		if shape, ok := c.ctx.variadicShape(member); ok {
			if prefix <= len(shape.prefix) {
				rests = append(rests, c.ctx.variadicTuple(shape.prefix[prefix:], shape.rest, shape.suffix))
				continue
			}
			if len(shape.suffix) > 0 {
				return nil, false
			}
			rests = append(rests, c.ctx.variadicTuple(nil, shape.rest, nil))
			continue
		}
		tup, ok := c.groundedTuple(soltype.CarrierOf(member))
		if !ok {
			return nil, false
		}
		if len(tup.Elems) < prefix {
			continue
		}
		rests = append(rests, &soltype.TupleType{Elems: slices.Clone(tup.Elems[prefix:]), Inexact: tup.Inexact})
	}
	if len(rests) == 0 {
		return nil, false
	}
	return newUnion(c.ctx, rests), true
}

// restTupleShape picks the tuple a rest reads its suffix out of. It takes concreteTup at a
// nested level and scrutTup at a top-level destructuring. Otherwise it grounds the scrutinee,
// then the scrutinee coalesced to the shape its bounds have fixed, through concreteTupleShape,
// so a union of tuples of one arity reads as their elementwise union.
//
// Both shapes are nil when the initializer references another module-level binding, whose
// variable is coalesced to its bound shape. They are also nil for a match arm reached as a
// join, which walkFallthrough types without the tuple test its paths passed.
func (c *checker) restTupleShape(scrutinee soltype.Type, scrutTup, concreteTup *soltype.TupleType) (*soltype.TupleType, bool) {
	if concreteTup != nil {
		return concreteTup, true
	}
	if scrutTup != nil {
		return scrutTup, true
	}
	if tup := c.concreteTupleShape(scrutinee); tup != nil {
		return tup, true
	}
	if _, isVar := scrutinee.(*soltype.TypeVarType); !isVar {
		return nil, false
	}
	if tup := c.concreteTupleShape(groundedCarrier(scrutinee)); tup != nil {
		return tup, true
	}
	return nil, false
}

// concreteTupleShape resolves the statically known tuple a destructured leaf reads its
// element out of, and nil for a type that fixes no element. It is the tuple twin of
// fieldConcrete's union arm: a tuple grounds through groundedTuple, and a union of tuples
// grounds to the elementwise union of theirs. So `[a, b]` over
// `&[{p: number}, string] | &[{q: number}, string]` reads its first element as
// `{p: number} | {q: number}` and borrows it rather than moving it out.
//
// The members must agree on arity, since one element position has to name one type. An
// inexact member fixes no arity at all.
func (c *checker) concreteTupleShape(t soltype.Type) *soltype.TupleType {
	if tup, ok := c.groundedTuple(t); ok {
		return tup
	}
	u, isUnion := t.(*soltype.UnionType)
	if !isUnion || len(u.Types) == 0 {
		return nil
	}
	members := make([]*soltype.TupleType, len(u.Types))
	for i, member := range u.Types {
		tup, ok := c.groundedTuple(member)
		if !ok || tup.Inexact {
			return nil
		}
		if i > 0 && len(tup.Elems) != len(members[0].Elems) {
			return nil
		}
		members[i] = tup
	}
	elems := make([]soltype.Type, len(members[0].Elems))
	for i := range elems {
		at := make([]soltype.Type, len(members))
		for j, m := range members {
			at[j] = m.Elems[i]
		}
		// No Context, so subsumption does not run. See peelBorrowUnion.
		elems[i] = newUnion(nil, at)
	}
	return &soltype.TupleType{Elems: elems}
}

// groundedTuple splices every `...P` spread into position so elements can be read by index,
// grounding `[number, ...Pair]` over `type Pair = [string, boolean]` to
// `[number, string, boolean]`. ok=false past an abstract spread, where no position is fixed.
func (c *checker) groundedTuple(t soltype.Type) (*soltype.TupleType, bool) {
	tup, ok := t.(*soltype.TupleType)
	if !ok {
		return nil, false
	}
	return newTypeEvaluator(c.ctx, newSeenPairs()).groundTuple(tup)
}

// objectRestType resolves what an object pattern's `...rest` binds: the scrutinee's members
// minus the keys its fields name, typed as the fresh object JavaScript's rest builds at run
// time rather than as `Omit<T, K>`. restMember decides each surviving member's form. A union
// scrutinee distributes, so each member contributes its own leftover and the rest binds their
// union. `{kind, ...rest}` over `{kind: "a", x: number} | {kind: "b", y: string}` binds rest
// at `{x: number} | {y: string}`. With no ground object shape it binds a variable bounded
// below by `{...}`, tupleRestType's twin, and inferFunc opens such a parameter so a caller
// can fill the rest.
func (c *checker) objectRestType(lvl int, node ast.Node, scrutinee, concrete soltype.Type, named set.Set[string]) (bind, restConcrete soltype.Type) {
	objs, ok := c.restObjectShapes(scrutinee, concrete)
	if !ok {
		v := c.freshAt(lvl)
		c.constrain(node, &soltype.ObjectType{Inexact: true}, v)
		return v, nil
	}
	leftovers := make([]soltype.Type, len(objs))
	for i, obj := range objs {
		leftovers[i] = objectLeftover(obj, named)
	}
	// No Context, so subsumption does not run. See peelBorrowUnion.
	leftover := newUnion(nil, leftovers)
	return leftover, leftover
}

// objectLeftover returns the members of obj whose names the `named` set lacks, each in the
// form restMember gives it. The result keeps obj's exactness.
func objectLeftover(obj *soltype.ObjectType, named set.Set[string]) *soltype.ObjectType {
	// A setter reads as `undefined` unless a getter shares its name, so the getter names
	// are collected before any member is converted.
	getters := set.NewSet[string]()
	for _, el := range obj.Elems {
		if g, isGetter := el.(*soltype.GetterElem); isGetter {
			getters.Add(g.Name)
		}
	}
	elems := make([]soltype.ObjTypeElem, 0, len(obj.Elems))
	for _, el := range obj.Elems {
		if named.Contains(soltype.ObjElemName(el)) {
			continue
		}
		if kept, keep := restMember(el, getters); keep {
			elems = append(elems, kept)
		}
	}
	return &soltype.ObjectType{Elems: elems, Inexact: obj.Inexact}
}

// restMember gives one leftover member the form it takes in the object a rest builds. A rest
// READS each name off the scrutinee and stores the result, so the leftover holds data
// properties rather than the accessors the scrutinee declared.
//
//   - A getter is read once and its result stored, so it becomes a plain property at the
//     getter's own type. `{x, ...rest}` over `{x: number, get y(&self) -> string}` binds rest
//     at `{y: string}`. The property is writable, since a write after the copy mutates the
//     fresh object and never reaches the getter. A `throws` the getter declares is raised at
//     the destructuring itself, so the stored property does not carry it.
//   - A setter whose name has no getter reads as `undefined`, which is what the copy stores,
//     so it becomes a property at `undefined` rather than being dropped. getters holds the
//     names that do have one; a setter listed there is dropped, since that getter's arm has
//     already contributed the property.
//
// Every other member carries through unchanged. keep=false marks a dropped member.
func restMember(el soltype.ObjTypeElem, getters set.Set[string]) (soltype.ObjTypeElem, bool) {
	switch el := el.(type) {
	case *soltype.GetterElem:
		return &soltype.PropertyElem{Name: el.Name, Type: el.Type}, true
	case *soltype.SetterElem:
		if getters.Contains(el.Name) {
			return nil, false
		}
		return &soltype.PropertyElem{Name: el.Name, Type: &soltype.UndefinedType{}}, true
	default:
		return el, true
	}
}

// restObjectShapes reports the objects a rest reads its leftover members out of, the object
// twin of restTupleShape. It returns one object for an object type and one per member for a
// union whose members all ground to objects. It tries the threaded concrete type first, then
// the scrutinee, then the scrutinee coalesced to the shape its bounds have fixed. ok=false
// means none of them grounds.
func (c *checker) restObjectShapes(scrutinee, concrete soltype.Type) ([]*soltype.ObjectType, bool) {
	eval := newTypeEvaluator(c.ctx, newSeenPairs())
	if concrete != nil {
		if objs, ok := groundObjectMembers(eval, concrete); ok {
			return objs, true
		}
	}
	if scrutinee == nil {
		return nil, false
	}
	if objs, ok := groundObjectMembers(eval, scrutinee); ok {
		return objs, true
	}
	if _, isVar := scrutinee.(*soltype.TypeVarType); !isVar {
		return nil, false
	}
	return groundObjectMembers(eval, groundedCarrier(scrutinee))
}

// groundObjectMembers grounds t to the objects its union members stand for, expanding an
// alias on the way. A non-union t yields a single object, and a member that is itself an
// alias of a union contributes each of its members. ok=false when t, or any member of it,
// has no ground object shape, or when t is `never`.
func groundObjectMembers(eval *typeEvaluator, t soltype.Type) ([]*soltype.ObjectType, bool) {
	grounded := eval.groundObjectOperand(t)
	if obj, ok := groundObject(grounded); ok {
		return []*soltype.ObjectType{obj}, true
	}
	u, isUnion := grounded.(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	var objs []*soltype.ObjectType
	for _, member := range u.Types {
		memberObjs, ok := groundObjectMembers(eval, member)
		if !ok {
			return nil, false
		}
		objs = append(objs, memberObjs...)
	}
	return objs, len(objs) > 0
}

// bindInstancePat types a class-instance pattern `Name { x, y }`: it narrows the scrutinee
// to the named class, then binds each field sub-pattern against the projected member view.
// A missing field yields a MissingPropertyError; a non-class name an InstancePatternNotClassError.
func (c *checker) bindInstancePat(scope *Scope, lvl int, p *ast.InstancePat, scrutinee, concrete soltype.Type, scrutineeMode bindMode, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) soltype.Pat {
	// Record the pattern node's type against the scrutinee it matches, the same as the
	// sibling tuple/object cases, so hover and type-at-position resolve on the pattern.
	c.recordPatType(purpose, p, scrutinee)
	name := ast.QualIdentToString(p.ClassName)
	ct, ok := c.instancePatClass(scope, name)
	if !ok {
		c.reportPat(purpose, &InstancePatternNotClassError{Node: p, Name: name})
		// Bind the inner fields against a fresh var so a later reference to a bound leaf
		// stays defined without a second cascade error against the real scrutinee.
		obj, _ := c.bindPatMode(scope, lvl, p.Object, c.freshAt(lvl), nil, scrutineeMode, leafTypes, emit, purpose).(*soltype.ObjectPat)
		return &soltype.InstancePat{ClassName: name, Object: obj}
	}
	// Hover reads the class this name resolves to from the recorded type.
	c.recordPatternClass(p.ClassName, ct)
	target, targetConcrete := c.narrowToClass(lvl, p, ct, scrutinee, concrete, nil)
	obj, _ := c.bindPatMode(scope, lvl, p.Object, target, targetConcrete, scrutineeMode, leafTypes, emit, purpose).(*soltype.ObjectPat)
	return &soltype.InstancePat{ClassName: ct.Name, Object: obj}
}

// narrowToClass narrows scrutinee to the class ct and returns the instance member view its
// fields project out of, along with the concrete type to thread beside it. Both come back
// as the scrutinee and concrete passed in when the class has no projectable body.
//
// It is the narrowing half of an instance pattern, shared with the UCS IR's class test so
// the two cannot drift. blame is the node the narrowing constraint is anchored to: the
// written pattern for bindInstancePat, the tag test's class name for the IR. shape is the
// scrutinee's union structure as it stood before any arm bound, and nil when the caller holds
// no such snapshot, in which case the scrutinee is grounded here.
func (c *checker) narrowToClass(
	lvl int, blame ast.Node, ct *soltype.ClassType, scrutinee, concrete, shape soltype.Type,
) (target, targetConcrete soltype.Type) {
	sc, isClass := c.classCarrier(scrutinee)

	// A scrutinee whose class extends ct is already an instance of it, so the pattern narrows
	// nothing. Its fields project out of the scrutinee's own view of ct, which carries the
	// arguments the scrutinee fixes, so a `Failure{payload}` arm over a `Timeout<number>`
	// binds `payload` as `number`.
	if isClass && sc.Name != ct.Name {
		if up, reaches, _ := c.ctx.ancestorInstance(sc, ct.Name); reaches {
			if body, ok := c.ctx.projectClassBody(up); ok {
				return body, body
			}
			return scrutinee, concrete
		}
	}

	inst := c.freshClassInstance(ct, lvl)

	// A union scrutinee whose members include instances of ct, directly or through a
	// subclass, narrows to those members. `AppError{code}` over `ParseError | OtherError`
	// keeps `ParseError`. Each kept member's view of ct flows into the fresh instance, so
	// the instance's arguments cover every member the pattern can match.
	if shape == nil {
		shape = groundedCarrier(scrutinee)
	}
	if ups := c.unionMembersAsClass(shape, ct.Name); len(ups) > 0 {
		for _, up := range ups {
			c.constrain(blame, up, inst)
		}
		if body, ok := c.ctx.projectClassBody(inst); ok {
			return body, body
		}
		return scrutinee, concrete
	}

	// The pattern narrows the scrutinee to the named class. The instance flows into the
	// scrutinee, so a scrutinee that cannot be this class is rejected here.
	c.constrain(blame, inst, scrutinee)

	// Project the scrutinee's own instance when it names the same class, so its concrete
	// arguments give the field types directly; a downcast falls back to the asserted instance.
	projected := inst
	if isClass && sc.Name == ct.Name {
		projected = sc
	}
	if body, ok := c.ctx.projectClassBody(projected); ok {
		return body, body
	}
	return scrutinee, concrete
}

// unionMembersAsClass returns, for each member of the union shape whose class is className
// or extends it, that member's instance of className. It returns nothing when shape is not a
// union, or when some other member could still hold an instance of className. A class that
// does not extend className, a primitive, a literal, `null`, and `undefined` cannot hold
// one. Any other member can, such as a type parameter `U` that a caller instantiates as the
// class itself. So can a class whose extends edges are not resolved yet.
func (c *checker) unionMembersAsClass(shape soltype.Type, className string) []*soltype.ClassType {
	u, isUnion := soltype.CarrierOf(shape).(*soltype.UnionType)
	if !isUnion {
		return nil
	}

	var ups []*soltype.ClassType
	for _, member := range u.Types {
		sc, ok := c.classCarrier(member)
		if !ok {
			switch soltype.CarrierOf(member).(type) {
			case *soltype.PrimType, *soltype.LitType, *soltype.NullType, *soltype.UndefinedType:
				continue
			}
			return nil
		}

		up, reaches, settled := c.ctx.ancestorInstance(sc, className)
		if !settled {
			return nil
		}
		if reaches {
			ups = append(ups, up)
		}
	}

	return ups
}

// recordPatternClass records ct, the class an instance or extractor pattern names with
// qi, against the last name of qi, so `Expr.Num(v)` records the variant class on `Num`.
func (c *checker) recordPatternClass(qi ast.QualIdent, ct *soltype.ClassType) {
	c.recordType(ast.LastIdent(qi), ct)
}

// bindExtractorPat types an extractor pattern `Name(a, b)`. It narrows the scrutinee to the
// subject of the named value's `[Symbol.customMatcher]`, then binds each argument against
// a value of the tuple the matcher returns. A name extractorSignature cannot resolve is
// reported with the error it returns, and a wrong count is an ExtractorPatternArityError.
func (c *checker) bindExtractorPat(scope *Scope, lvl int, p *ast.ExtractorPat, scrutinee soltype.Type, scrutineeMode bindMode, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) soltype.Pat {
	// Record the pattern node's type against the scrutinee it matches, the same as the
	// sibling tuple/object cases, so hover and type-at-position resolve on the pattern.
	c.recordPatType(purpose, p, scrutinee)
	name := ast.QualIdentToString(p.Name)
	sig, lookupErr := c.extractorSignature(scope, lvl, p, p.Name)
	if lookupErr != nil {
		// The parser already reported a name written up to its `.`, such as `Color.`.
		if !ast.EndsInEmptyName(p.Name) {
			c.reportPat(purpose, lookupErr)
		}
		// Bind each argument against a fresh var so its leaves stay defined and a later
		// reference does not cascade into an unknown-identifier error.
		args := make([]soltype.Pat, len(p.Args))
		for i, a := range p.Args {
			args[i] = c.bindPatMode(scope, lvl, a, c.freshAt(lvl), nil, scrutineeMode, leafTypes, emit, purpose)
		}
		return &soltype.ExtractorPat{Name: name, Args: args}
	}
	// Hover reads the class this name resolves to from the recorded type.
	if ct, ok := c.resolveQualClassType(scope, p.Name); ok {
		c.recordPatternClass(p.Name, ct)
	}
	params := c.narrowToExtractor(p, sig, scrutinee)
	fixed, rest, recovered := splitTupleRest(p.Args)
	if len(recovered) > 0 {
		c.reportPatUnsupported(purpose, recovered[0])
	}
	hasRest := rest != nil || len(recovered) > 0
	if err := extractorArityError(p, name, params, len(fixed), hasRest); err != nil {
		c.reportPat(purpose, err)
	}
	args := make([]soltype.Pat, 0, len(p.Args))
	for i, a := range fixed {
		valueType, ok := extractedValue(params, i)
		if !ok {
			valueType = c.freshAt(lvl)
		}
		args = append(args, c.bindPatMode(scope, lvl, a, valueType, valueType, scrutineeMode, leafTypes, emit, purpose))
	}
	if rest != nil {
		suffix, ok := c.extractedSuffix(params, len(fixed))
		if !ok {
			suffix = c.freshAt(lvl)
		}
		sub := c.bindPatMode(scope, lvl, rest.Pattern, suffix, suffix, scrutineeMode, leafTypes, emit, purpose)
		args = append(args, &soltype.RestPat{Pattern: sub})
	}
	for _, e := range recovered {
		args = append(args, c.bindRecoveredElem(scope, lvl, e, scrutineeMode, leafTypes, emit, purpose))
	}
	return &soltype.ExtractorPat{Name: name, Args: args}
}

// The helpers below read the values an extractor yields from params, the parameters of
// the signature extractorSignature returns. Each parameter is one value, except a final
// rest parameter, which matcherSignature mints for a variadic matcher tuple. Its type is
// the type of every value from its position on, so `[number, ...Array<string>]` yields
// one `number` and then any number of `string` values.

// fixedValues returns how many values params yields at fixed positions, and whether more
// may follow them.
func fixedValues(params []*soltype.FuncParam) (int, bool) {
	if n := len(params); n > 0 && params[n-1].Rest {
		return n - 1, true
	}
	return len(params), false
}

// extractedValue returns the type of the value params yields at position i, and false
// when it yields none there.
func extractedValue(params []*soltype.FuncParam, i int) (soltype.Type, bool) {
	fixed, variadic := fixedValues(params)
	switch {
	case i < fixed:
		return params[i].Type, true
	case variadic:
		return params[fixed].Type, true
	}
	return nil, false
}

// extractedSuffix returns the type of the values params yields from position from on,
// which is what a trailing rest in an extractor pattern binds, and false when from is past
// the values it yields. It is a tuple of their types. When the values do not end it is a
// variadic tuple, which keeps the fixed values still ahead of the tail at their positions,
// so `C(a, ...rest)` over a matcher returning `[number, string, ...Array<boolean>]` binds
// `rest` as `[string, ...Array<boolean>]`.
func (c *checker) extractedSuffix(params []*soltype.FuncParam, from int) (soltype.Type, bool) {
	fixed, variadic := fixedValues(params)
	if from > fixed && !variadic {
		return nil, false
	}
	elems := make([]soltype.Type, 0, len(params))
	for i := from; i < fixed; i++ {
		elems = append(elems, params[i].Type)
	}
	if variadic {
		return c.ctx.variadicTuple(elems, params[fixed].Type, nil), true
	}
	return &soltype.TupleType{Elems: elems}, true
}

// extractorArityError returns the error for a pattern taking taken values against the
// values params yields, or nil when the counts fit. hasRest says the pattern ends in a
// rest, so it takes taken values and any number more. Positions past an extractor's fixed
// values are read from its variadic tail when it has one.
func extractorArityError(node ast.Node, name string, params []*soltype.FuncParam, taken int, hasRest bool) *ExtractorPatternArityError {
	fixed, variadic := fixedValues(params)
	var fits bool
	switch {
	case variadic && hasRest:
		fits = true
	case variadic:
		fits = taken >= fixed
	case hasRest:
		fits = taken <= fixed
	default:
		fits = taken == fixed
	}
	if fits {
		return nil
	}
	return &ExtractorPatternArityError{
		Node: node, Name: name, Expected: fixed, ExpectedAtLeast: variadic, Got: taken, AtLeast: hasRest,
	}
}

// narrowToExtractor narrows scrutinee to sig's return type, the matcher's subject, and
// returns sig's parameters, one per extracted value, read at the scrutinee's own type
// arguments. sig is the signature extractorSignature returns.
//
// It is the narrowing half of an extractor pattern, shared with the UCS IR's extractor test
// so the two cannot drift. blame is the node the narrowing constraint is anchored to: the
// written pattern for bindExtractorPat, the tag test's name for the IR. The caller checks
// the returned count against how many values its pattern takes.
func (c *checker) narrowToExtractor(blame ast.Node, sig *soltype.FuncType, scrutinee soltype.Type) []*soltype.FuncParam {
	// The scrutinee's instance of the subject's class is read before narrowing. The
	// narrowing constraint adds sig.Ret to a var scrutinee's lower bounds, after which the
	// var carries two instances of the class and names neither.
	ret, isClass := sig.Ret.(*soltype.ClassType)
	var sc *soltype.ClassType
	if isClass {
		sc, isClass = c.scrutineeInstance(scrutinee, ret.Name)
	}
	// The matched value is an instance of the matcher's subject. Narrow the scrutinee to
	// it, the same assertion an instance pattern makes.
	c.constrain(blame, sig.Ret, scrutinee)
	// Read the parameters at the scrutinee's concrete arguments by substituting them
	// directly, rather than relying on the narrowing constraint above to back-propagate them.
	if isClass {
		return paramsAtInstance(sig.Params, ret, sc)
	}
	return sig.Params
}

// scrutineeInstance returns the instance of the class named name that scrutinee holds, and
// false when it holds none or more than one. A scrutinee whose sole lower bound is an enum
// holds the variant among the enum's members, so a `MyOption<number>` scrutinee holds
// `MyOption.Some<number>` for the name `MyOption.Some`.
func (c *checker) scrutineeInstance(scrutinee soltype.Type, name string) (*soltype.ClassType, bool) {
	return soleLowerBound(scrutinee, func(x soltype.Type) (*soltype.ClassType, bool) {
		x = c.memberCarrier(x)
		if ct, ok := x.(*soltype.ClassType); ok {
			return ct, ct.Name == name
		}
		union, ok := x.(*soltype.UnionType)
		if !ok {
			return nil, false
		}
		for _, member := range union.Types {
			if ct, ok := member.(*soltype.ClassType); ok && ct.Name == name {
				return ct, true
			}
		}
		return nil, false
	})
}

// paramsAtInstance rewrites an extractor signature's parameter types from its return
// instance's argument vars (ret) to the scrutinee instance's concrete arguments (sc), so an
// extractor over a generic scrutinee reads its values at the scrutinee's arguments.
//
// For `static [Symbol.customMatcher]<U>(subject: Box<U>) -> [U]` the instantiated signature
// is `fn (u0) -> Box<u0>`, so ret is `Box<u0>`. Matching `Box(v)` against a `Box<string>`
// scrutinee makes sc `Box<string>`, so paramsAtInstance maps u0 to string and `v` binds at
// string. A non-generic signature, whose return carries no arguments, builds an empty
// substitution and returns the parameters unchanged.
func paramsAtInstance(params []*soltype.FuncParam, ret, sc *soltype.ClassType) []*soltype.FuncParam {
	subst := &typeSubst{
		types:     map[*soltype.TypeVarType]soltype.Type{},
		lifetimes: map[*soltype.LifetimeVar]soltype.Lifetime{},
	}
	for i := 0; i < min(len(ret.TypeArgs), len(sc.TypeArgs)); i++ {
		if v, ok := ret.TypeArgs[i].(*soltype.TypeVarType); ok {
			subst.types[v] = sc.TypeArgs[i]
		}
	}
	for i := 0; i < min(len(ret.LifetimeArgs), len(sc.LifetimeArgs)); i++ {
		if lv, ok := ret.LifetimeArgs[i].(*soltype.LifetimeVar); ok {
			subst.lifetimes[lv] = sc.LifetimeArgs[i]
		}
	}
	if len(subst.types) == 0 && len(subst.lifetimes) == 0 {
		return params
	}
	out := make([]*soltype.FuncParam, len(params))
	for i, param := range params {
		cp := *param
		cp.Type = param.Type.Accept(subst, soltype.Positive)
		out[i] = &cp
	}
	return out
}

// instancePatClass resolves an instance pattern's name to its class handle, honoring the
// same scope precedence a written class reference uses. It returns ok=false when the name
// is unbound or names a value or type parameter rather than a class.
func (c *checker) instancePatClass(scope *Scope, name string) (*soltype.ClassType, bool) {
	b, ok := c.lookupClassBinding(scope, name)
	if !ok {
		return nil, false
	}
	ct, ok := b.Type.(*soltype.ClassType)
	return ct, ok
}

// extractorSignature resolves an extractor pattern's name to the signature its arguments
// bind against, the one matcherSignature reads off the named value's
// `[Symbol.customMatcher]`. It looks the name up in the value sort, since a class binds its
// matcher on the value side of its dual type/value binding, and instantiates that value at
// lvl through bindingValue. A matcher declaring its own type parameters is instantiated as
// well. Instantiating per pattern gives two match arms each written `Box(v)` independent
// argument vars rather than one shared var.
//
// On failure it returns the error to report against node instead. A name that resolves to
// no value is an UnknownExtractorError, a value carrying no matcher is a
// MissingCustomMatcherError, and one whose matcher has the wrong shape is a
// MalformedCustomMatcherError.
func (c *checker) extractorSignature(scope *Scope, lvl int, node ast.Node, qi ast.QualIdent) (*soltype.FuncType, SolverError) {
	name := ast.QualIdentToString(qi)
	b, ok := c.resolveQualValue(scope, qi)
	if !ok || len(b.Schemes) == 0 {
		return nil, &UnknownExtractorError{Node: node, Name: name}
	}
	sig, fault := c.matcherSignature(c.bindingValue(lvl, b))
	switch fault {
	case matcherMissing:
		return nil, &MissingCustomMatcherError{Node: node, Name: name}
	case matcherMalformed:
		return nil, &MalformedCustomMatcherError{Node: node, Name: name}
	}
	if quantified(sig) {
		sig = c.ctx.instantiateFuncBinder(sig, lvl)
	}
	return sig, nil
}

// matcherFault says why a value is not an extractor.
type matcherFault int

const (
	// matcherMissing is a value that declares no `[Symbol.customMatcher]`.
	matcherMissing matcherFault = iota + 1
	// matcherMalformed is a matcher that is not one method taking one subject and
	// returning a tuple.
	matcherMalformed
)

// matcherSignature returns the extractor signature the `[Symbol.customMatcher]` method of
// a class value or enum variant describes, or the fault that keeps the value from being an
// extractor. The signature's parameters are the values the matcher's tuple holds, and its
// return is the matcher's subject, which is what narrowToExtractor narrows the scrutinee
// to. For `[Symbol.customMatcher](subject: Color.RGB) -> [number, number, number]` it is
// `fn (number, number, number) -> Color.RGB`. A tuple ending in `...Array<T>`, or an
// inexact one, ends the list with a rest parameter of type `T` or `unknown`. It keeps the
// matcher's binder.
func (c *checker) matcherSignature(value soltype.Type) (*soltype.FuncType, matcherFault) {
	obj, ok := c.classValueCarrier(value)
	if !ok {
		return nil, matcherMissing
	}
	member, ok := obj.ReadMember(soltype.CustomMatcherSymbolMember)
	if !ok {
		return nil, matcherMissing
	}
	method, ok := member.(*soltype.MethodElem)
	if !ok || len(method.Signatures) != 1 {
		return nil, matcherMalformed
	}
	matcher := method.Signatures[0]
	fields, ok := matcher.Ret.(*soltype.TupleType)
	if !ok || len(matcher.Params) != 1 {
		return nil, matcherMalformed
	}
	params := make([]*soltype.FuncParam, 0, len(fields.Elems)+1)
	for i, field := range fields.Elems {
		param := &soltype.FuncParam{Pattern: &soltype.IdentPat{Name: fmt.Sprintf("arg%d", i)}, Type: field}
		if spread, isSpread := field.(*soltype.RestSpreadType); isSpread {
			// Only a final spread leaves the positions before it fixed.
			if i != len(fields.Elems)-1 {
				return nil, matcherMalformed
			}
			elem, ok := c.ctx.arrayElem(spread.Operand)
			if !ok {
				elem = &soltype.UnknownType{}
			}
			param.Type, param.Rest = elem, true
		}
		params = append(params, param)
	}
	if fields.Inexact {
		params = append(params, &soltype.FuncParam{
			Pattern: &soltype.IdentPat{Name: "rest"}, Type: &soltype.UnknownType{}, Rest: true,
		})
	}
	return &soltype.FuncType{
		TypeParams:     matcher.TypeParams,
		LifetimeParams: matcher.LifetimeParams,
		Params:         params,
		Ret:            matcher.Params[0].Type,
	}, 0
}

// resolveQualValue resolves a qualified identifier to its value binding. A bare name
// resolves through lookupValueBinding. A member name `Foo.bar` resolves its left through the
// namespace sort, then reads the member from that namespace's own value map, the same
// non-lexical member resolution resolvePath uses for a member-access expression.
func (c *checker) resolveQualValue(scope *Scope, qi ast.QualIdent) (ValueBinding, bool) {
	switch q := qi.(type) {
	case *ast.Ident:
		return c.lookupValueBinding(scope, q.Name)
	case *ast.Member:
		ns, ok := c.resolveQualNamespace(scope, q.Left)
		if !ok {
			return ValueBinding{}, false
		}
		b, ok := ns.Values[q.Right.Name]
		return b, ok
	}
	return ValueBinding{}, false
}

// resolveQualNamespace resolves a qualified identifier to a namespace. A bare name
// resolves through the namespace sort; a member name walks the nested namespace map.
func (c *checker) resolveQualNamespace(scope *Scope, qi ast.QualIdent) (*Namespace, bool) {
	switch q := qi.(type) {
	case *ast.Ident:
		return scope.GetNamespace(q.Name)
	case *ast.Member:
		parent, ok := c.resolveQualNamespace(scope, q.Left)
		if !ok {
			return nil, false
		}
		ns, ok := parent.Nested[q.Right.Name]
		return ns, ok
	}
	return nil, false
}

// resolveQualClassType resolves a qualified identifier to the class handle it names in the
// type sort. A bare name resolves through lookupClassBinding, honoring the class-namespace
// precedence a written class reference uses. A member name `Color.RGB` reads the handle from
// its namespace's own type map, so an enum variant resolves to its final variant class. It
// returns ok=false when the name is unbound or names a non-class binding.
func (c *checker) resolveQualClassType(scope *Scope, qi ast.QualIdent) (*soltype.ClassType, bool) {
	var b TypeBinding
	var ok bool
	switch q := qi.(type) {
	case *ast.Ident:
		b, ok = c.lookupClassBinding(scope, q.Name)
	case *ast.Member:
		ns, nsOK := c.resolveQualNamespace(scope, q.Left)
		if !nsOK {
			return nil, false
		}
		b, ok = ns.Types[q.Right.Name]
	}
	if !ok {
		return nil, false
	}
	ct, isClass := b.Type.(*soltype.ClassType)
	return ct, isClass
}

// freshClassInstance builds an instance of ct with a fresh inference var for each of the
// class's type parameters and a fresh lifetime for each lifetime parameter, so a pattern
// narrows a scrutinee to the class at unconstrained arguments the surrounding constraints
// then pin. A non-generic class yields the bare handle.
func (c *checker) freshClassInstance(ct *soltype.ClassType, lvl int) *soltype.ClassType {
	def, ok := c.ctx.classDef(ct.Name)
	if !ok {
		return &soltype.ClassType{Name: ct.Name, Final: ct.Final, Variant: ct.Variant}
	}
	var typeArgs []soltype.Type
	if len(def.TypeParams) > 0 {
		typeArgs = make([]soltype.Type, len(def.TypeParams))
		for i := range typeArgs {
			typeArgs[i] = c.freshAt(lvl)
		}
	}
	var ltArgs []soltype.Lifetime
	if len(def.LifetimeParams) > 0 {
		ltArgs = make([]soltype.Lifetime, len(def.LifetimeParams))
		for i := range ltArgs {
			ltArgs[i] = c.ctx.freshLifetime(lvl)
		}
	}
	return &soltype.ClassType{
		Name:         ct.Name,
		TypeArgs:     typeArgs,
		Defaults:     paramDefaults(def.TypeParams),
		LifetimeArgs: ltArgs,
		Final:        ct.Final,
		Variant:      ct.Variant,
	}
}

// applyLeafExtras resolves a destructured leaf's optional type annotation
// (`{x :: T}`, `[a :: T]`) and default value (`{x = d}`, `[a = d]`) against its
// leaf type, returning the type to bind. An annotation constrains the leaf type
// to satisfy it and is then adopted as the leaf's type, mirroring how an annotated
// `val` adopts its annotation. A default is required to satisfy that bound type
// and flows into it, so a leaf bound from an absent-but-defaulted field reads the
// default's type rather than `never`.
//
// A default replaces the value when it is `undefined`, so a bound type that is a union
// holding `undefined` loses that member and gains the default's type. Destructuring
// `[string | undefined]` with `[x = "hello"]` binds `x` as `string`. concrete is the
// leaf's statically known type, the same value bindPatMode receives, or nil. Without an
// annotation the union is read from it, since leafType is often a projection variable.
//
// The second result is the leaf's statically known type once the default applies. It is
// the narrowed union when concrete is non-nil and the default removed `undefined` from it,
// and concrete otherwise.
func (c *checker) applyLeafExtras(scope *Scope, lvl int, node ast.Node, leafType, concrete soltype.Type, typeAnn ast.TypeAnn, def ast.Expr) (soltype.Type, soltype.Type) {
	bound := leafType
	shape := concrete
	if typeAnn != nil {
		if annT, ok := c.resolveTypeAnn(scope, typeAnn, lvl); ok {
			c.constrain(node, leafType, annT)
			bound = annT
			shape = annT
		}
	}
	if shape == nil {
		shape = bound
	}
	if def != nil {
		// The members are read before the default flows into the bound, which would
		// otherwise add the default's own type to them.
		present, narrowed := c.definedMembers(shape)
		defT := c.inferExpr(scope, lvl, def)
		c.constrain(def, defT, bound)
		// The default is the value only when the field is absent, so it is not all the
		// leaf can hold.
		c.markOpenVar(bound)
		if narrowed {
			bound = newUnion(c.ctx, []soltype.Type{present, defT})
			// Without a known shape, present came from leafType's lower bounds, which can
			// still grow. The leaf's type stays unknown so it binds through a variable.
			if concrete != nil {
				return bound, bound
			}
		}
	}
	return bound, concrete
}

// definedMembers returns the members of t other than `undefined`, and false when t is not
// a union holding `undefined` beside something else. A variable is read through its lower
// bounds, and an alias, including one written as a member, is read through its body, so
// `"x" | MaybeS` over `type MaybeS = string | undefined` yields `"x" | string`.
func (c *checker) definedMembers(t soltype.Type) (soltype.Type, bool) {
	t = c.expandAliasChain(groundedCarrier(t))
	if union, ok := t.(*soltype.UnionType); ok {
		members := make([]soltype.Type, len(union.Types))
		for i, member := range union.Types {
			members[i] = c.expandAliasChain(member)
		}
		t = newUnion(c.ctx, members)
	}
	return narrowUnionMembers(t, func(m soltype.Type) bool {
		_, isUndefined := m.(*soltype.UndefinedType)
		return !isUndefined
	})
}

// applyBindMode wraps a destructured leaf's leaf type according to the scrutinee's
// binding mode and the leaf's own `mut` marker. It returns the type the leaf binds at.
//
//   - Owned scrutinee: the leaf is moved out. An unannotated `mut` leaf's binding may write
//     what it owns, so its literals widen to their primitives, as rule T9 in
//     planning/ownership_rules/requirements.md states for a writable slot. An annotated leaf
//     and a plain leaf keep the leaf's type.
//   - `&` scrutinee: the leaf is a shared borrow bounded by the scrutinee's lifetime.
//     A `mut` leaf is rejected and recovers as the shared borrow. Mutable access cannot
//     be projected out of an immutable borrow.
//   - `&mut` scrutinee: the leaf is a mutable borrow bounded by the scrutinee's
//     lifetime. The `mut` marker is redundant.
//
// The borrow wrap is gated on the concrete element being borrowable, mirroring
// fieldReadBorrow. A primitive or function element is copied, not borrowed, so it is
// returned unchanged. A leaf whose element shape is not statically known has a nil
// concrete and is also returned unchanged. This is the same conservative choice
// fieldReadBorrow makes for an unknown receiver. The exception is a read-through
// scrutinee. A leaf of unknown shape binds through it as a borrow at the scrutinee's
// lifetime, as fieldReadBorrow reads a field of unknown shape through a read-through
// receiver.
func (c *checker) applyBindMode(lvl int, node ast.Node, mut bool, leafType, concrete soltype.Type, scrutineeMode bindMode) soltype.Type {
	// Under `&`, an element typed by a rigid type parameter binds as a field read of it
	// does in fieldReadBorrow. Every other mode reads it as an element of unknown shape,
	// the same as one typed by an inference variable.
	rigid, isRigid := concrete.(*soltype.TypeVarType)
	isRigid = isRigid && rigid.Rigid != nil
	if isRigid {
		concrete = nil
	}
	switch scrutineeMode.borrow {
	case bmImm:
		if mut {
			c.report(&MutLeafThroughSharedBorrowError{Node: node})
		}
		if isRigid {
			v := c.freshAt(lvl)
			c.constrain(node, rigid, v)
			c.ctx.markRigidReadVar(v)
			return soltype.NewRef(false, scrutineeMode.lt, v)
		}
		if leaf, ok := c.bindNullableLeaf(lvl, node, leafType, scrutineeMode); ok {
			return leaf
		}
		if ri, ok := leafType.(soltype.RefInner); ok && soltype.BorrowableType(concrete) {
			return soltype.NewRef(false, scrutineeMode.lt, ri)
		}
		if v, isVar := leafType.(*soltype.TypeVarType); isVar && concrete == nil && scrutineeMode.readThrough {
			c.addReadThroughVar(v)
			return soltype.NewRef(false, scrutineeMode.lt, v)
		}
		return leafType
	case bmMut:
		if leaf, ok := c.bindNullableLeaf(lvl, node, leafType, scrutineeMode); ok {
			return leaf
		}
		if _, ok := leafType.(soltype.RefInner); ok && soltype.BorrowableType(concrete) {
			// Route the projection through a fresh variable rather than wrapping the
			// leaf type directly. A tuple or object pattern pins each leaf type to the
			// scrutinee's concrete element as an upper bound. That makes the leaf type
			// invariantly exact under the `&mut` wrapper, so an inexact write
			// requirement `&mut {y, ...}` would clash with the exact element. The fresh
			// variable takes the leaf type only as a lower bound. Its shape stays free to
			// absorb the write requirement.
			v := c.freshAt(lvl)
			c.constrain(node, leafType, v)
			return soltype.NewRef(true, scrutineeMode.lt, v)
		}
		return leafType
	default: // bmOwned
		// An annotated leaf binds at its annotation as written, as an annotated `val mut`
		// declaration does. Widening it would let `val {mut q::{kind: "a"}} = p` write
		// `q.kind = "z"`.
		if mut && leafTypeAnn(node) == nil {
			return c.widenOwnedLeaf(lvl, node, leafType, concrete)
		}
		return leafType
	}
}

// bindNullableLeaf returns the type a leaf typed by a union with a `null` or `undefined` member
// binds at through a borrow. Those members stay outside the borrow, so a leaf of
// `{x: number} | undefined` binds at `&{x: number} | undefined`. It returns false for any other
// leaf type.
func (c *checker) bindNullableLeaf(lvl int, node ast.Node, leafType soltype.Type, scrutineeMode bindMode) (soltype.Type, bool) {
	u, isUnion := leafType.(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	present, nullish := splitNullish(u)
	if len(present) == 0 || len(nullish) == 0 {
		return nil, false
	}
	value := newUnion(nil, present)
	// A `mut` leaf under `&` is reported by the caller, so the present part is bound without it.
	borrow := c.applyBindMode(lvl, node, false, value, value, scrutineeMode)
	return newUnion(nil, append([]soltype.Type{borrow}, nullish...)), true
}

// splitNullish splits the members of u into those that are `null` or `undefined` and the rest.
func splitNullish(u *soltype.UnionType) (present, nullish []soltype.Type) {
	for _, member := range u.Types {
		if isNullishAtom(member) {
			nullish = append(nullish, member)
		} else {
			present = append(present, member)
		}
	}
	return present, nullish
}

// widenOwnedLeaf returns the type a `mut` leaf moved out of an owned scrutinee binds at.
// The leaf's binding may write every owned layer of the value, so the value's literals widen
// to their primitives, the destructuring analogue of `val mut q = p` in inferVarDeclInit.
// When the leaf's projected type is statically known, the result is that type widened, so
// `val [mut p] = [{y: 1}]` binds `p: {y: number}`. A primitive or function has no layer to
// write, so it keeps its literal, mirroring `val mut a = 1`. A union applies both rules
// member by member, so `p: [{a: 1} | "s"]` with `val [mut x] = p` binds
// `x: {a: number} | "s"`. When no member has a layer, the leaf keeps its leaf type.
//
// When the projected type is not statically known, concrete is nil. The leaf type then flows
// into the variable mutableSlotOf returns.
func (c *checker) widenOwnedLeaf(lvl int, node ast.Node, leafType, concrete soltype.Type) soltype.Type {
	if concrete != nil {
		members := []soltype.Type{concrete}
		if union, ok := concrete.(*soltype.UnionType); ok {
			members = union.Types
		}
		widened := make([]soltype.Type, len(members))
		hasLayer := false
		for i, member := range members {
			widened[i] = member
			if w, ok := widen(member).(soltype.RefInner); ok {
				widened[i] = w
				hasLayer = true
			}
		}
		if !hasLayer {
			return leafType
		}
		if len(widened) == 1 {
			return widened[0]
		}
		return newUnion(c.ctx, widened)
	}
	return c.mutableSlotOf(lvl, node, leafType)
}

// mutableSlotOf returns a fresh variable that t flows into, whose every lower bound has its
// literals widened to their primitives. So `{a: 1}` flowing in reads as `{a: number}`. This is
// the widening rule T9 in planning/ownership_rules/requirements.md gives a writable slot,
// such as the owned layers of a `mut` binding. The widening happens as each bound arrives, not when the variable
// is coalesced, so a write later in the same body checks against the widened bound. A
// primitive bound keeps its literal, as `val mut n = 1` does. The variable is also marked
// `Widenable`, which widens such a primitive in the coalesced display. node blames a widened
// bound that fails one of the variable's upper bounds.
func (c *checker) mutableSlotOf(lvl int, node ast.Node, t soltype.Type) *soltype.TypeVarType {
	v := c.freshAt(lvl)
	v.Widenable = true
	c.ctx.setSlotMode(v, slotMode{mutable: true})
	c.constrain(node, t, v)
	return v
}

// concreteLeaf resolves the concrete type a leaf binds at. A leaf with its own type
// annotation adopts that annotation rather than the scrutinee's projected type, so the
// scrutinee-derived concrete hint does not apply and is dropped. Otherwise the
// scrutinee-derived concrete type is used, which is non-nil only when the scrutinee's
// shape is statically known. A concrete type that is still an inference variable is
// treated as unknown, since wrapping a variable defeats the clean-rendering the hint
// exists to provide. A rigid type parameter is returned, since applyBindMode reads it.
func (c *checker) concreteLeaf(concrete soltype.Type, typeAnn ast.TypeAnn) soltype.Type {
	if typeAnn != nil {
		return nil
	}
	if v, isVar := concrete.(*soltype.TypeVarType); isVar && v.Rigid == nil {
		return nil
	}
	return concrete
}

// fieldConcrete returns field `name`'s type from a concrete object type, or nil when
// t is not a concrete object or lacks the field. It reads the threaded concrete type,
// so it resolves a field even at a nested level where the scrutinee is a projection
// variable. It is the object-pattern analogue of indexing a concrete tuple's elements.
func fieldConcrete(t soltype.Type, name string) soltype.Type {
	switch t := t.(type) {
	case *soltype.ObjectType:
		if prop, found := t.Prop(name); found {
			return prop.Type
		}
	case *soltype.UnionType:
		// A union of objects knows the field's shape as the union of what each member holds
		// there. Reading it is what lets a leaf still decide whether to borrow when narrowing
		// left the scrutinee as several members.
		fields := make([]soltype.Type, len(t.Types))
		for i, member := range t.Types {
			field := fieldConcrete(member, name)
			if field == nil {
				return nil
			}
			fields[i] = field
		}
		if len(fields) == 0 {
			return nil
		}
		// No Context, so subsumption does not run. See peelBorrowUnion.
		return newUnion(nil, fields)
	}
	return nil
}

// patternDefaultsField reports whether a destructured field's value sub-pattern
// carries a default (`{x: a = 0}`), which makes the field optional.
func patternDefaultsField(p ast.Pat) bool {
	ip, ok := p.(*ast.IdentPat)
	return ok && ip.Default != nil
}

// bindLeaf places one identifier leaf bound to t via emit and records its type. When
// leafTypes is non-nil it also reports the leaf's type by name for the liveness
// pre-pass. The default emit, defineLeafMono, defines a monomorphic projection of the
// scrutinee in scope. The top-level driver's emit constrains t into a pre-bound
// binding var instead.
func (c *checker) bindLeaf(scope *Scope, name string, t soltype.Type, node ast.Node, leafTypes map[string]soltype.Type, emit leafEmit, purpose bindPurpose) {
	emit(scope, name, t, node)
	c.recordPatType(purpose, node, t)
	if leafTypes != nil {
		leafTypes[name] = t
	}
}

// reportPat reports a fault found while walking a pattern, unless the walk is a projection.
// A projection walks a pattern the binding walk already walked, so every fault it finds is
// one the binding walk already reported. See bindPurpose.
func (c *checker) reportPat(purpose bindPurpose, e SolverError) {
	if purpose == forBinding {
		c.report(e)
	}
}

// reportPatUnsupported is reportPat for a pattern form the walk cannot type at all.
// reportUnsupported words that message. It also adds n to c.rejectedPatElems.
func (c *checker) reportPatUnsupported(purpose bindPurpose, n ast.Node) {
	if purpose == forBinding {
		c.reportUnsupported(n)
		if c.rejectedPatElems == nil {
			c.rejectedPatElems = set.NewSet[ast.Node]()
		}
		c.rejectedPatElems.Add(n)
	}
}

// recordPatType records the type a pattern node resolved to, which is what an editor reads
// for that node. A projection records nothing, since the node's type belongs to the binding
// walk rather than to the second value a projection is reading. See bindPurpose.
func (c *checker) recordPatType(purpose bindPurpose, n ast.Node, t soltype.Type) {
	if purpose == forBinding {
		c.recordType(n, t)
	}
}

// readPatternField reads the field name a pattern names off scrutinee into a fresh variable
// at lvl and returns that variable. blame anchors the field requirement. A binding walk also
// records blame as the variable's provenance, and a projection records none. optional marks
// a field the pattern tolerates being absent.
//
// A pattern reads the field the way a member read does, so a getter answers it and what the
// getter can raise reaches the enclosing body. The raise is recorded here, since the field
// requirement constrain checks has no place to record one. A projection records no raise.
// See bindPurpose.
func (c *checker) readPatternField(
	blame ast.Node, lvl int, scrutinee soltype.Type, name string, optional bool, purpose bindPurpose,
) soltype.Type {
	beta := c.freshAt(lvl)
	// A binding walk destructures the declaration's own initializer, whose type is often
	// written far from here. `val {x, y, z} = p` with `p: Point` would otherwise underline
	// Point's declaration, which every destructure of a Point shares. A projection checks
	// a second value such as a val-else fallback against a pattern the binding walk
	// already accepted, so the fallback is the thing to fix and keeps the blame.
	if purpose == forBinding {
		c.recordProv(beta, blame, PatternField)
	}
	if obj, ok := c.ctx.readCarrierObject(soltype.CarrierOf(groundedCarrier(scrutinee))); ok {
		member, _ := obj.ReadMember(name)
		if g, isGetter := member.(*soltype.GetterElem); isGetter && getterBorrowsSelfImmut(g) {
			if purpose == forBinding {
				c.raiseAccessorThrows(lvl, blame, describeRead(blame, name), g.ThrowsOrNever())
			}
			c.constrain(blame, g.Type, beta)
			return beta
		}
	}
	req := propReq(name, beta, optional)
	// A union scrutinee or one joined from branches reaches its getters inside constrain,
	// which has no throws sink, so they are raised here. See bindPurpose for why a
	// projection raises nothing.
	if purpose == forBinding {
		c.raiseUnionAccessorThrows(lvl, blame, name, scrutinee, req)
	}
	c.constrain(blame, scrutinee, req)
	return beta
}

// propReq builds the inexact one-property requirement `{name: t, ...}` — "the
// receiver has at least this field" — the same shape inferMember's valueProp
// mints for a field read. optional marks the property `name?: t` so an absent
// field is tolerated, which a destructuring default relies on.
func propReq(name string, t soltype.Type, optional bool) *soltype.ObjectType {
	return &soltype.ObjectType{
		Elems:   []soltype.ObjTypeElem{&soltype.PropertyElem{Name: name, Type: t, Optional: optional}},
		Inexact: true,
	}
}

// atomLitOf lowers `null` and `undefined` to the soltype type each one names and to the
// pattern that matches it. They are the two literals whose type is not a LitType, since
// soltype.Lit has no member for either. litTypeOf below therefore cannot return them, and
// every site that turns a written literal into a type asks this function first. ok=false
// for every other literal kind, which litTypeOf covers.
//
// The caller must not record provenance against the returned type. soltype.NullType and
// soltype.UndefinedType are empty structs, so Go gives every instance of one the same
// address, and the Prov side table is keyed by pointer identity. Recording against one
// would file every `null` in the module under a single entry, so each would report the
// last one's span, and the debugProv guard would panic on the second. The NeverTypeAnn
// and UnknownTypeAnn arms in resolveTypeAnn skip recording for the same reason.
func atomLitOf(lit ast.Lit) (soltype.Type, soltype.Pat, bool) {
	switch lit.(type) {
	case *ast.NullLit:
		return &soltype.NullType{}, &soltype.NullPat{}, true
	case *ast.UndefinedLit:
		return &soltype.UndefinedType{}, &soltype.UndefinedPat{}, true
	}
	return nil, nil, false
}

// litTypeOf lowers an ast literal to its soltype LitType, mirroring inferLiteral.
// ok=false for a literal kind outside the M-subset (the caller reports it).
// `null` and `undefined` also return ok=false here even though each has a soltype
// form, since neither form is a LitType. A caller that accepts them asks atomLitOf
// above first.
func (c *checker) litTypeOf(lit ast.Lit) (*soltype.LitType, bool) {
	switch l := lit.(type) {
	case *ast.NumLit:
		return &soltype.LitType{Lit: &soltype.NumLit{Value: l.Value}}, true
	case *ast.StrLit:
		return &soltype.LitType{Lit: &soltype.StrLit{Value: l.Value}}, true
	case *ast.BoolLit:
		return &soltype.LitType{Lit: &soltype.BoolLit{Value: l.Value}}, true
	}
	return nil, false
}
