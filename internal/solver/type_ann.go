package solver

import (
	"fmt"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/jsregex"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// resolveTypeAnn converts a supported type annotation into a soltype.Type and
// records it in Info against the annotation node, returning ok=false with a `never`
// placeholder when the annotation is unsupported so a caller can recover by keeping
// the type it already inferred.
//
// The record is what lets a reader of a resolved program ask what an annotation
// means. codegen asks in order to emit `x instanceof C` for a pattern annotated with
// a nominal class, since the class name is in the annotation but whether it is
// nominal is not. An editor asks in order to report the type under the cursor.
//
// Resolution is recursive, so a nested annotation is recorded as it is reached and
// each node carries its own type rather than the outermost one's.
func (c *checker) resolveTypeAnn(scope *Scope, ta ast.TypeAnn, lvl int) (soltype.Type, bool) {
	t, ok := c.resolveTypeAnnType(scope, ta, lvl)
	// An unsupported annotation resolved to a `never` placeholder standing for a type
	// the walk could not read, which is not what the annotation means, so it is not
	// recorded.
	if ok && t != nil {
		c.recordType(ta, t)
	}
	return t, ok
}

// resolveDeclaredTypeAnn resolves the annotation a declaration writes for the value it
// binds, where `name` is that value's dotted path, such as `sym` or `C.key`, and
// `position` is the kind of declaration. A bare `unique symbol` annotation in an allowed
// position mints a symbol carrying `name`, so `declare val sym: unique symbol` renders as
// `typeof sym`. In any other position it reports UniqueSymbolPositionError and resolves
// to `symbol`. An empty `name` mints an unnamed symbol.
//
// An object type annotation in an allowed position names the symbols its `readonly`
// properties mint after `name` and the property, so `declare val o: {readonly key: unique
// symbol}` renders `o.key` as `typeof o.key`. Every other annotation resolves as
// resolveTypeAnn resolves it.
func (c *checker) resolveDeclaredTypeAnn(scope *Scope, ta ast.TypeAnn, lvl int, name string, position uniqueSymbolPosition) (soltype.Type, bool) {
	if usa, ok := ta.(*ast.UniqueSymbolTypeAnn); ok {
		if position != uniqueSymbolAllowed {
			return c.rejectUniqueSymbol(usa, position), true
		}
		t := c.mintSymbol(usa, name)
		// declaredSymbols collects the module's symbols from this record, so it has to stay.
		c.recordType(usa, t)
		return t, true
	}
	if position == uniqueSymbolAllowed {
		return c.resolveOwnedTypeAnn(scope, ta, lvl, name)
	}
	return c.resolveTypeAnn(scope, ta, lvl)
}

// resolveOwnedTypeAnn resolves the annotation of one value, where `owner` is that value's
// dotted path. An object type annotation resolves through resolveOwnedObjectTypeAnn, so
// the symbols its `readonly` properties mint are named after `owner`. Every other
// annotation, and any annotation under an empty `owner`, resolves as resolveTypeAnn
// resolves it.
func (c *checker) resolveOwnedTypeAnn(scope *Scope, ta ast.TypeAnn, lvl int, owner string) (soltype.Type, bool) {
	obj, isObj := ta.(*ast.ObjectTypeAnn)
	if !isObj || owner == "" {
		return c.resolveTypeAnn(scope, ta, lvl)
	}
	t, ok := c.resolveOwnedObjectTypeAnn(scope, obj, lvl, owner)
	c.recordType(obj, t)
	return t, ok
}

// rejectUniqueSymbol reports a `unique symbol` annotation written in `position` and
// returns `symbol`, the type the value still has, so readers of the binding see a symbol
// rather than a cascade of errors.
func (c *checker) rejectUniqueSymbol(ta *ast.UniqueSymbolTypeAnn, position uniqueSymbolPosition) soltype.Type {
	c.report(&UniqueSymbolPositionError{Ann: ta, Position: position})
	return c.annPrim(ta, soltype.SymPrim)
}

// mintSymbol mints the symbol a `unique symbol` annotation names, carrying `name` for
// display, and records the annotation as its provenance.
func (c *checker) mintSymbol(ta *ast.UniqueSymbolTypeAnn, name string) *soltype.UniqueSymbolType {
	t := c.ctx.freshSymbol(name)
	c.recordProv(t, ta, AnnotationType)
	return t
}

// resolveTypeAnnType is resolveTypeAnn's case analysis, split out so one place
// records every arm's result. The level `lvl` lets a supported wrapper with an
// unsupported inner recover that inner to a fresh var at the right level.
func (c *checker) resolveTypeAnnType(scope *Scope, ta ast.TypeAnn, lvl int) (soltype.Type, bool) {
	switch ta := ta.(type) {
	case *ast.NumberTypeAnn:
		return c.annPrim(ta, soltype.NumPrim), true
	case *ast.StringTypeAnn:
		return c.annPrim(ta, soltype.StrPrim), true
	case *ast.BooleanTypeAnn:
		return c.annPrim(ta, soltype.BoolPrim), true
	case *ast.SymbolTypeAnn:
		return c.annPrim(ta, soltype.SymPrim), true
	case *ast.BigintTypeAnn:
		return c.annPrim(ta, soltype.BigIntPrim), true
	case *ast.UniqueSymbolTypeAnn:
		// A `val` declaration, a `static readonly` field, or a `readonly` property that types
		// its own value with `unique symbol` resolves it through resolveDeclaredTypeAnn. Any
		// `unique symbol` reached here sits in a position that more than one value can
		// reach, such as a parameter or a type alias, so it cannot name one symbol.
		return c.rejectUniqueSymbol(ta, uniqueSymbolElsewhere), true
	case *ast.NeverTypeAnn:
		// `never` is the bottom of the lattice, the empty type. A mapped type's key-remapping
		// expression names it to drop a field, `{[if K : "id" { never } else { K }]: … }`, which is
		// how a mapped type filters its key set.
		//
		// recordProvForResult records nothing here: NeverType is a shared zero-size singleton, so
		// a caller that needs a span for a rejected `never` falls back to the constraint site.
		t := &soltype.NeverType{}
		c.recordProvForResult(t, ta, AnnotationType)
		return t, true
	case *ast.UnknownTypeAnn:
		// `unknown` is the top of the lattice. Every type is a subtype of it through
		// constrain's `_ <: unknown` rule, so it is the bound that admits any type at a
		// position whose value is never read, as `fn () -> unknown` does in a type
		// parameter's constraint.
		//
		// recordProvForResult records nothing here, for the reason the NeverTypeAnn arm gives:
		// UnknownType is a shared zero-size singleton.
		t := &soltype.UnknownType{}
		c.recordProvForResult(t, ta, AnnotationType)
		return t, true
	case *ast.FunctionTopTypeAnn:
		// recordProvForResult records nothing here, for the reason the NeverTypeAnn arm gives:
		// FunctionTopType is a shared zero-size singleton.
		t := &soltype.FunctionTopType{}
		c.recordProvForResult(t, ta, AnnotationType)
		return t, true
	case *ast.AnyTypeAnn:
		// `any` resolves to `unknown`, the top of the lattice. A declaration writes `any`
		// where it places no constraint on a type, most often a type parameter's default such
		// as the `TReturn = any` of `interface Iterable<T, TReturn = any, TNext = any>`.
		// `unknown` carries that meaning and stays sound. TypeScript's `any` also assigns in
		// the unsound direction, from `any` down to any other type, and nothing here relies on
		// that.
		//
		// recordProvForResult records nothing here, for the reason the NeverTypeAnn arm gives:
		// UnknownType is a shared zero-size singleton.
		t := &soltype.UnknownType{}
		c.recordProvForResult(t, ta, AnnotationType)
		return t, true
	case *ast.LitTypeAnn:
		return c.resolveLitTypeAnn(scope, ta)
	case *ast.TypeRefTypeAnn:
		// Resolve through the type scope first, which covers a user-defined alias, class,
		// or type parameter, and the classes the prelude package declares. A written
		// `Promise<T, E>` resolves there, so the built-in forms below are the ones the
		// prelude carries as opaque placeholders rather than as classes.
		if t, ok := c.resolveScopedTypeRef(scope, ta, lvl); ok {
			return t, true
		}
		// The built-in Generator and AsyncGenerator, the external face of a `gen fn` /
		// `async gen fn`. The prelude carries each as an opaque placeholder rather than a
		// class, so a reference reaches here once no user binding shadows it, and a
		// lifetime annotation is rejected rather than silently dropped. Y is what the body
		// yields, R what it returns, and N what a `yield` evaluates to. The optional fourth
		// argument names what advancing the generator may raise, `Generator<Y, R, N, E>`.
		// An unwritten one leaves Throws nil, the shorthand for a generator that cannot
		// raise. An unwritten Y, R or N is `unknown`, the default the standard library's
		// `interface Generator<T = unknown, TReturn = any, TNext = any>` declares, since
		// `any` resolves to `unknown`.
		if name := ast.QualIdentToString(ta.Name); (name == "Generator" || name == "AsyncGenerator") &&
			len(ta.TypeArgs) <= 4 {
			if len(ta.LifetimeArgs) > 0 || ta.Lifetime != nil {
				return c.reportUnsupportedFeature(ta, "lifetime annotation on "+name), false
			}
			slots := make([]soltype.Type, max(len(ta.TypeArgs), 3))
			for i := range slots {
				slots[i] = &soltype.UnknownType{}
			}
			for i, arg := range ta.TypeArgs {
				slot, ok := c.resolveTypeAnn(scope, arg, lvl)
				if !ok {
					// Recover the slot to a fresh var and keep the Generator wrapper. The
					// wrapper itself is supported, and a fresh var is cascade-safe where
					// `never` or `unknown` would provoke a second failure.
					slot = c.freshAt(lvl)
				}
				slots[i] = slot
			}
			var throws soltype.Type
			if len(slots) == 4 {
				throws = slots[3]
			}
			t := &soltype.GeneratorType{
				Yield: slots[0], Ret: slots[1], Next: slots[2], Throws: throws,
				Async: name == "AsyncGenerator",
			}
			c.recordProv(t, ta, AnnotationType)
			return t, true
		}
		// `Array` and `Promise` need no arm of their own. The prelude package declares
		// each and preludeScope binds it into an ancestor of every scope a walk runs in,
		// so resolveScopedTypeRef above answers a written `Array<T>` or `Promise<T, E>`
		// whether or not the file imported one. A bad argument count on either is the
		// class's own arity report.

		if t, ok := c.resolveStringIntrinsic(scope, ta, lvl); ok {
			return t, true
		}
		if t, ok := c.resolveExactnessIntrinsic(scope, ta, lvl); ok {
			return t, true
		}
		// Nothing claimed the name, so it names no declaration the run can reach.
		return c.report(&UnknownTypeError{Ref: ta, Name: ast.QualIdentToString(ta.Name)}), false
	case *ast.ObjectTypeAnn:
		return c.resolveObjectTypeAnn(scope, ta, lvl)
	case *ast.TupleTypeAnn:
		return c.resolveTupleTypeAnn(scope, ta, lvl)
	case *ast.MutableTypeAnn:
		return c.resolveMutableTypeAnn(scope, ta, lvl)
	case *ast.RefTypeAnn:
		return c.resolveRefTypeAnn(scope, ta, lvl)
	case *ast.UnionTypeAnn:
		return c.resolveUnionTypeAnn(scope, ta, lvl)
	case *ast.IntersectionTypeAnn:
		return c.resolveIntersectionTypeAnn(scope, ta, lvl)
	case *ast.FuncTypeAnn:
		return c.resolveFuncValueTypeAnn(scope, ta, lvl)
	case *ast.KeyOfTypeAnn:
		return c.resolveKeyOfTypeAnn(scope, ta, lvl)
	case *ast.NegationTypeAnn:
		return c.resolveNegationTypeAnn(scope, ta, lvl)
	case *ast.IndexTypeAnn:
		return c.resolveIndexTypeAnn(scope, ta, lvl)
	case *ast.TypeOfTypeAnn:
		return c.resolveTypeOfTypeAnn(scope, ta)
	case *ast.CondTypeAnn:
		return c.resolveCondTypeAnn(scope, ta, lvl)
	case *ast.InferTypeAnn:
		return c.resolveInferTypeAnn(scope, ta)
	case *ast.TemplateLitTypeAnn:
		return c.resolveTemplateLitTypeAnn(scope, ta, lvl)
	case *ast.WildcardTypeAnn:
		// `_` asks for a hole someone else fills. Which position it sits in decides who fills it,
		// and that is the only difference between the two forms below. Unlike the other arms it
		// reports NO error either way — `_` is a supported, user-authored marker.
		if c.inCondExtends {
			// In a conditional's pattern the match fills it, which makes `_` an `infer` clause with
			// no name: reduceCondInfer solves it from the check that decides the branch and drops
			// the capture, since no branch can reference a name the source never wrote. A plain
			// variable could not do this, because condOperandGround refuses to decide over one.
			// Each occurrence mints its own declaration, so two `_` are independent holes.
			decl := c.ctx.freshInferDecl(soltype.WildcardInferName)
			return &soltype.InferType{ID: decl.ID, Name: decl.Name, Binder: true}, true
		}
		// Everywhere else the value flowing in fills it, so `_` is an inference variable at the
		// current level. `Promise<_>` on an async fn's return relies on this: the body's return
		// flows into the variable, inferring the inner.
		t := c.freshAt(lvl)
		if c.placeholderTypes == nil {
			c.placeholderTypes = map[*ast.WildcardTypeAnn]soltype.Type{}
		}
		c.placeholderTypes[ta] = t
		c.ctx.markHole(t)
		c.recordProv(t, ta, WildcardAnnotation)
		return t, true
	default:
		return c.reportUnsupported(ta), false
	}
}

// resolveObjectTypeAnn lowers an object type annotation to a soltype.ObjectType,
// honoring the trailing `...` inexact marker. A `name: T` / `name?: T` property resolves
// to a PropertyElem; a `...A` spread resolves to a SpreadElem, so `{...A, x: T}` is an
// ObjectType carrying a spread element — the object twin of a spread-carrying tuple. The
// evaluator merges the spread once its operand grounds; until then the object stays a
// residual that prints the way the source wrote it. A `new (…) -> T` member resolves to a
// ConstructorElem, the same construct signature a class value carries, which is what lets
// `InstanceType<C>` and `ConstructorParameters<C>` match a written object type. Method,
// getter, and setter members are not yet part of an object annotation and report an
// unsupported feature, with the object still built from the members that do resolve.
//
// A spread-free object dedups duplicate keys last-wins-first-position, keeping property
// names unique for Prop/equalType. A spread-carrying object keeps its elements in source
// order without deduping, since order is significant to the merge and reduceObject dedups
// when it grounds. A property whose value annotation is itself unsupported recovers that
// value to a fresh var and keeps the object shape — cascade-safe, mirroring the
// Promise<bad> recovery. The arm therefore always returns ok=true.
func (c *checker) resolveObjectTypeAnn(scope *Scope, ta *ast.ObjectTypeAnn, lvl int) (soltype.Type, bool) {
	return c.resolveOwnedObjectTypeAnn(scope, ta, lvl, "")
}

// resolveOwnedObjectTypeAnn resolves an object type annotation the way resolveObjectTypeAnn
// does, where `owner` is the dotted path of the value the object describes. A `unique
// symbol` on a required `readonly` property `key` written under an identifier mints a
// symbol named `<owner>.key`. An empty `owner` mints every such symbol unnamed.
func (c *checker) resolveOwnedObjectTypeAnn(scope *Scope, ta *ast.ObjectTypeAnn, lvl int, owner string) (soltype.Type, bool) {
	// A `...A` spread and a `[K]: V for K in Keys` mapped member each make the object an unreduced
	// residual whose final member list the evaluator computes. Either one puts the whole object on
	// the ordered path below, which keeps source order for the override merge.
	//
	// The two mix freely with ordinary members, so `{a: number, [K]: V for K in Keys}` is one object
	// annotation. TypeScript has no such form and writes the intersection
	// `{a: number} & {[K in Keys]: V}` instead.
	hasResidual := false
	for _, elem := range ta.Elems {
		switch elem.(type) {
		case *ast.RestSpreadTypeAnn, *ast.MappedTypeAnn:
			hasResidual = true
		}
	}
	// Lowering is uniform across every member kind, so the two paths below differ only in how
	// they collect what it produces. A residual-free object is never reduced later, so its
	// members collapse here to the unique-key shape Prop and equalType assume. A residual object
	// keeps source order for the override merge and collapses in reduceObject once its spreads
	// and mapped members ground.
	lowering := &objAnnLowering{c: c, scope: scope, lvl: lvl, owner: owner}
	unsupported := false
	var elems []soltype.ObjTypeElem
	if !hasResidual {
		// The builder keeps source order and collapses members that answer the same access
		// under one name. A collapse is a redeclaration the source wrote twice, so it is
		// reported, with the collapsed list as the recovery.
		b := newObjElemBuilder(len(ta.Elems))
		for _, elem := range ta.Elems {
			resolved, ok := lowering.lower(elem)
			if !ok {
				unsupported = true
				continue
			}
			if resolved == nil || !b.addElem(resolved) {
				continue
			}
			// The key is what the diagnostic underlines, since a redeclaration is
			// about the name rather than the type written after it. Every member
			// that can displace another declares one.
			if blame := elem.Key(); blame != nil {
				c.report(&DuplicateObjectMemberError{Name: soltype.ObjElemName(resolved), Elem: blame})
			}
		}
		elems = b.result()
	} else {
		// Source order is the merge order, so members are appended as written and nothing
		// collapses here. A spread superseding an earlier member is an override rather than a
		// redeclaration, which is why this path reports no duplicate.
		for _, elem := range ta.Elems {
			resolved, ok := lowering.lower(elem)
			if !ok {
				unsupported = true
				continue
			}
			if resolved != nil {
				elems = append(elems, resolved)
			}
		}
	}
	if unsupported {
		c.reportUnsupportedFeature(ta, "object type member other than a property, spread, mapped member, call or `new` signature, method, or accessor")
	}
	t := &soltype.ObjectType{Elems: elems, Inexact: ta.Inexact}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// objAnnLowering lowers the members of one object type annotation. It carries the state a
// member needs from its siblings, which is what has already been seen of the two unnamed
// callable members. An object type holds at most one construct signature, so a second is
// reported rather than emitted. It holds at most one call signature element, so a second call
// signature becomes a further arm of the first rather than a second element.
type objAnnLowering struct {
	c     *checker
	scope *Scope
	lvl   int
	// owner is the dotted path of the value the object describes, and empty when no one
	// value has the object type. resolveOwnedObjectTypeAnn describes what it names.
	owner string
	// sawCtor records that a `new (…) -> T` member was already lowered.
	sawCtor bool
	// callable is the element the first `fn (…) -> T` member produced, nil until one is
	// lowered. A later one appends its arm here.
	callable *soltype.CallableElem
	// methodLts maps the name of each method already lowered to its first arm's lifetime.
	methodLts map[string]soltype.Lifetime
}

// methodLifetime returns the lifetime of the method arm fn declares under name. The arms of an
// overloaded method describe one function, so an arm written with no lifetime takes the first
// arm's.
func (l *objAnnLowering) methodLifetime(name string, fn *ast.FuncTypeAnn) soltype.Lifetime {
	first, overload := l.methodLts[name]
	if overload && fn.Lifetime == nil {
		return first
	}
	lt := l.c.funcAnnLifetime(fn, l.lvl)
	if !overload {
		if l.methodLts == nil {
			l.methodLts = map[string]soltype.Lifetime{}
		}
		l.methodLts[name] = lt
	}
	return lt
}

// lower turns one written member into the element it contributes to the object.
//
// It returns ok=false for a member kind object type annotations do not support, which the caller
// reports once for the whole annotation rather than once per member. A nil element with ok=true
// is a supported member contributing nothing, because it already reported an error of its own —
// a second `new` signature, a key that is not a name, a property whose value did not resolve.
//
// Every kind lowers here, including the spread and mapped members that only ever appear on the
// ordered path. Which path an annotation takes decides how the elements are collected, not how
// they are built.
//
// A written receiver does not reach the lowered element. The parser peels `&self` / `&mut self`
// off into the member's Receiver so it never lands in Fn.Params, and subtyping compares a method
// through callableView, which drops SelfParam. A receiver written here therefore describes the
// shape without narrowing it, matching how it reads for a class method the annotation is checked
// against.
func (l *objAnnLowering) lower(elem ast.ObjTypeAnnElem) (soltype.ObjTypeElem, bool) {
	switch elem := elem.(type) {
	case *ast.PropertyTypeAnn:
		name, ft, ok := l.c.resolveObjectProperty(l.scope, elem, l.lvl, l.owner)
		if !ok {
			return nil, true
		}
		return &soltype.PropertyElem{Name: name, Type: ft, Optional: elem.Optional, Readonly: elem.Readonly}, true
	case *ast.MethodTypeAnn:
		name, ok := l.c.annKeyName(l.scope, elem.Name)
		if !ok {
			return nil, true
		}
		lt := l.methodLifetime(name, elem.Fn)
		sig := l.c.mustResolveFuncTypeAnn(l.scope, elem.Fn, elem.Receiver, l.lvl)
		sig.Lt = lt
		sig.ElidedIn = l.c.elidedIn(lt, name)
		return &soltype.MethodElem{
			Name:       name,
			Signatures: []*soltype.FuncType{sig},
			Optional:   elem.Optional,
		}, true
	case *ast.GetterTypeAnn:
		name, ok := l.c.annKeyName(l.scope, elem.Name)
		if !ok {
			return nil, true
		}
		// The value read and what reading it raises both come from the one resolved
		// signature. An absent `throws` clause leaves the signature's Throws nil, and nil is
		// the `never` shorthand GetterElem uses too, so it carries over with no special case.
		lt := l.c.funcAnnLifetime(elem.Fn, l.lvl)
		sig := l.c.mustResolveFuncTypeAnn(l.scope, elem.Fn, elem.Receiver, l.lvl)
		return &soltype.GetterElem{Name: name, Type: sig.Ret, Throws: sig.Throws, Lt: lt}, true
	case *ast.SetterTypeAnn:
		name, ok := l.c.annKeyName(l.scope, elem.Name)
		if !ok {
			return nil, true
		}
		// A setter writes through its receiver, so one written here has to be `&mut self`,
		// the rule a class setter follows.
		if invalidSetterReceiver(elem.Receiver) {
			l.c.report(&SetterReceiverError{Name: name, Member: elem})
		}
		lt := l.c.funcAnnLifetime(elem.Fn, l.lvl)
		sig := l.c.mustResolveFuncTypeAnn(l.scope, elem.Fn, elem.Receiver, l.lvl)
		// A well-formed setter declares exactly one value parameter beyond the receiver, the
		// value being assigned. Report any other count and then build the element from the
		// first parameter, or from `unknown` when there is none, so the object still carries a
		// member under the name the source wrote. This mirrors the class-member recovery.
		if len(sig.Params) != 1 {
			l.c.report(&SetterArityError{Name: name, Elem: elem.Name, Count: len(sig.Params)})
		}
		param := &soltype.FuncParam{Type: &soltype.UnknownType{}}
		if len(sig.Params) > 0 {
			param = sig.Params[0]
		}
		return &soltype.SetterElem{Name: name, Param: param, Throws: sig.Throws, Lt: lt}, true
	case *ast.ConstructorTypeAnn:
		if l.sawCtor {
			l.c.report(&DuplicateConstructorSignatureError{Ctor: elem})
			return nil, true
		}
		l.sawCtor = true
		return &soltype.ConstructorElem{
			Signatures: []*soltype.FuncType{l.c.mustResolveFuncTypeAnn(l.scope, elem.Fn, nil, l.lvl)},
		}, true
	case *ast.CallableTypeAnn:
		// An overloaded call signature is written as several `fn (…) -> T` members, the way
		// TypeScript writes one. They are arms of one element, so the second and later ones
		// extend the first rather than adding an element the object could not hold.
		sig := l.c.mustResolveFuncTypeAnn(l.scope, elem.Fn, nil, l.lvl)
		if l.callable != nil {
			l.callable.Signatures = append(l.callable.Signatures, sig)
			return nil, true
		}
		l.callable = &soltype.CallableElem{Signatures: []*soltype.FuncType{sig}}
		return l.callable, true
	case *ast.RestSpreadTypeAnn:
		src, ok := l.c.resolveTypeAnn(l.scope, elem.Value, l.lvl)
		if !ok {
			src = l.c.freshAt(l.lvl)
		}
		return &soltype.SpreadElem{Type: src}, true
	case *ast.MappedTypeAnn:
		return l.c.resolveMappedElem(l.scope, elem, l.lvl), true
	}
	return nil, false
}

// mustResolveFuncTypeAnn is resolveFuncTypeAnn narrowed to the concrete type it always yields.
// It lowers the `(…) -> R throws E` tail that a method, getter, setter, and the two unnamed
// callable members share with a `fn` annotation.
//
// resolveFuncTypeAnn recovers every unsupported part of a signature to a fresh var, so it always
// yields a FuncType and its ok result is always true. Anything else is a wiring bug rather than
// a source error, so fail loudly instead of dropping the member.
func (c *checker) mustResolveFuncTypeAnn(scope *Scope, ta *ast.FuncTypeAnn, recv *ast.MethodReceiver, lvl int) *soltype.FuncType {
	fn, _ := c.resolveFuncTypeAnn(scope, ta, recv, lvl)
	sig, isFunc := fn.(*soltype.FuncType)
	if !isFunc {
		panic(fmt.Sprintf("mustResolveFuncTypeAnn: signature resolved to %T, not *soltype.FuncType", fn))
	}
	return sig
}

// resolveMappedElem lowers a `[K]: V for K in Keys` member to a MappedElem, stored unreduced so the
// annotation prints the way the source wrote it rather than as the members it computes. constrain
// reduces the enclosing object when it checks a constraint against it, mirroring resolveKeyOfTypeAnn.
//
// The member sits in its object's element list alongside whatever else the source wrote, so
// `{a: number, [K]: V for K in Keys}` is one object rather than an intersection. reduceObject merges
// the computed fields with the sibling members in source order, the same merge a `...A` spread feeds.
//
// The `for K in Keys` clause binds K. The constraint itself resolves in the enclosing scope, since
// K is not in scope for the key set that binds it. The value, the bracketed key-remapping
// expression, and the `if C : E` filter each resolve in a child scope where K names the binding the
// evaluator substitutes a key for. That is the scope TypeScript gives a mapped type's key parameter,
// so `{[K]: T[K] for K in keyof T}` reads the same K in its value position that its clause
// introduced.
//
// An unsupported operand recovers to a fresh var, cascade-safe like the Promise<bad> recovery. A
// recovered operand leaves the mapped type unable to ground, so it stays symbolic rather than
// reducing to a wrong object.
func (c *checker) resolveMappedElem(scope *Scope, mapped *ast.MappedTypeAnn, lvl int) *soltype.MappedElem {
	keys, ok := c.resolveTypeAnn(scope, mapped.TypeParam.Constraint, lvl)
	if !ok {
		keys = c.freshAt(lvl)
	}

	key := c.ctx.freshMappedKey(mapped.TypeParam.Name)
	mappedScope := scope.Child()
	mappedScope.defineType(mapped.TypeParam.Name, TypeBinding{Type: key})

	value, ok := c.resolveTypeAnn(mappedScope, mapped.Value, lvl)
	if !ok {
		value = c.freshAt(lvl)
	}
	name := c.resolveMappedOperand(mappedScope, mapped.Name, lvl)
	// The parser fills Check and Extends together or leaves both nil, so one present without the
	// other is a malformed filter the reduction would have to guess at. Resolve the pair only when
	// both are written, which drops such a filter rather than applying half of it.
	var check, extends soltype.Type
	if mapped.Check != nil && mapped.Extends != nil {
		check = c.resolveMappedOperand(mappedScope, mapped.Check, lvl)
		extends = c.resolveMappedOperand(mappedScope, mapped.Extends, lvl)
	}

	return &soltype.MappedElem{
		Key:      key,
		Keys:     keys,
		Value:    value,
		Name:     name,
		Check:    check,
		Extends:  extends,
		Optional: mappedModifier(mapped.Optional),
		Readonly: mappedModifier(mapped.ReadOnly),
	}
}

// resolveMappedOperand lowers one of a mapped type's optional operands — the bracketed key-remapping
// expression, or either half of the `if C : E` filter. An absent annotation stays absent, and an
// unsupported one recovers to a fresh var so the mapped type keeps its shape.
func (c *checker) resolveMappedOperand(scope *Scope, ta ast.TypeAnn, lvl int) soltype.Type {
	if ta == nil {
		return nil
	}
	if t, ok := c.resolveTypeAnn(scope, ta, lvl); ok {
		return t
	}
	return c.freshAt(lvl)
}

// mappedModifier converts one written `readonly` or `?` marker to the modifier the reduction
// applies. An absent marker leaves the emitted field unmarked; `+` and the bare form add the marker
// and `-` removes it.
func mappedModifier(m *ast.MappedModifier) soltype.MappedModifier {
	switch {
	case m == nil:
		return soltype.ModNone
	case *m == ast.MMRemove:
		return soltype.ModRemove
	default:
		return soltype.ModAdd
	}
}

// resolveObjectProperty lowers one `name: T` / `name?: T` property annotation to its name and
// resolved field type. It reports false only when the property key names no single member, which
// annKeyName has reported. A missing or unsupported value annotation recovers to a fresh var,
// keeping the object shape cascade-safe, mirroring the Promise<bad> recovery. Shared by the
// spread-free and spread-carrying paths.
//
// `owner` is the dotted path of the value the enclosing object describes, as
// resolveOwnedObjectTypeAnn describes it.
func (c *checker) resolveObjectProperty(scope *Scope, prop *ast.PropertyTypeAnn, lvl int, owner string) (string, soltype.Type, bool) {
	name, ok := c.annKeyName(scope, prop.Name)
	if !ok {
		return "", nil, false
	}
	var ft soltype.Type = c.freshAt(lvl)
	if prop.Value != nil {
		value := prop.Value
		// A `readonly` property cannot be reassigned, so it may carry a `unique symbol`, as
		// `SymbolConstructor`'s `readonly iterator: unique symbol` does in TypeScript.
		position := uniqueSymbolAllowed
		if !prop.Readonly {
			position = uniqueSymbolOnProperty
		}
		// The property is reached as `<owner>.key` when the object describes one value and
		// the key is an identifier. A quoted or computed key has no such path. Reading an
		// optional property can produce `undefined`, so `typeof i.key` would not name the
		// symbol alone and a key cannot be written through it.
		symName := ""
		if ident, isIdent := prop.Name.(*ast.IdentExpr); isIdent && owner != "" && !prop.Optional {
			symName = owner + "." + ident.Name
		}
		if t, ok := c.resolveDeclaredTypeAnn(scope, value, lvl, symName, position); ok {
			ft = t
		}
	}
	return name, ft, true
}

// annKeyName returns the name of the member a key in an object type annotation declares. A
// written name, a string or number literal, and a well-known symbol written `Symbol.<name>`
// name the member directly. Any other computed key `[k]` names the member its type selects,
// and that type must be one string literal, one number literal, or one unique symbol. So
// `val k = "a"` makes `{[k]: number}` the object `{a: number}`, and
// `declare val sym: unique symbol` makes `{[sym]: number}` an object whose one member is
// keyed off `sym`.
//
// `ok` is false for a key naming no single member, and the key has been reported. A key of
// any other type reports InvalidTypeKeyError rather than becoming an index signature, the
// rule TypeScript applies to a type literal.
func (c *checker) annKeyName(scope *Scope, key ast.ObjKey) (string, bool) {
	if name, ok := objKeyName(key); ok {
		return name, true
	}
	computed, ok := key.(*ast.ComputedKey)
	if !ok || isSymbolMemberKey(computed.Expr) {
		// A string key spelling a reserved symbol member name, or a `Symbol.<name>` key
		// naming no well-known symbol. The object-literal walk reports both the same way.
		c.reportUnsupported(key)
		return "", false
	}
	path := c.resolveAnnKeyPath(scope, computed.Expr)
	switch {
	case path.err:
		return "", false
	case path.ns != nil:
		c.report(&NamespaceUsedAsValueError{Node: computed.Expr, NS: path.ns})
		return "", false
	}
	bound, known := c.boundValueType(path.value)
	if !known {
		c.report(&InvalidTypeKeyError{Key: computed.Expr})
		return "", false
	}
	// A key's type may be written through an alias or a `typeof` query, as with
	// `fn f(s: typeof sym)`, so it is expanded to the type it stands for before it is read.
	ground := newTypeEvaluator(c.ctx, newSeenPairs()).groundOperand(bound)
	if lit, isLit := ground.(*soltype.LitType); isLit {
		if s, isStr := lit.Lit.(*soltype.StrLit); isStr && soltype.IsSymbolMemberName(s.Value) {
			// A string spelling a reserved symbol member name is declined, the rule
			// objKeyName applies to a written string key.
			c.reportUnsupported(key)
			return "", false
		}
	}
	if name, ok := c.ctx.mappedKeyName(ground); ok {
		return name, true
	}
	c.report(&InvalidTypeKeyError{Key: computed.Expr, KeyType: ground})
	return "", false
}

// resolveAnnKeyPath resolves the expression of a computed key in an object type annotation to
// the value or namespace it names. A string, number, or boolean literal resolves to its literal
// type. A name resolves to its binding's type. A member `a.b` reads `b` off what `a` resolves
// to, which is either a value or a namespace. Any other expression reports InvalidTypeKeyError,
// as does a member a value does not have. Every failure is reported, and the result's `err` is
// set.
//
// A name is read from its binding rather than inferred, so resolving a key records no use of the
// binding and instantiates no fresh variables. The dep graph orders a binding a key names before
// the annotation that names it. The binding's type is therefore final here, unless the binding
// and the annotation belong to one declaration group.
func (c *checker) resolveAnnKeyPath(scope *Scope, e ast.Expr) pathResult {
	switch e := e.(type) {
	case *ast.LiteralExpr:
		if t, ok := c.litTypeOf(e.Lit); ok {
			return pathResult{value: t}
		}
	case *ast.IdentExpr:
		if b, ok := c.lookupValueBinding(scope, e.Name); ok {
			if t := annKeyBindingType(b); t != nil {
				return pathResult{value: t}
			}
		}
		if ns, ok := scope.GetNamespace(e.Name); ok {
			return pathResult{ns: ns}
		}
		c.report(&UnknownIdentifierError{Ident: e})
		return pathResult{err: true}
	case *ast.MemberExpr:
		if e.OptChain || e.Prop == nil {
			break
		}
		obj := c.resolveAnnKeyPath(scope, e.Object)
		switch {
		case obj.err:
			return obj
		case obj.ns != nil:
			return c.annKeyNamespaceMember(e, obj.ns)
		}
		if t, ok := c.typeofMember(obj.value, e.Prop.Name); ok {
			return pathResult{value: t}
		}
	}
	c.report(&InvalidTypeKeyError{Key: e})
	return pathResult{err: true}
}

// annKeyNamespaceMember reads the member `e` names off the namespace `ns`, the namespace step of
// resolveAnnKeyPath. A nested namespace resolves to that namespace, and a value resolves to its
// binding's type. An absent member reports UnknownNamespaceMemberError and sets `err`.
func (c *checker) annKeyNamespaceMember(e *ast.MemberExpr, ns *Namespace) pathResult {
	name := e.Prop.Name
	if nested, ok := ns.Nested[name]; ok {
		return pathResult{ns: nested}
	}
	if b, ok := ns.Values[name]; ok {
		if t := annKeyBindingType(b); t != nil {
			return pathResult{value: t}
		}
	}
	c.report(&UnknownNamespaceMemberError{Node: e, NS: ns, Name: name})
	return pathResult{err: true}
}

// annKeyBindingType returns the type of the binding `b`, and nil when `b` has no scheme. A
// monomorphic binding returns its type without coalescing it, so an inference variable comes
// back as itself. annKeyName then reads that variable through boundValueType, which joins only
// the lower bounds the variable has gathered. A variable with none yet counts as unknown rather
// than as the `never` coalescing would give it. The binding of `val k: T["a"] = 1` has none
// while `type T = {[k]: number}` resolves, since the two form one declaration group.
func annKeyBindingType(b ValueBinding) soltype.Type {
	if len(b.Schemes) == 0 {
		return nil
	}
	if mono, ok := b.Schemes[0].(*MonoScheme); ok {
		return mono.Ty
	}
	return schemeType(b.Schemes[0])
}

// resolveTupleTypeAnn lowers a tuple type annotation to a soltype.TupleType, honoring the trailing
// `...` inexact marker. A rest-spread element (`[...P, x]`) becomes a soltype.RestSpreadType
// element; a tuple carrying one is a residual the evaluator reduces once the spread operand grounds
// to a concrete tuple, splicing it in position. Until then a spread over a type parameter stays
// symbolic. The bare trailing `...` inexact marker is carried on ta.Inexact, not as an element. An
// element whose annotation is unsupported recovers to a fresh var so the tuple keeps its arity. A
// spread of an `Array`, as in `[number, ...Array<number>]`, never splices and stays a variadic
// tail, which constrainVariadicTuple checks.
func (c *checker) resolveTupleTypeAnn(scope *Scope, ta *ast.TupleTypeAnn, lvl int) (soltype.Type, bool) {
	elems := make([]soltype.Type, 0, len(ta.Elems))
	for _, el := range ta.Elems {
		var rest *ast.RestSpreadTypeAnn
		operand := el
		if r, isRest := el.(*ast.RestSpreadTypeAnn); isRest {
			rest = r
			operand = r.Value
		}
		t, ok := c.resolveTypeAnn(scope, operand, lvl)
		if !ok {
			t = c.freshAt(lvl)
		}
		if rest != nil {
			// An operand that failed to resolve already reported, so checking the fresh
			// var standing in for it would blame one mistake twice.
			if ok && !c.spreadableOperand(t, newSpreadSeen()) {
				c.report(&SpreadOperandNotListError{Spread: rest, Operand: t})
			}
			t = &soltype.RestSpreadType{Operand: t}
		}
		elems = append(elems, t)
	}
	t := &soltype.TupleType{Elems: elems, Inexact: ta.Inexact}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveUnionTypeAnn lowers `A | B | …` through newUnion. An unsupported
// member recovers to a fresh var so the union shape survives, mirroring the
// Promise<bad> and object/tuple cascade-safe recovery. A union is always closed:
// openness is written as `string`, `number`, or `unknown` in a member, not as a
// trailing `...` on the union.
func (c *checker) resolveUnionTypeAnn(scope *Scope, ta *ast.UnionTypeAnn, lvl int) (soltype.Type, bool) {
	members := make([]soltype.Type, len(ta.Types))
	for i, m := range ta.Types {
		if t, ok := c.resolveTypeAnn(scope, m, lvl); ok {
			members[i] = t
		} else {
			// freshAt over ErrorType: preserves the source's union shape
			// in the rendered type. pruneUnion would drop an ErrorType
			// member and collapse the union.
			members[i] = c.freshAt(lvl)
		}
	}
	t := newUnion(c.ctx, members)
	// newUnion can collapse to an input member's pointer on single-member dedup or
	// subsumption, so the result may already carry that member's blame. recordProvForResult
	// records only a fresh, uniquely-owned result.
	c.recordProvForResult(t, ta, AnnotationType)
	return t, true
}

// resolveIntersectionTypeAnn is the meet twin of resolveUnionTypeAnn.
func (c *checker) resolveIntersectionTypeAnn(scope *Scope, ta *ast.IntersectionTypeAnn, lvl int) (soltype.Type, bool) {
	members := make([]soltype.Type, len(ta.Types))
	for i, m := range ta.Types {
		if t, ok := c.resolveTypeAnn(scope, m, lvl); ok {
			members[i] = t
		} else {
			members[i] = c.freshAt(lvl) // see resolveUnionTypeAnn
		}
	}
	t := newIntersection(c.ctx, members)
	c.recordProvForResult(t, ta, AnnotationType)
	return t, true
}

// resolveKeyOfTypeAnn lowers `keyof T` to a KeyofType residual and stores it unreduced, so the
// annotation prints the way the source wrote it — `keyof {x: number}` renders `keyof {x: number}`,
// not `"x"`. constrain reduces the residual when it checks a constraint against it. An unsupported
// operand recovers to a fresh var, cascade-safe like the Promise<bad> recovery.
//
// `keyof any` lowers eagerly to `string | number | symbol`, the key set TypeScript gives it. An
// `any` operand resolves to `unknown`, whose `keyof` is `never`, so the residual would name no key.
func (c *checker) resolveKeyOfTypeAnn(scope *Scope, ta *ast.KeyOfTypeAnn, lvl int) (soltype.Type, bool) {
	if _, isAny := ta.Type.(*ast.AnyTypeAnn); isAny {
		t := newUnion(c.ctx, []soltype.Type{
			&soltype.PrimType{Prim: soltype.StrPrim},
			&soltype.PrimType{Prim: soltype.NumPrim},
			&soltype.PrimType{Prim: soltype.SymPrim},
		})
		c.recordProvForResult(t, ta, AnnotationType)
		return t, true
	}
	operand, ok := c.resolveTypeAnn(scope, ta.Type, lvl)
	if !ok {
		operand = c.freshAt(lvl)
	}
	t := &soltype.KeyofType{Operand: operand}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveNegationTypeAnn lowers `~T` to the complement of its operand through newNegation, which
// folds `~never` to `unknown`, `~unknown` to `never`, `~~T` to `T`, and `~(open union)` to `never`.
// An unsupported operand recovers to a fresh var, cascade-safe like the Promise<bad> recovery.
//
// A borrow is an ordinary operand. `~(&'a Point)` names every value that is not that borrow.
func (c *checker) resolveNegationTypeAnn(scope *Scope, ta *ast.NegationTypeAnn, lvl int) (soltype.Type, bool) {
	operand, ok := c.resolveTypeAnn(scope, ta.Type, lvl)
	if !ok {
		operand = c.freshAt(lvl)
	}
	t := newNegation(operand)
	// newNegation can return a pointer that is not freshly minted: `~~T` folds to the
	// operand's inner T, and the lattice-bound folds return the shared zero-size
	// NeverType/UnknownType singletons. recordProvForResult skips both the already-blamed
	// inner and the module-shared singleton, mirroring resolveUnionTypeAnn.
	c.recordProvForResult(t, ta, AnnotationType)
	return t, true
}

// resolveLitTypeAnn lowers a literal type annotation to the type it names. A string, number, or
// boolean literal becomes its LitType through litTypeOf. This is the annotation home for a literal
// type, which an indexed access needs for its key, so `Point["x"]` carries `"x"` as a LitTypeAnn
// index.
//
// `null` and `undefined` become the atoms atomLitOf returns. That makes both writable in an
// annotation, so a binding can be declared `val n: null = null` and `NonNullable<T>` can test
// its argument against `null | undefined`. recordProvForResult records nothing for either atom,
// since both are shared zero-size singletons that cannot carry provenance.
//
// A regex lowers to a RegexType through resolveRegexTypeAnn. A literal with no soltype form,
// such as a bigint, reports unsupported and recovers.
func (c *checker) resolveLitTypeAnn(scope *Scope, ta *ast.LitTypeAnn) (soltype.Type, bool) {
	if atom, _, isAtom := atomLitOf(ta.Lit); isAtom {
		c.recordProvForResult(atom, ta, AnnotationType)
		return atom, true
	}
	if rl, isRegex := ta.Lit.(*ast.RegexLit); isRegex {
		return c.resolveRegexTypeAnn(scope, ta, rl)
	}
	lit, ok := c.litTypeOf(ta.Lit)
	if !ok {
		return c.reportUnsupported(ta), false
	}
	c.recordProv(lit, ta, AnnotationType)
	return lit, true
}

// resolveRegexTypeAnn lowers a regex annotation such as `/^\d+$/` to a RegexType. A pattern
// jsregex.Compile rejects reports RegexTypeError and recovers.
//
// Written as a conditional's Extends operand, the type captures each named group through the
// `infer` binder resolveCondTypeAnn declared for its name. Anywhere else a group captures
// nothing, so the type carries no groups.
func (c *checker) resolveRegexTypeAnn(scope *Scope, ta *ast.LitTypeAnn, rl *ast.RegexLit) (soltype.Type, bool) {
	pattern, reason := jsregex.Compile(rl.Value)
	if pattern == nil {
		return c.report(&RegexTypeError{Ann: ta, Source: rl.Value, Reason: reason}), false
	}
	// The annotation's span starts at the literal's opening slash, which is where Shadowed
	// counts its offsets from.
	start := ta.Span().Start.Offset
	for _, s := range pattern.Shadowed() {
		c.report(&ShadowedAlternativeError{
			Alt: s.Text,
			By:  s.By,
			At: ast.Span{
				Start:    ast.Location{Offset: start + s.Start},
				End:      ast.Location{Offset: start + s.End},
				SourceID: ta.Span().SourceID,
			},
		})
	}
	var groups []soltype.RegexGroup
	if c.inCondExtends {
		for _, g := range pattern.Groups {
			b, found := scope.GetType(g.Name)
			decl, isDecl := b.Type.(*soltype.InferType)
			if !found || !isDecl {
				continue
			}
			groups = append(groups, soltype.RegexGroup{
				Name: g.Name,
				Type: &soltype.InferType{ID: decl.ID, Name: decl.Name, Binder: true},
			})
		}
	}
	t := &soltype.RegexType{Source: rl.Value, Pattern: pattern, Groups: groups}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveIndexTypeAnn lowers `T[K]` to an IndexType residual and stores it unreduced, so the
// annotation prints the way the source wrote it — `Point["x"]` renders `Point["x"]`, not
// `number`. constrain reduces the residual when it checks a constraint against it, mirroring
// resolveKeyOfTypeAnn. An unsupported target or index recovers to a fresh var, cascade-safe like
// the Promise<bad> recovery.
func (c *checker) resolveIndexTypeAnn(scope *Scope, ta *ast.IndexTypeAnn, lvl int) (soltype.Type, bool) {
	target, ok := c.resolveTypeAnn(scope, ta.Target, lvl)
	if !ok {
		target = c.freshAt(lvl)
	}
	index, ok := c.resolveTypeAnn(scope, ta.Index, lvl)
	if !ok {
		index = c.freshAt(lvl)
	}
	t := &soltype.IndexType{Target: target, Index: index}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveCondTypeAnn lowers `if Check : Extends { Then } else { Else }` to a CondType residual and
// stores it unreduced, so the annotation prints the way the source wrote it. constrain decides the
// branch when it checks a constraint against it: a ground `Check <: Extends` probe selects Then or
// Else, while a conditional over a type parameter stays symbolic. An unsupported operand recovers to
// a fresh var, cascade-safe like the Promise<bad> recovery.
//
// Each `infer U` clause in the Extends operand introduces the name U. The name is declared once, in
// a child scope, before either operand resolves, so the clause and the Then branch's references to
// it share one declaration and a capture substituted for that declaration reaches both. The child
// scope covers the Extends and Then operands, matching the position TypeScript scopes an `infer`
// name to, so `if T : [infer U] { U } else { boolean }` resolves its Then branch to the capture its
// Extends declares while the same name written in the Else branch is an unbound reference. The
// evaluator fills each capture from the subtype check that decides the branch, at reduction time.
//
// A conditional whose Check is written as a bare type-parameter reference is marked Distribute, the
// naked-type-parameter rule the evaluator applies when the Check grounds to a union.
func (c *checker) resolveCondTypeAnn(scope *Scope, ta *ast.CondTypeAnn, lvl int) (soltype.Type, bool) {
	// Declare each name the Extends operand introduces, so the clause that declares it and the Then
	// branch's references to it resolve to one shared declaration.
	condScope := scope
	if names := ast.CaptureNames(ta.Extends); len(names) > 0 {
		condScope = scope.Child()
		for _, name := range names {
			condScope.defineType(name, TypeBinding{Type: c.ctx.freshInferDecl(name)})
		}
	}

	// The Extends operand is the one position an `infer` clause is legal in. Save and restore the
	// flag around each operand so a nested conditional's own operands decide it independently.
	savedInCondExtends := c.inCondExtends
	defer func() { c.inCondExtends = savedInCondExtends }()

	c.inCondExtends = false
	check, checkOK := c.resolveTypeAnn(scope, ta.Check, lvl)
	if !checkOK {
		check = c.freshAt(lvl)
	}

	c.inCondExtends = true
	// The pattern describes what to match rather than what a value holds, so a function type in
	// it matches a function that holds a borrow. A fresh lifetime sets no limit on one.
	restore := c.elideFuncsAs(elideFresh)
	extends, ok := c.resolveTypeAnn(condScope, ta.Extends, lvl)
	restore()
	if !ok {
		extends = c.freshAt(lvl)
	}

	c.inCondExtends = false
	then, ok := c.resolveTypeAnn(condScope, ta.Then, lvl)
	if !ok {
		then = c.freshAt(lvl)
	}
	els, ok := c.resolveTypeAnn(scope, ta.Else, lvl)
	if !ok {
		els = c.freshAt(lvl)
	}

	t := &soltype.CondType{
		Check:   check,
		Extends: extends,
		Then:    then,
		Else:    els,
		// A Check the resolver could not resolve recovered to a fresh var, which is the same kind
		// nakedTypeParamCheck accepts, so the flag is decided only when the written Check actually
		// resolved. Otherwise a bare unresolvable name would be read as a type parameter.
		Distribute: checkOK && nakedTypeParamCheck(ta.Check, check),
	}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveInferTypeAnn lowers an `infer U` clause to the binder the evaluator captures a type at,
// reading U's declaration from the scope resolveCondTypeAnn declared it in so the binder and the
// branch's references carry one id. The clause is legal only inside a
// conditional's Extends operand, which is where a matched position exists to capture; anywhere else
// it names no capture, so it reports an unsupported feature and recovers.
func (c *checker) resolveInferTypeAnn(scope *Scope, ta *ast.InferTypeAnn) (soltype.Type, bool) {
	b, found := scope.GetType(ta.Name)
	decl, isDecl := b.Type.(*soltype.InferType)
	// resolveCondTypeAnn declares every name it collects from an Extends operand, so a clause reached
	// while resolving one always finds its declaration. A clause anywhere else finds none, or finds a
	// binding of some other sort under the same name, and is rejected either way.
	if !c.inCondExtends || !found || !isDecl {
		return c.reportUnsupportedFeature(ta, "infer outside a conditional type's extends operand"), false
	}
	t := &soltype.InferType{ID: decl.ID, Name: decl.Name, Binder: true}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// nakedTypeParamCheck reports whether a conditional's Check was written as a bare reference to a
// type parameter, the shape TypeScript distributes a union Check over. The written form must be a
// name with no type arguments, and that name must resolve to a type variable, which is what
// resolveTypeParams mints for each `<T>` binder. A literal type, an alias, or a `[T]` wrapper each
// fails one of the two tests, so the conditional decides a union Check as a whole. This is the first
// of the two conditions distribution needs; soltype.CondType's Distribute field states both.
func nakedTypeParamCheck(ann ast.TypeAnn, resolved soltype.Type) bool {
	ref, ok := ann.(*ast.TypeRefTypeAnn)
	if !ok || len(ref.TypeArgs) > 0 {
		return false
	}
	_, isVar := resolved.(*soltype.TypeVarType)
	return isVar
}

// resolveTypeOfTypeAnn lowers a `typeof v` query to a TypeofType residual: it resolves the value's
// type at annotation time and stores it unrendered behind the value reference, so the annotation
// prints `typeof v` the way the source wrote it while constrain compares against the resolved type.
// A namespace with no member of the written name reports UnknownNamespaceMemberError. Any other
// name or member that resolves to no readable value reports an unsupported feature. Both recover.
func (c *checker) resolveTypeOfTypeAnn(scope *Scope, ta *ast.TypeOfTypeAnn) (soltype.Type, bool) {
	path := c.typeofPath(scope, ta, ta.Value)
	if path.err {
		return &soltype.ErrorType{}, false
	}
	if path.value == nil {
		return c.reportUnsupportedFeature(ta, "typeof of a name that is not a readable value"), false
	}
	t := &soltype.TypeofType{Ident: ast.QualIdentToString(ta.Value), Ty: path.value}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveTemplateLitTypeAnn lowers a template literal type such as `on${T}` to a
// TemplateLitType residual and stores it unreduced, so the annotation prints the way the source
// wrote it rather than the reduced union of string literals. constrain reduces the residual when it
// checks a constraint against it, mirroring resolveKeyOfTypeAnn. The parser records one more fixed
// segment than interpolation, so Quasis carries len(Interps)+1 entries. An unsupported
// interpolation recovers to a fresh var, cascade-safe like the Promise<bad> recovery.
func (c *checker) resolveTemplateLitTypeAnn(scope *Scope, ta *ast.TemplateLitTypeAnn, lvl int) (soltype.Type, bool) {
	quasis := make([]string, len(ta.Quasis))
	for i, q := range ta.Quasis {
		quasis[i] = q.Value
	}
	interps := make([]soltype.Type, len(ta.TypeAnns))
	for i, ann := range ta.TypeAnns {
		t, ok := c.resolveTypeAnn(scope, ann, lvl)
		if !ok {
			t = c.freshAt(lvl)
		}
		interps[i] = t
	}
	t := &soltype.TemplateLitType{Quasis: quasis, Interps: interps}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// stringIntrinsics maps each intrinsic string operator's reference name to its kind, so a
// `Uppercase<T>` reference resolves to a StringIntrinsicType residual. A user-defined type of the
// same name takes precedence, since resolveScopedTypeRef runs first.
var stringIntrinsics = map[string]soltype.StringIntrinsicKind{
	"Uppercase":    soltype.Uppercase,
	"Lowercase":    soltype.Lowercase,
	"Capitalize":   soltype.Capitalize,
	"Uncapitalize": soltype.Uncapitalize,
}

// resolveStringIntrinsic lowers an intrinsic string-operator reference `Uppercase<T>` and its three
// siblings to a StringIntrinsicType residual, stored unreduced so the annotation prints the way the
// source wrote it. It matches only a single-argument reference with no lifetime arguments; any other
// name or arity reports ok=false so the caller falls through to its unsupported-feature recovery. An
// unsupported operand recovers to a fresh var, cascade-safe like the Promise<bad> recovery.
func (c *checker) resolveStringIntrinsic(scope *Scope, ta *ast.TypeRefTypeAnn, lvl int) (soltype.Type, bool) {
	kind, named := stringIntrinsics[ast.QualIdentToString(ta.Name)]
	if !named {
		return nil, false
	}
	operand, ok := c.unaryIntrinsicOperand(scope, ta, lvl)
	if !ok {
		return nil, false
	}
	t := &soltype.StringIntrinsicType{Kind: kind, Operand: operand}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// unaryIntrinsicOperand resolves the sole type argument of a one-argument intrinsic reference such
// as `Uppercase<T>` or `Exact<T>`. ok=false means the reference is not the one-argument form those
// intrinsics take, because its arity is not one or it carries a lifetime argument. The caller then
// reports no match, and its own caller falls through to the unsupported-feature recovery. An
// unsupported operand recovers to a fresh var, cascade-safe like the Promise<bad> recovery.
func (c *checker) unaryIntrinsicOperand(scope *Scope, ta *ast.TypeRefTypeAnn, lvl int) (soltype.Type, bool) {
	if len(ta.TypeArgs) != 1 || len(ta.LifetimeArgs) > 0 || ta.Lifetime != nil {
		return nil, false
	}
	operand, ok := c.resolveTypeAnn(scope, ta.TypeArgs[0], lvl)
	if !ok {
		operand = c.freshAt(lvl)
	}
	return operand, true
}

// exactnessIntrinsics maps each exactness operator's reference name to its kind, so an `Exact<T>`
// reference resolves to an ExactnessType residual. A user-defined type of the same name takes
// precedence, since resolveScopedTypeRef runs first.
var exactnessIntrinsics = map[string]soltype.ExactnessKind{
	"Exact":   soltype.MakeExact,
	"Inexact": soltype.MakeInexact,
}

// resolveExactnessIntrinsic lowers an `Exact<T>` or `Inexact<T>` reference to an ExactnessType
// residual, stored unreduced so the annotation prints the way the source wrote it. It matches only a
// single-argument reference with no lifetime arguments; any other name or arity reports ok=false so
// the caller falls through to its unsupported-feature recovery.
func (c *checker) resolveExactnessIntrinsic(scope *Scope, ta *ast.TypeRefTypeAnn, lvl int) (soltype.Type, bool) {
	kind, named := exactnessIntrinsics[ast.QualIdentToString(ta.Name)]
	if !named {
		return nil, false
	}
	operand, ok := c.unaryIntrinsicOperand(scope, ta, lvl)
	if !ok {
		return nil, false
	}
	t := &soltype.ExactnessType{Kind: kind, Operand: operand}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// typeofPath resolves a `typeof` operand, or a prefix of one, to the value or namespace it
// names. The operand is a bare value name, a member chain `p.x`, or a value reached through
// namespaces such as `shapes.unitCircle.center`. Each step follows the precedence resolvePath
// gives a member expression:
//
//   - A bare name reads a value binding before a namespace.
//   - A step off a namespace reads a nested namespace before a value member.
//   - A step off a value projects the property off the value's type.
//
// A namespace with no member of the step's name reports UnknownNamespaceMemberError against ta
// and sets `err`. Any other step that does not resolve returns the zero pathResult and reports
// nothing.
//
// A value is a binding's coalesced scheme type or a property read off one. It is not stamped
// with provenance, since it is a shared type rather than the freshly-minted unique pointer
// recordProv requires, so a mismatch blames its constraint site.
func (c *checker) typeofPath(scope *Scope, ta *ast.TypeOfTypeAnn, ident ast.QualIdent) pathResult {
	switch id := ident.(type) {
	case *ast.Ident:
		if b, ok := c.lookupValueBinding(scope, id.Name); ok {
			// bindingType takes the scheme's coalesced concrete type, not a fresh inference
			// var that would coalesce to `unknown` in a negative position such as the operand
			// of `keyof typeof v`. The dep graph orders v first, so its scheme is final here.
			// A definition-less binding yields nil and resolves to nothing.
			value := bindingType(b)
			// Hover reads the type of each name in the path from these records.
			c.recordTypeofSegment(id, value)
			return pathResult{value: value}
		}
		if ns, ok := scope.GetNamespace(id.Name); ok {
			return pathResult{ns: ns}
		}
	case *ast.Member:
		left := c.typeofPath(scope, ta, id.Left)
		name := id.Right.Name
		switch {
		case left.err:
			return left
		case left.ns != nil:
			if nested, ok := left.ns.Nested[name]; ok {
				return pathResult{ns: nested}
			}
			b, ok := left.ns.Values[name]
			if !ok {
				c.report(&UnknownNamespaceMemberError{Node: ta, NS: left.ns, Name: name})
				return pathResult{err: true}
			}
			value := bindingType(b)
			c.recordTypeofSegment(id.Right, value)
			return pathResult{value: value}
		case left.value != nil:
			if t, ok := c.typeofMember(left.value, name); ok {
				c.recordTypeofSegment(id.Right, t)
				return pathResult{value: t}
			}
		}
	}
	return pathResult{}
}

// recordTypeofSegment records t, the type a name in a `typeof` path reads, against
// that name, so `typeof a.b` records the type of `a` on `a` and the type of `a.b` on
// `b`. A nil t records nothing.
func (c *checker) recordTypeofSegment(name *ast.Ident, t soltype.Type) {
	if t != nil {
		c.recordType(name, t)
	}
}

// lookupValueBinding resolves a bare value name, ranking its sources the way
// lookupClassBinding ranks a type name's:
//
//  1. A binding between the reference and the module scope, such as a parameter.
//  2. A sibling in the reference's own namespace, keyed `ns.Name`.
//  3. Every other binding, through the plain lexical walk.
//
// Step 2 reads c.classNamespace, the namespace of the declaration being inferred.
func (c *checker) lookupValueBinding(scope *Scope, name string) (ValueBinding, bool) {
	if c.moduleScope != nil && c.classNamespace != "" {
		if b, ok := scope.getValueBefore(name, c.moduleScope); ok {
			return b, true
		}
		if b, ok := c.moduleScope.OwnValue(declScopeKey(c.classNamespace, name)); ok {
			return b, true
		}
	}
	return scope.GetValue(name)
}

// typeofMember projects the named property off a `typeof p.x` receiver. It reads the member off
// the carrier object typeofCarrier returns, and returns nothing when the receiver is not an
// object or carries no such readable member.
func (c *checker) typeofMember(recv soltype.Type, name string) (soltype.Type, bool) {
	obj, ok := c.ctx.readCarrierObject(c.typeofCarrier(recv))
	if !ok {
		return nil, false
	}
	read, hasValue, _ := memberReadContribution(obj, name)
	if !hasValue {
		return nil, false
	}
	return read, true
}

// typeofCarrier returns the type a member is read off when recv is the receiver of
// `typeof p.x`. It strips borrow wrappers and expands transparent aliases, repeating
// through both, since an alias body may be a borrow of another alias. With `type PointRef =
// &Point`, a receiver typed `PointRef` yields Point's object type. A seen-set of alias names
// stops a cycle such as `type A = &A`.
func (c *checker) typeofCarrier(recv soltype.Type) soltype.Type {
	seen := set.NewSet[string]()
	t := readCarrier(recv)
	for {
		t = peelBorrows(t)
		alias, ok := t.(*soltype.AliasType)
		if !ok || seen.Contains(alias.Name) {
			return t
		}
		seen.Add(alias.Name)
		t = c.ctx.expandAlias(alias)
	}
}

// restParamSlot reads the `...` marker off one written parameter, returning the pattern to
// bind, whether the parameter is a rest slot, and the optional marker to keep. A parameter
// with no marker comes back unchanged. It is restParamSlotShape plus the diagnostics.
//
// The Rest flag it returns is what raises the function's accept-set ceiling and what an
// `infer` clause in the slot captures the surplus arguments into. Three things the parser
// accepts are rejected here, and each recovers the parameter to a positional one so the
// function keeps its arity.
//
//  1. A rest parameter written anywhere but last, since acceptSet reads the flag off the last
//     parameter only. last says whether this is that parameter.
//  2. A rest parameter with no type annotation. The slot's type is what says how many
//     arguments the parameter binds, and the fresh var an unannotated parameter recovers to
//     says nothing, so keeping Rest would let the initializer decide the declared type's
//     arity.
//  3. A rest parameter marked `?`. A slot binding zero or more arguments is already omittable
//     and a tuple slot fixes its count, so the marker changes nothing.
//
// Shared by the function type annotation and the function declaration, so `fn (...xs: T) -> R`
// written as a type and `fn f(...xs: T) -> R` written as a declaration agree on the slot.
func (c *checker) restParamSlot(p *ast.Param, last bool) (ast.Pat, bool, bool) {
	pat, rest, optional := restParamSlotShape(p, last)
	rp, isRest := p.Pattern.(*ast.RestPat)
	if !isRest || rest {
		return pat, rest, optional
	}
	switch {
	case !last:
		c.report(&RestParamNotLastError{Param: rp})
	case p.TypeAnn == nil:
		c.report(&RestParamNeedsTypeError{Param: rp})
	default:
		c.report(&OptionalRestParamError{Param: rp})
	}
	return pat, rest, optional
}

// paramDefault returns the default value a parameter written `x = value` carries, or nil
// when it has none.
func paramDefault(p *ast.Param) ast.Expr {
	if ip, ok := p.Pattern.(*ast.IdentPat); ok {
		return ip.Default
	}
	return nil
}

// restParamSlotShape reads the `...` marker off one written parameter without reporting,
// returning the pattern to bind, whether the parameter is a well-formed rest slot, and the
// optional marker to keep. last says whether p is the final parameter. restParamSlot layers
// the diagnostics on top, so a caller that needs only the shape reads it here and the same
// malformed slot is reported once. A member's signature stub is such a caller, and it needs
// the same answer the signature that replaces it will carry, since linkMemberSig compares the
// two and a differing arity would report on top of the diagnostic restParamSlot already filed.
func restParamSlotShape(p *ast.Param, last bool) (ast.Pat, bool, bool) {
	rp, ok := p.Pattern.(*ast.RestPat)
	if !ok {
		// A parameter with a default value may be omitted, since the default fills it.
		return p.Pattern, false, p.Optional || paramDefault(p) != nil
	}
	switch {
	case !last, p.TypeAnn == nil:
		return rp.Pattern, false, p.Optional
	case p.Optional:
		// The recovery drops the `?` marker along with Rest. Keeping it would give the
		// parameter an accept-set the source never asked for, so `m(&self, ...xs?: Array<T>)`
		// would accept zero or one argument where its recovered signature accepts exactly one.
		return rp.Pattern, false, false
	default:
		return rp.Pattern, true, p.Optional
	}
}

// resolveFuncValueTypeAnn lowers a function type annotation written where a value's type goes,
// such as `'a fn (x: number) -> number`. It is resolveFuncTypeAnn with the function's own
// lifetime set to the one funcAnnLifetime returns.
func (c *checker) resolveFuncValueTypeAnn(scope *Scope, ta *ast.FuncTypeAnn, lvl int) (soltype.Type, bool) {
	lt := c.funcAnnLifetime(ta, lvl)
	t, ok := c.resolveSignatureAnn(scope, ta, nil, lvl, true)
	if ft, isFn := t.(*soltype.FuncType); isFn {
		ft.Lt = lt
		ft.ElidedIn = c.elidedIn(lt, "")
	}
	return t, ok
}

// funcAnnLifetime returns the lifetime of the function ta declares, as a `fn` type or as a
// method, a getter or a setter of an object type. It is the written one, the `'a` of
// `'a fn () -> R` or of `{'a m(&self) -> R}`, or the one elidedFuncLifetime picks when none is
// written. A written lifetime names one of the enclosing scope, so call this before
// resolveFuncTypeAnn opens the annotation's own lifetime scope.
func (c *checker) funcAnnLifetime(ta *ast.FuncTypeAnn, lvl int) soltype.Lifetime {
	if ta.Lifetime != nil {
		return c.resolveLifetimeAnn(ta.Lifetime, lvl)
	}
	lt := c.elidedFuncLifetime(lvl)
	// A function type a return type writes with no lifetime may hold any input.
	if c.retLts != nil && lt != nil {
		return c.returnFuncLifetime(ta, lt)
	}
	return lt
}

// resolveFuncTypeAnn lowers a function type annotation `fn<T>(p: A, ...) -> R` into a
// soltype.FuncType, recovering an unsupported part to a fresh var so the shape survives. A
// `<T>` list resolves through resolveTypeParams into a child scope, so a parameter, return,
// or union member that names `T` reads the annotation's own quantified var.
func (c *checker) resolveFuncTypeAnn(scope *Scope, ta *ast.FuncTypeAnn, recv *ast.MethodReceiver, lvl int) (soltype.Type, bool) {
	return c.resolveSignatureAnn(scope, ta, recv, lvl, false)
}

// resolveSignatureAnn is resolveFuncTypeAnn with bindElided choosing what a lifetime a parameter
// leaves out means. When it is true, each such lifetime is one of the result's own lifetime
// parameters, marked Elided, and the return type and the throws clause take their elided borrows'
// lifetime from the parameters. When it is false, it is free in the result.
func (c *checker) resolveSignatureAnn(scope *Scope, ta *ast.FuncTypeAnn, recv *ast.MethodReceiver, lvl int, bindElided bool) (soltype.Type, bool) {
	// The annotation is a signature of its own, so an enclosing return type's elision does
	// not reach its positions.
	savedRetLts := c.retLts
	c.retLts = nil
	defer func() { c.retLts = savedRetLts }()
	// A function type annotation is its own quantifier scope, so give it its own
	// named-lifetime map the way inferFunc does for a function body. Without this a
	// nested `fn<'a: 'static>(…)` annotation would resolve `'a` to the enclosing
	// function's `'a` and its declared bound would force that outer lifetime, so an
	// unrelated borrow parameter of the enclosing function would be pinned to 'static.
	defer c.enterLifetimeScope(ta.LifetimeParams)()

	// Resolve the annotation's type parameters into a child scope so a parameter, the
	// return, and any union member all read a sibling `T` as one shared var. A
	// non-generic annotation reuses the enclosing scope.
	annScope := scope
	var typeParams []*soltype.TypeParam
	if len(ta.TypeParams) > 0 {
		annScope = scope.Child()
		// A type parameter's bound constrains a parameter's type, so a function type in it
		// gets a fresh lifetime as one written in the parameter would.
		restore := c.elideFuncsAs(elideFresh)
		typeParams = c.resolveTypeParams(annScope, lvl, ta.TypeParams)
		restore()
	}

	// Report any named lifetime this annotation uses without binding it in its own `<…>`
	// list, and the symmetric unused binder, before lowering its bounds interns the names.
	c.checkLifetimeDeclarations(ta.LifetimeParams, recv, ta.Params, ta.Return, ta.Throws)
	c.lowerLifetimeParamBounds(ta.LifetimeParams, lvl)

	// A function type written with no lifetime in a parameter gets a fresh one, and one in the
	// return type gets one only when a parameter has a lifetime to tie it to.
	defer c.elideFuncsAs(elideFresh)()
	inputMark := c.ctx.lifetimeCounter
	savedImplied := c.impliedLts
	c.impliedLts = nil
	defer func() { c.impliedLts = savedImplied }()
	// A callback written in a parameter may name a lifetime this signature binds.
	restoreScope := c.enterSignatureLifetimeScope(ta.LifetimeParams, signatureAnns(ta.Params, ta.Return, ta.Throws), lvl)
	params := make([]*soltype.FuncParam, len(ta.Params))
	for i, p := range ta.Params {
		pat, rest, optional := c.restParamSlot(p, i == len(ta.Params)-1)
		// A missing or unsupported parameter annotation recovers to a fresh var so
		// the function keeps its arity and shape, cascade-safe like Promise<bad>.
		var pt soltype.Type = c.freshAt(lvl)
		if p.TypeAnn != nil {
			// A parameter's annotation sits one position deeper in the input, which flips the
			// variance. reportSelfInInput reads the depth to judge where a `Self` was written.
			c.inputDepth++
			t, ok := c.resolveTypeAnn(annScope, p.TypeAnn, lvl)
			c.inputDepth--
			if ok {
				pt = t
			}
		}
		// A generic function in parameter position is a rank-2 callback such as
		// `cb: <T>(x: T) -> T`. Its `<T>` binder is kept on the parameter's FuncType, so a
		// call site checks each argument against it by skolemizing `T`, and a use inside the
		// body instantiates `T` per call. constrain's FuncType arm performs both steps.
		// The pattern is carried for rendering and round-tripping only, with no scope
		// binding. mirrorParamPat preserves its full shape.
		params[i] = &soltype.FuncParam{Pattern: c.mirrorParamPat(pat), Type: pt, Optional: optional, Rest: rest}
	}

	elided := &elidedBinder{}
	var retLts *returnLifetimes
	if bindElided {
		elided.named = c.signatureLifetimeParams(lvl, ta.LifetimeParams)
		elided.params = c.elidedLifetimeParams(params, inputMark)
		sig := &ast.FuncSig{LifetimeParams: ta.LifetimeParams, TypeParams: ta.TypeParams, Params: ta.Params, Return: ta.Return, Throws: ta.Throws}
		retLts = newReturnLifetimes(nil, params, nil, sig, "", c.lifetimeNamesInScope(), c.impliedLts, typeParams)
		if retLts != nil {
			retLts.binder = elided
		}
	}
	c.fnElision = c.returnElision(inputMark, ta.LifetimeParams)
	// A member's `&self` is an input lifetime, though the receiver is lowered elsewhere.
	if recv != nil && !recv.Consumes() {
		c.fnElision = elideFresh
	}
	// The parser requires `-> R`, so ta.Return is normally non-nil. Guard
	// defensively and recover an unsupported or absent return to a fresh var,
	// keeping the function shape.
	var ret soltype.Type = c.freshAt(lvl)
	if ta.Return != nil {
		if t, ok := c.resolveReturnAnn(annScope, ta.Return, lvl, retLts); ok {
			ret = t
		}
	}

	// An absent clause leaves Throws nil, which reads as `never`: the annotation promises
	// the function raises nothing. An unsupported clause recovers to a fresh var instead,
	// matching the parameter and return positions, so it is not re-reported at every use.
	var throws soltype.Type
	if ta.Throws != nil {
		throws = c.freshAt(lvl)
		if t, ok := c.resolveReturnAnn(annScope, ta.Throws, lvl, retLts.throwsLifetimes()); ok {
			throws = t
		}
	}
	restoreScope()
	// A name only the return type or the throws clause writes is interned by now.
	for _, lp := range c.signatureLifetimeParams(lvl, ta.LifetimeParams) {
		if elided.param(lp.Var) == nil {
			elided.named = append(elided.named, lp)
		}
	}

	// The annotation's own `<'a>` list is the type's binder, so a parameter written
	// `f: fn <'a>(q: &'a T) -> &'a T` is quantified over 'a and each call of `f` binds it
	// afresh, the way a call binds a `<T>` the annotation writes.
	t := &soltype.FuncType{
		Params:         params,
		Ret:            ret,
		Throws:         throws,
		Inexact:        ta.Inexact,
		TypeParams:     typeParams,
		LifetimeParams: elided.all(),
	}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// elidedLifetimeParams returns a parameter marked Elided for each lifetime params hold at their
// signature's own level that no name in scope denotes and that was minted at or after mark.
// params are a function type's parameters and mark is the lifetime counter before they resolved.
func (c *checker) elidedLifetimeParams(params []*soltype.FuncParam, mark int) []*soltype.LifetimeParam {
	skip := set.NewSet[*soltype.LifetimeVar]()
	for _, v := range c.namedLifetimes {
		skip.Add(v)
	}
	var out []*soltype.LifetimeParam
	for _, p := range params {
		col := &inputLifetimeCollector{}
		p.Type.Accept(col, soltype.Negative)
		for _, lt := range col.lts {
			lv, isVar := lt.(*soltype.LifetimeVar)
			if !isVar || lv.ID < mark || skip.Contains(lv) {
				continue
			}
			skip.Add(lv)
			out = append(out, &soltype.LifetimeParam{Var: lv, Elided: true})
		}
	}
	return out
}

// isWildcardAnn reports whether ta is the `_` inference placeholder. A signature position
// written `_` asks to be inferred rather than declaring a type, so a check that faults an
// over-declared signature has nothing to fault there.
func isWildcardAnn(ta ast.TypeAnn) bool {
	_, wildcard := ta.(*ast.WildcardTypeAnn)
	return wildcard
}

// mirrorParamPat structurally mirrors a function-type-annotation parameter pattern
// into its soltype.Pat for rendering. A shape with no soltype counterpart is dropped.
func (c *checker) mirrorParamPat(pat ast.Pat) soltype.Pat {
	switch p := pat.(type) {
	case *ast.IdentPat:
		return &soltype.IdentPat{Name: p.Name}
	case *ast.WildcardPat:
		return &soltype.WildcardPat{}
	case *ast.LitPat:
		if _, atomPat, isAtom := atomLitOf(p.Lit); isAtom {
			return atomPat
		}
		if lt, ok := c.litTypeOf(p.Lit); ok {
			return &soltype.LitPat{Lit: lt.Lit}
		}
		return nil
	case *ast.RestPat:
		return &soltype.RestPat{Pattern: c.mirrorParamPat(p.Pattern)}
	case *ast.TuplePat:
		elems := make([]soltype.Pat, 0, len(p.Elems))
		for _, e := range p.Elems {
			elems = append(elems, c.mirrorParamPat(e))
		}
		return &soltype.TuplePat{Elems: elems}
	case *ast.ObjectPat:
		fields := make([]*soltype.ObjectPatField, 0, len(p.Elems))
		var rest soltype.Pat
		for _, elem := range p.Elems {
			switch e := elem.(type) {
			case *ast.ObjShorthandPat:
				// A bare `{x}` mirrors to a field whose value is the IdentPat `x`.
				fields = append(fields, &soltype.ObjectPatField{Name: e.Key.Name, Value: &soltype.IdentPat{Name: e.Key.Name}})
			case *ast.ObjKeyValuePat:
				fields = append(fields, &soltype.ObjectPatField{Name: e.Key.Name, Value: c.mirrorParamPat(e.Value)})
			case *ast.ObjRestPat:
				// An object's rest has no position among the named fields, so it mirrors
				// into ObjectPat.Rest rather than into the field list. A sub-pattern with
				// no soltype counterpart mirrors to the wildcard rather than to nil, so
				// the written `...` still renders. `{x, .../ab/}` reads back `{x, ..._}`,
				// the same recovery the tuple path's `[a, ..._]` produces, instead of
				// dropping the rest and reading back `{x}`.
				rest = c.mirrorParamPat(e.Pattern)
				if rest == nil {
					rest = &soltype.WildcardPat{}
				}
			}
		}
		return &soltype.ObjectPat{Fields: fields, Rest: rest}
	case *ast.ExtractorPat:
		args := make([]soltype.Pat, len(p.Args))
		for i, a := range p.Args {
			args[i] = c.mirrorParamPat(a)
		}
		return &soltype.ExtractorPat{Name: ast.QualIdentToString(p.Name), Args: args}
	case *ast.InstancePat:
		obj, _ := c.mirrorParamPat(p.Object).(*soltype.ObjectPat)
		return &soltype.InstancePat{ClassName: ast.QualIdentToString(p.ClassName), Object: obj}
	default:
		return nil
	}
}

// resolveMutableTypeAnn reports a `mut T` annotation as an OwnedMutTypeError and resolves
// to T. An owned value's mutability belongs to its binding, so no type carries it. The
// annotation recovers to the type it wraps, which keeps the surrounding binding typed.
func (c *checker) resolveMutableTypeAnn(scope *Scope, ta *ast.MutableTypeAnn, lvl int) (soltype.Type, bool) {
	c.report(&OwnedMutTypeError{Ann: ta})
	return c.resolveTypeAnn(scope, ta.Target, lvl)
}

// resolveRefTypeAnn lowers a borrow annotation `&T`, `&mut T`, `&'a T`, or `&'a mut T`
// to a soltype.RefType{Mut, Lt, Inner}. The inner must be a RefInner. A borrow of a
// value type such as a primitive or a function has nothing to point at and is reported
// as an unsupported feature.
//
// resolveLifetimeAnn mints the lifetime. A bare `&` gets a fresh inferred lifetime, and
// `&'a` resolves the named lifetime to the variable that name denotes in the current
// function. Display naming is decided structurally at coalesce time, so a borrow that
// reaches an output renders under a quantified name like `&'a {x}`, while one that
// connects nothing elides. The result always carries a lifetime.
func (c *checker) resolveRefTypeAnn(scope *Scope, ta *ast.RefTypeAnn, lvl int) (soltype.Type, bool) {
	lt := c.resolveBorrowLifetime(ta, lvl)
	inner, ok := c.resolveTypeAnn(scope, ta.Inner, lvl)
	if !ok {
		// Recover an unsupported inner to a fresh var so the borrow wrapper survives, cascade-safe.
		inner = c.freshAt(lvl)
	}
	// A borrow whose pointee is itself a borrow collapses to depth one.
	if nested, isRef := inner.(*soltype.RefType); isRef {
		return c.normalizeNestedBorrow(ta, lt, nested)
	}
	ri, isRI := inner.(soltype.RefInner)
	if !isRI {
		return c.reportUnsupportedFeature(ta, "borrow of a non-borrowable type"), false
	}
	// The lazy deep-mut form stores `&mut {a: {x}}` verbatim. The deep-mut rule is
	// applied at access and constrain time rather than by rewriting the pointee's
	// children here.
	t := &soltype.RefType{Mut: ta.Mut, Lt: lt, Inner: ri}
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// normalizeNestedBorrow collapses a borrow whose pointee is itself a borrow to depth
// one, for a nested borrow such as `&&Point`. Two cases:
//
//   - An immutable outer layer collapses, since an immutable borrow is Copy. `&'a &'b
//     Point` reduces to `&'a Point` at the outer lifetime, with 'b outliving 'a.
//   - A mutable outer layer is uninhabitable, since `&mut &…` would repoint the inner
//     borrow, which needs a storage cell the JS target cannot express. It is rejected.
func (c *checker) normalizeNestedBorrow(ta *ast.RefTypeAnn, outerLt soltype.Lifetime, inner *soltype.RefType) (soltype.Type, bool) {
	if ta.Mut {
		return c.reportUnsupportedFeature(ta, "mutable borrow of a borrow is uninhabitable"), false
	}
	if inner.Lt != nil && outerLt != nil {
		c.ctx.constrainLt(inner.Lt, outerLt)
	}
	t := soltype.NewRef(false, outerLt, inner.Inner)
	c.recordProv(t, ta, AnnotationType)
	return t, true
}

// resolveLifetimeAnn resolves the lifetime of a borrow annotation. A nil node is
// an inferred borrow and mints a fresh lifetime. `'static` resolves to soltype.Static.
// Any other named `'a` resolves to the variable that name denotes.
func (c *checker) resolveLifetimeAnn(node ast.LifetimeAnnNode, lvl int) soltype.Lifetime {
	switch n := node.(type) {
	case *ast.LifetimeAnn:
		return c.boundLifetime(n.Name, lvl)
	default:
		// A nil node, or any unexpected form, is an inferred borrow with a fresh lifetime.
		return c.ctx.freshLifetime(lvl)
	}
}

// resolveBorrowLifetime resolves the lifetime of the borrow annotation ta. A borrow that
// a return type writes with no lifetime takes the one elision gives it. One that the body of an
// interface or a type alias writes so takes that declaration's lifetime, or 'static when the
// declaration has several. Any other resolves through resolveLifetimeAnn.
func (c *checker) resolveBorrowLifetime(ta *ast.RefTypeAnn, lvl int) soltype.Lifetime {
	if ta.Lifetime == nil && c.retLts != nil {
		return c.returnBorrowLifetime(ta, lvl)
	}
	if ta.Lifetime == nil && c.fnElision == elideDecl {
		return c.declLt
	}
	if ta.Lifetime == nil && c.fnElision == elideStatic && c.elisionDecl != nil && c.elisionDecl.Param != "" {
		// A fresh lifetime would be one that no reference names, so nothing would track the
		// borrow through a value of the declared type.
		return soltype.Static
	}
	return c.resolveLifetimeAnn(ta.Lifetime, lvl)
}

// lowerLifetimeParamBounds lowers each declared `'a: 'b` bound ("'a outlives 'b") to
// constrainLt('a, 'b), so a signature's bound solves like one a body infers. Names
// resolve through namedLifetime, so a bound and a borrow writing the same name share a
// lifetime. A 'static right-hand side forces the lifetime to 'static; a 'static
// left-hand side is skipped, since the parser already rejects it as a binder.
func (c *checker) lowerLifetimeParamBounds(params []*ast.LifetimeParam, lvl int) {
	for _, p := range params {
		if len(p.Bounds) == 0 || p.Name == "static" {
			continue
		}
		sub := c.namedLifetime(p.Name, lvl)
		for _, b := range p.Bounds {
			c.ctx.constrainLt(sub, c.boundLifetime(b.Name, lvl))
		}
	}
}

// boundLifetime resolves a lifetime name on the right of an outlives bound. A 'static
// resolves to soltype.Static, the bottom of the outlives lattice. Any other name interns
// through namedLifetime, sharing the variable a borrow writing that name uses.
func (c *checker) boundLifetime(name string, lvl int) soltype.Lifetime {
	if name == "static" {
		return soltype.Static
	}
	return c.namedLifetime(name, lvl)
}

// namedLifetime resolves a written lifetime name to its variable, minting one on first
// appearance so every `&'a` in one function shares a single lifetime. The map is reset
// per function by inferFunc, per function type annotation by resolveFuncTypeAnn, and
// per top-level binding by inferComponent, so the same name in two such scopes denotes
// distinct lifetimes.
func (c *checker) namedLifetime(name string, lvl int) *soltype.LifetimeVar {
	if c.namedLifetimes == nil {
		c.namedLifetimes = map[string]*soltype.LifetimeVar{}
	}
	if lt, ok := c.namedLifetimes[name]; ok {
		return lt
	}
	lt := c.ctx.freshLifetime(lvl)
	c.namedLifetimes[name] = lt
	return lt
}

// annPrim mints a FRESH PrimType for an annotation and records it against the
// annotation node (AnnotationType origin) — the "fresh-atom discipline" (§3.3).
//
// Why fresh, rather than a single shared/interned `number` value? Provenance is
// the reason. The Prov side table is keyed by POINTER IDENTITY
// (soltype.Type -> Origin), so the only way to record "this primitive came from
// THIS annotation node" is for the primitive to be its own pointer, unique to this
// annotation. Three consequences follow:
//
//   - Precise blame. A unique atom per annotation lets `val x: number = "hi"`
//     resolve its `number` operand back to the exact annotation node — surfaced as
//     the related "expected here" span — and lets a prim/prim mismatch blame the
//     offending annotation instead of degrading to the constraint site (§3.3, §3.7).
//   - No Prov-invariant conflict. recordProv requires each type pointer to map to a
//     single node; the debugProv guard panics when a pointer is re-recorded against
//     a DIFFERENT node (prov.go). A shared `number` would be recorded against every
//     `number` annotation's node in turn — a conflicting overwrite. Fresh atoms each
//     write a distinct pointer, so there is never a conflict and no last-write-wins
//     blame.
//   - Free, because correctness ignores identity. constrain compares PrimType.Prim
//     BY VALUE (`r.Prim == l.Prim`, constrain.go), never by pointer, so two
//     distinct-but-equal `number`s still subtype-match. Freshness only ever adds a
//     redundant coinductive-`seen` entry, never a loop or a spurious mismatch.
//
// (soltype interns no primitive singletons anyway, so there is nothing to share —
// minting fresh is the natural choice here, not an added cost.)
func (c *checker) annPrim(ta ast.TypeAnn, p soltype.Prim) soltype.Type {
	t := &soltype.PrimType{Prim: p}
	c.recordProv(t, ta, AnnotationType)
	return t
}
