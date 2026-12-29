package solver

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/printer"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/escalier-lang/escalier/internal/solver/ucs"
)

// SolverError is the sealed interface for constraint-solving failures. Each
// concrete struct carries typed references to the offending soltype.Type values
// (not just a rendered string) so LSP/tooling consumers can inspect what the
// error refers to — e.g. navigate to a type's declaration — without reparsing
// the message.
//
// M2.5 makes every Span() node-derived: bridge kinds self-blame from the AST node
// they carry, and constraint kinds resolve their offending operand to its minting
// node through the Prov side table (per-operand blame, §3.5). Related() exposes
// secondary contributing nodes (the expected-source alongside the actual-source;
// the prior declaration alongside the duplicate). errSpan/setSpan are gone — no
// error is stamped after the fact.
type SolverError interface {
	isSolverError()
	Message() string
	Span() ast.Span      // ALWAYS derived from a primary ast.Node
	Related() []ast.Span // node-derived; empty unless the kind carries related nodes
}

// isWarning reports whether e is a non-fatal diagnostic. The SolverError interface does
// not require IsWarning, so a plain error that lacks the method is treated as fatal. Only
// an error that implements IsWarning and returns true is a warning.
func isWarning(e SolverError) bool {
	w, ok := e.(interface{ IsWarning() bool })
	return ok && w.IsWarning()
}

// hasHardError reports whether errs contains any fatal error, ignoring warnings. A
// speculative trial consults it so a branch that succeeds while emitting a warning still
// counts as a success rather than a failure.
func hasHardError(errs []SolverError) bool {
	for _, e := range errs {
		if !isWarning(e) {
			return true
		}
	}
	return false
}

// CannotConstrainError fires when a non-variable sub/super pair fails to match:
// prim/prim mismatch, lit/lit mismatch, lit/prim mismatch, and the generic
// "no rule applies" fall-through at the end of constrain.
//
// Sub is the "actual" value, Super the "expected"; blame follows Sub to its minting
// node (when that node lies inside the constraint site — the containment guard
// that keeps identifier-flow blame on the use, not the definition, §3.8) and falls
// back to site otherwise. This is the only constraint kind that keeps a site
// fallback: its actual-value operand can legitimately resolve outside the
// constraint (an ident's definition) or not at all (an `undefined` result).
type CannotConstrainError struct {
	Sub, Super soltype.Type
	prov       NodeResolver // M2.5: type→node index; assigned after Constrain returns (§3.5)
	site       ast.Node     // M2.5: the constraint node n — the use, the fallback when Sub has no entry
	// shownSub and shownSuper are the operands as the message renders them, each a copy of
	// Sub or Super with every rigid type parameter's variable under the parameter's name.
	// blameConstraintErrors assigns them, and nil leaves the operand itself to render. Sub
	// and Super stay as `constrain` produced them, since Span resolves blame through their
	// identity.
	shownSub, shownSuper soltype.Type

	// wantMember is the member of an object Super that an object Sub does not fill, and
	// gotMember is the member Sub declares in its place. Message names the two instead of
	// rendering both operands as `object`. gotMember is nil when Sub declares nothing in its
	// place, and wantMember is nil when no single member decided the mismatch.
	wantMember, gotMember soltype.ObjTypeElem

	// unionMismatch says why an object Sub fits no member of a union Super, and Message
	// renders it in place of the operands. isObjectUnion reports that the operands are such a
	// pair, and Message then renders the two structurally when unionMismatch is nil.
	// stampBlame assigns both.
	unionMismatch *unionMismatch
	isObjectUnion bool

	// commitUnion and commitVar breadcrumb a failure back to a union-super trial that pinned a
	// var. After `"hi" <: (T | number)` commits T, a later use of T as number fails here while
	// propagating T's lower bound. The var arm sets these so Message names the union choice,
	// and both are nil for a plain mismatch with no union-trial origin.
	commitUnion *soltype.UnionType
	commitVar   *soltype.TypeVarType
}

// FuncArityMismatchError fires on FuncType <: FuncType when the two arities
// differ (M1's exact-function rule; exact-by-default requires the same number
// of params). Holds the full FuncTypes, not just the arities, so consumers can
// report param/return types too. M3 narrows the firing conditions when the
// exactness flag adds the inexact fewer-params-is-subtype arm.
//
// The subject is the super call-shape (a fresh FuncType{args, res} minted per call,
// recorded against the CallExpr), so Span() resolves precisely to the call;
// Related() follows the sub callee to a "defined here" span. site is the
// constraint node, used as a coarse fallback when neither operand resolves (e.g.
// once M3 produces higher-order FuncArity errors whose super isn't a recorded
// call-shape) so blame never degrades to the zero span.
type FuncArityMismatchError struct {
	Sub, Super *soltype.FuncType
	// The two accept-sets the rule compared, each an inclusive range of argument counts.
	// They are carried separately from Sub and Super because a rest parameter takes its
	// arity from its type rather than from the parameter count: `fn (...args: [number,
	// string]) -> R` declares one parameter and accepts exactly two arguments, so counting
	// Params would report "arity 1" for both sides of a mismatch and name neither.
	SubLo, SubHi     int
	SuperLo, SuperHi int
	prov             NodeResolver // M2.5: type→node index (§3.5)
	site             ast.Node     // M2.5: constraint node fallback when no operand resolves
}

// TupleLengthMismatchError fires on TupleType <: TupleType with different
// lengths (M1's exact-tuple case; M4 may narrow the firing conditions when the
// inexact flag is added).
//
// The subject is the sub tuple literal (recorded by inferTuple); Related() points
// at the super expected-source. Not actually reachable in M2.5 — a tuple <: tuple
// constraint needs a tuple sink (annotation/param) resolveTypeAnn does not yet
// produce — so its blame is wired but exercised from M4. site is the constraint
// node, the coarse fallback when neither tuple resolves (e.g. an M4 tuple
// annotation whose elements aren't recorded) so blame never degrades to the zero
// span.
type TupleLengthMismatchError struct {
	Sub, Super *soltype.TupleType
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback when no operand resolves
}

// MissingPropertyError fires on ObjectType <: ObjectType when the super requires a
// property the sub lacks — the object analogue of FuncArityMismatchError /
// TupleLengthMismatchError. It is the failure behind a field read on an object
// without that property (recv.foo where recv has no foo): the walk constrains
// recv <: {foo: fresh, ...}, and the absent property surfaces here. Holds both
// objects plus the missing name so consumers can inspect what was required.
//
// The subject is the property's inner result var (Super.Prop(Name)), minted by
// inferMember and recorded against the .prop identifier — so Span() blames the
// member's prop (.foo), not the receiver. Name stays: the absent property name is
// not recoverable from a single node (the super may require several properties).
// site is the constraint node, the coarse fallback when the property var has no
// entry — reachable for a concrete object <: object requirement whose property
// types are coalesced/annotation-minted (and therefore not recorded by
// inferMember); for member access it never fires, but it keeps blame off the zero
// span.
//
// `Primitive` is the primitive, literal, or `unique symbol` the read was made on when its
// members were read from its wrapper class, and nil otherwise. `Sub` is then the wrapper's
// body, which no source node produced, so Span() and Related() consult `Primitive` ahead of it.
type MissingPropertyError struct {
	Sub, Super *soltype.ObjectType
	Name       string
	Primitive  soltype.Type
	// found is the method, getter, or setter Sub declares under Name, which Message names. It is
	// nil when Sub declares no such member and when the requirement is a field read.
	found soltype.ObjTypeElem
	prov  NodeResolver // M2.5: type→node index (§3.5)
	site  ast.Node     // M2.5: constraint node fallback when the property var has no entry
}

// InexactIntoExactError fires on ObjectType <: ObjectType when the super is exact
// but the sub is inexact: an inexact source carries an open `...` tail of unknown
// properties, so it cannot satisfy an exact target that fixes its member set.
type InexactIntoExactError struct {
	Sub, Super *soltype.ObjectType
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback
}

// InexactTupleIntoExactError is the tuple twin of InexactIntoExactError. An
// inexact tuple `[T, ...]` carries an open tail of unknown trailing elements,
// so it cannot satisfy an exact tuple target `[T]` whose length is fixed,
// even when the declared element prefixes match.
type InexactTupleIntoExactError struct {
	Sub, Super *soltype.TupleType
	prov       NodeResolver
	site       ast.Node
}

// ExtraPropertyError fires on ObjectType <: ObjectType when the super is exact and
// the sub carries a property the super does not declare — width is rejected against
// an exact target. One error fires per extra property, carrying its name.
type ExtraPropertyError struct {
	Sub, Super *soltype.ObjectType
	Name       string
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback
}

// ExtraElementError is the tuple analogue of ExtraPropertyError, fired by the
// construction-site excess check (A3): a tuple LITERAL checked against a tuple
// annotation may not carry elements beyond the target's declared set, even when
// the target is inexact (`[number, ...]`). It is the parallel of the direct-call
// extra-arg lint: an inexact tail tolerates extra elements from a non-literal
// source through width subtyping, but a literal spells out its elements, so an
// extra one is a construction error. One error fires per excess element, carrying
// its index. It is reported from the walk, not from the tuple constrain arm.
type ExtraElementError struct {
	Sub, Super *soltype.TupleType
	Index      int
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: the excess element node fallback
}

// OptionalPropertyError fires on ObjectType <: ObjectType when a property is
// optional on the sub (source) but required on the super (target): the source may omit
// the property, so it cannot satisfy a target that requires it present (the object
// analogue of TypeScript's "Property 'x' is optional in type … but required in
// type …"). The converse — a required source property filling an optional target
// property — is fine, so only this direction errors.
type OptionalPropertyError struct {
	Sub, Super *soltype.ObjectType
	Name       string
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback
}

// UnknownObjectKeyError fires when an indexed-access type `T[K]` (M9 PR2) indexes an object
// with a string-literal key the object carries no member for, as in `{x: number}["z"]`. The
// access resolves to no value, so the type expression is rejected. It is minted during the
// reduction constrain performs to check a constraint against an indexed-access residual, and
// carries the object and the offending key so a consumer can inspect what was indexed.
type UnknownObjectKeyError struct {
	Object *soltype.ObjectType
	Key    string
	prov   NodeResolver // M2.5: type→node index (§3.5)
	site   ast.Node     // M2.5: constraint node fallback
}

// TupleIndexOutOfRangeError fires when an indexed-access type `T[N]` (M9 PR2) indexes a tuple
// with a numeric literal outside its element range, as in `[number, string][5]`. The tuple has
// no element at that position, so the type expression is rejected. Like UnknownObjectKeyError
// it is minted during the reduction constrain performs, and carries the tuple and the offending
// index. A non-integer or negative literal index reports through this same kind.
type TupleIndexOutOfRangeError struct {
	Tuple *soltype.TupleType
	Index float64
	prov  NodeResolver // M2.5: type→node index (§3.5)
	site  ast.Node     // M2.5: constraint node fallback
}

// TemplateLitTooComplexError fires when reducing a template literal type would enumerate more than
// maxTemplateLitCombinations string literals, as in `${A}${B}${C}` over three large unions whose
// cartesian product explodes. Materializing that union would cost unbounded memory, so the type
// expression is rejected. Like TupleIndexOutOfRangeError it is minted during the reduction constrain
// performs, and carries the template it could not expand.
type TemplateLitTooComplexError struct {
	Template *soltype.TemplateLitType
	prov     NodeResolver // M2.5: type→node index (§3.5)
	site     ast.Node     // M2.5: constraint node fallback
}

// RequiredUncountableKeysError fires when a mapped type demands a field at every key of a key set
// that names infinitely many keys, as in `{[K: string]: number}`. No object carries infinitely many
// fields, so the type is uninhabited and nothing can ever satisfy it. Only the `?`-adding form is
// meaningful over such a key set, and that form is the index signature.
//
// It is minted during reduction, once the key set has grounded. A mapped type whose key set is still
// abstract, such as one over a bare type parameter, is expected to stay symbolic and reports nothing.
// The error carries the offending member so a consumer can render the form the source wrote.
type RequiredUncountableKeysError struct {
	Mapped *soltype.MappedElem
	prov   NodeResolver
	site   ast.Node
}

// IndexSignatureKeyError fires when an indexed access reads an object with a key that none of its
// index signatures accepts, as in `{[K: number]?: V}["a"]`. A signature describes the value at every
// key of its own key set and says nothing about a key outside it, so the access resolves to nothing.
// The key is not coerced to a set's type, so a string key on a number signature takes this error
// rather than reading through as the number it spells.
//
// An object may carry several signatures over different key sets, so the message names each set it
// could have matched. Like UnknownObjectKeyError it is minted during the reduction constrain
// performs, and carries the indexed object and the offending key.
type IndexSignatureKeyError struct {
	Object *soltype.ObjectType
	Index  soltype.Type
	prov   NodeResolver
	site   ast.Node
}

// NoIndexSignatureError fires when an indexed access reads an object with a ground key that names no
// declared member and is not a string literal, as in `{a: number}[string]`. Such a key selects no
// single member, and without an index signature the object says nothing about the keys it does not
// declare, so the access resolves to nothing. The fix is an index signature, which is what gives an
// object a type at every key of a set.
//
// A key that has not grounded may still reduce to a literal naming a declared member, so it leaves
// the access symbolic rather than reaching here.
type NoIndexSignatureError struct {
	Object *soltype.ObjectType
	Index  soltype.Type
	prov   NodeResolver
	site   ast.Node
}

// ExactNonFinalClassError fires when `Exact<C>` names a class that is not declared `final`. A
// non-final class can be subclassed. A subclass instance carries members the class does not declare,
// so the class's instance type admits keys nothing at the use site can rule out. Escalier fixes a
// class's exactness where the class is declared, so no use-site form closes an open instance type
// (exact-types §2.6.2). The fix is to declare the class `final`.
//
// It is minted during reduction, once the operand has grounded to a class. `Exact<T>` over a type
// parameter stays symbolic and reports nothing.
type ExactNonFinalClassError struct {
	Class *soltype.ClassType
	prov  NodeResolver
	site  ast.Node
}

// MutabilityMismatchError fires on RefType <: RefType when the sub is an immutable
// borrow but the super is mutable: writing through the mutable target would mutate a
// value the source only lent out as read-only, so an immutable reference cannot fill
// a mutable target. The reverse — a mutable source decaying to an immutable target — is
// fine, so only this direction errors. It also fires for `{x} <: &mut {x}`, where the
// bare source is wrapped as an immutable view before re-dispatch.
type MutabilityMismatchError struct {
	Sub, Super *soltype.RefType
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback
}

// BorrowEscapeError fires when a borrow flows into an owned destination. Sub is the borrow,
// a RefType whose Lt is set. Super is the destination, which is a bare type, a union, or a
// RefType whose Lt is nil. Every borrow is rejected there, whatever its lifetime, so the
// error names the ownership mismatch rather than a lifetime that is too short.
type BorrowEscapeError struct {
	Sub   *soltype.RefType
	Super soltype.Type
	prov  NodeResolver // M2.5: type→node index (§3.5)
	site  ast.Node     // M2.5: constraint node fallback
}

// SpreadNotTupleError fires when a tuple-literal spread element ([...xs]) has an
// operand that is neither a tuple nor iterable, so it has no elements to splice in.
// `[...5]` reports one. Spread is the offending spread element and carries the blame
// span. Operand is the type it inferred to.
type SpreadNotTupleError struct {
	Spread  *ast.ArraySpreadExpr
	Operand soltype.Type
}

// SpreadOperandNotListError fires when a `...P` element of a tuple ANNOTATION has an
// operand that names no positional list, so there is nothing for the spread to
// splice. `[...number, string]` and `[...T, string]` over an unconstrained T are the
// two shapes it catches. It is the annotation counterpart of SpreadNotTupleError,
// which covers the tuple-literal form, and it carries the same message so one
// mistake reads the same written either way. Spread is the offending element and
// carries the blame span. Operand is the type it resolved to.
type SpreadOperandNotListError struct {
	Spread  *ast.RestSpreadTypeAnn
	Operand soltype.Type
}

// InexactTupleSpreadError fires when a tuple-literal spread element ([...xs]) has an
// operand that infers to an INEXACT tuple ([number, ...]) and is not the last
// element of the literal. An inexact tuple has unknown length, so an element written
// after the spread would land at an unknown position and the result tuple's shape
// could not be pinned. A trailing inexact spread is allowed and makes the whole
// result inexact. The variadic-tail forms such as [number, ...Array<number>] defer
// to M7/M9. Spread is the offending spread element and carries the blame span.
// Operand is the inexact tuple it inferred to.
type InexactTupleSpreadError struct {
	Spread  *ast.ArraySpreadExpr
	Operand *soltype.TupleType
}

// SpreadNotObjectError fires when an object-literal spread element ({...o}) has an
// operand that has no ground object shape, so its fields cannot be merged into the
// literal. The merge copies the operand object's fields in, so the operand must ground
// to a concrete object — directly, or through an alias, class, or `typeof` query. A
// spread of a type variable or a primitive cannot be merged statically. Spread is the
// offending spread element and carries the blame span. Operand is the type it inferred to.
type SpreadNotObjectError struct {
	Spread  *ast.ObjSpreadExpr
	Operand soltype.Type
}

// OwnedMutTypeError fires on a `mut T` annotation, in any position: a binding, a
// parameter, a return, a field, a tuple element, a type argument, an alias body, or a type
// parameter's bound. A value's mutability belongs to the binding that owns it, so `mut`
// appears in a type only as part of a mutable borrow `&mut T`. Ann is the rejected
// annotation, and the error blames its `mut` keyword.
type OwnedMutTypeError struct {
	Ann *ast.MutableTypeAnn
}

// SharedAwaitIntoMutError fires when a `mut` binding takes the value a promise held in a place
// settles to, as `val mut r = await p` does. Awaiting `p` again yields the same value, so the
// binding would not be its only owner. Await is the `await` expression, which carries the
// blame span, and Source is the promise's source text.
type SharedAwaitIntoMutError struct {
	Await  *ast.AwaitExpr
	Source string
}

// ImmutableBindingError fires on a write, a `&mut` borrow, or a `&mut self` call through a
// place rooted at a binding that cannot mutate the value it owns. A place is a binding or a
// field path rooted at one, such as `p` or `p.a.b`. Name is the root binding's name and Decl
// its declaration, related as "declared here". Site is the operation, which carries the
// blame span. Fix is the declaration the message tells the user to write, such as
// `val mut p`. Unmovable marks a parameter written `mut` whose type a call does not move its
// argument into, such as a union, so the `mut` has no effect.
type ImmutableBindingError struct {
	Name      string
	Decl      ast.Node
	Site      ast.Node
	Fix       string
	Unmovable bool
	// Foreign marks a value a standard library package declares, such as `console` after
	// `import "std:console"`. The message names no fix for it.
	Foreign bool
}

// ReadonlyFieldError fires on an assignment such as `obj.f = …` or `obj[k] = …` whose
// target is declared `readonly`. Field is the member name, or the bracketed key type
// for an element write. site is the assignment target, which carries the blame span.
type ReadonlyFieldError struct {
	Field string
	site  ast.Node
}

// UnionFieldWriteError fires on an assignment such as `u.kind = "b"` or `u["kind"] = "b"`
// whose receiver is a union of members that each declare the field, when the written value
// does not fit the field in some member. The write could leave the value matching none of
// the union's members. The way to write the field is to narrow the receiver with a `match`
// and write through the narrowed binding.
//
// Its fields are:
//
//   - Receiver and Target, the receiver and the assignment target as written;
//   - Field, the written field;
//   - Source, the written value's type;
//   - Member and FieldType, the first member in declaration order whose field type rejects
//     Source, and that field's type.
type UnionFieldWriteError struct {
	Receiver  ast.Node
	Target    ast.Node
	Field     string
	Source    soltype.Type
	Member    soltype.Type
	FieldType soltype.Type
}

// ReadonlyFieldSubtypeError fires when a readonly source field flows into a
// non-readonly target field. A `&mut {readonly a: T}` cannot fill a `&mut {a: T}`
// target, since a holder of the target could write the field. An owned
// `{readonly a: T}` cannot fill an owned `{a: T}` destination either, since the
// value could move on into a `val mut` binding that writes the field. The check sits
// in the ObjectType <: ObjectType arm under the mut-context flag, the contravariant
// write view of a mutable borrow. reportReadonlyIntoWritable reaches it for an owned
// destination. The error blames the site that flows the value out, such as a call
// argument, an initializer, or a return. A direct write to a declared readonly field
// reports ReadonlyFieldError instead.
type ReadonlyFieldSubtypeError struct {
	Field string
	site  ast.Node
}

// ClassIntoExactObjectError fires when a class instance flows into an exact
// structural object target — `val foo: {x: number, y: number} = Point(1, 2)`. A
// non-final class may have subclasses that add members, so an instance carries an
// open tail of unknown properties an exact target cannot tolerate. A final class is
// exact instead, so it projects an exact body and is checked structurally rather than
// rejected here (exact-types §2.6). Holds the class instance and the object target.
type ClassIntoExactObjectError struct {
	Sub   *soltype.ClassType
	Super *soltype.ObjectType
	prov  NodeResolver
	site  ast.Node
}

// StructuralIntoClassError fires when a structural object flows into a class-typed
// target — `self.item = {x: 0}` where `item` is typed by a class. Nominal identity is
// declared, not structural, so an object literal that happens to carry a class's
// fields is still not that class. Holds the object source and the class target.
type StructuralIntoClassError struct {
	Sub   *soltype.ObjectType
	Super *soltype.ClassType
	prov  NodeResolver
	site  ast.Node
}

// NonClassSuperError fires when a name in an `extends` or `implements` clause resolves
// to a binding that is not a class — a type parameter, say. Only a class can be
// extended or implemented, so the edge is rejected rather than silently dropped. An
// unbound super name stays silent until M7's general TypeRef resolution reports the
// undefined name centrally. Ref carries the blame span and Name the rendered reference.
type NonClassSuperError struct {
	Ref  *ast.TypeRefTypeAnn
	Name string
}

// ImplementsClassError fires when a class that is not `declare` names a class in its
// `implements` clause. A class instance is not assignable to an unrelated class, so the
// clause would promise a subtype relation the checker never grants. Ref carries the blame
// span and Name the rendered reference.
type ImplementsClassError struct {
	Ref  *ast.TypeRefTypeAnn
	Name string
}

// CannotExtendFinalClassError fires when an `extends` clause names a final class. A
// final class has no subclasses (exact-types §2.6), so it cannot be a superclass. Ref
// carries the blame span and Name the rendered reference.
type CannotExtendFinalClassError struct {
	Ref  *ast.TypeRefTypeAnn
	Name string
}

// VarianceMismatchError fires when a type parameter's declared `in`/`out`/`in out`
// modifier disagrees with the variance inferred from the class body — a parameter
// written `out` (covariant) that the body actually uses contravariantly. A written
// modifier is checked against the inferred variance rather than trusted, so a mismatch
// is rejected rather than silently overriding it. Name is the parameter, Declared the
// modifier's variance, Inferred the variance measured from the body, and Class the blame
// node.
//
// LowerBounded is the form the message suggests for an `out` parameter that a method with
// an immutable receiver takes as a value parameter. For `accept(&self, x: T)` it is
// `accept<B>(&self, x: B) where T: B`, which moves `T` to an output position. It is empty
// when no such method takes the parameter, and the message then carries no hint.
type VarianceMismatchError struct {
	Name         string
	Declared     Variance
	Inferred     Variance
	Class        ast.Node
	LowerBounded string
}

// TypeParamNotProducibleError fires when a body-carrying generic function declares a type
// parameter in an output position but its body forces that parameter to a concrete lower
// bound. For `fn make<T>(x: number) -> T { return x }` the body returns `x: number` as
// `T`, recording `number` as a lower bound of `T`'s var. The caller chooses `T`, so a
// signature that hands back an arbitrary `T` while the body only ever produces `number`
// over-promises. A genuinely parametric body such as `fn id<T>(x: T) -> T { return x }`
// records no concrete lower bound on `T`, so it is not flagged. Name is the parameter,
// Floor the concrete type the body forces, and Node the blame span.
type TypeParamNotProducibleError struct {
	Name  string
	Floor soltype.Type
	Node  ast.Node
}

// IncompatibleOverrideError fires when a class redeclares a member its superclass chain
// already declares, at a type an instance of the class cannot stand in for. The nominal
// subtype rule decides `Dog <: Animal` on the declared `extends` edge alone, so a subclass
// that gives an inherited field an unrelated type would otherwise contradict its own edge.
// Given `class Animal { pos: {x: number} }` and `class Dog extends Animal { pos: {x:
// number, y: number} }`, reading `pos` off a `Dog` through an `Animal`-typed binding hands
// out a `{x: number, y: number}` typed as `{x: number}`.
//
// Member is the member's name, Class the subclass that redeclares it, and SuperClass the
// ancestor that declares the member being overridden. SubType and SuperType are the two
// types the override rule compared, subclass first. Position says which of a member's types
// those are. It is "type" for the value the member carries and "throws type" for what
// reaching the member may raise. Node is the redeclaring member's source.
// ConflictingImplementedMemberError fires when two interfaces in a class's `implements`
// clause declare a member under one name differently, and the class neither declares nor
// inherits that name. Only a `declare` class takes members from its `implements` clause,
// so only one reaches this. FirstMember and SecondMember hold each interface's members
// under the name, as an object type.
type ConflictingImplementedMemberError struct {
	Class        string
	Member       string
	First        string
	FirstMember  soltype.Type
	Second       string
	SecondMember soltype.Type
	Node         ast.Node
}

// ClassDoesNotImplementInterfaceError fires when a class does not provide a member an entry
// of its `implements` clause declares, or provides it in a form the entry does not accept.
// Class is the class, Interface the entry as written, and Member the member's name. Reason is
// "missing" for an absent member and otherwise says how the class's member disagrees. Node is
// the clause entry.
type ClassDoesNotImplementInterfaceError struct {
	Class     string
	Interface string
	Member    string
	Reason    string
	Node      ast.Node
}

type IncompatibleOverrideError struct {
	Member     string
	Class      string
	SuperClass string
	Position   string
	SubType    soltype.Type
	SuperType  soltype.Type
	Node       ast.Node
}

// OverrideFormMismatchError fires when a class redeclares an inherited member in a form the
// inherited one does not admit. No subtype obligation covers any of these, so each is
// rejected by naming the two forms:
//
//   - the two members are different kinds, such as a method where the superclass declares a
//     field;
//   - an inherited writable field is redeclared `readonly`, while the superclass view still
//     writes through it;
//   - an inherited required field is redeclared optional, while the superclass view still
//     reads it as present;
//   - an inherited member callable through a `&self` is redeclared with a `&mut self`
//     receiver, which an immutable superclass reference cannot reach.
//
// Member is the member's name, Class the subclass, SuperClass the ancestor that declares the
// member being overridden, and Form and SuperForm the two forms as the message spells them.
// Node is the redeclaring member's source.
type OverrideFormMismatchError struct {
	Member     string
	Class      string
	SuperClass string
	Form       string
	SuperForm  string
	Node       ast.Node
}

func (*CannotConstrainError) isSolverError()         {}
func (*OwnedMutTypeError) isSolverError()            {}
func (*ImmutableBindingError) isSolverError()        {}
func (*SharedAwaitIntoMutError) isSolverError()      {}
func (*ReadonlyFieldError) isSolverError()           {}
func (*UnionFieldWriteError) isSolverError()         {}
func (*ReadonlyFieldSubtypeError) isSolverError()    {}
func (*RaisingGetterPropertyError) isSolverError()   {}
func (*FuncArityMismatchError) isSolverError()       {}
func (*TupleLengthMismatchError) isSolverError()     {}
func (*SpreadNotTupleError) isSolverError()          {}
func (*SpreadOperandNotListError) isSolverError()    {}
func (*InexactTupleSpreadError) isSolverError()      {}
func (*SpreadNotObjectError) isSolverError()         {}
func (*MissingPropertyError) isSolverError()         {}
func (*InexactIntoExactError) isSolverError()        {}
func (*InexactTupleIntoExactError) isSolverError()   {}
func (*ExtraPropertyError) isSolverError()           {}
func (*ExtraElementError) isSolverError()            {}
func (*OptionalPropertyError) isSolverError()        {}
func (*UnknownObjectKeyError) isSolverError()        {}
func (*TupleIndexOutOfRangeError) isSolverError()    {}
func (*TemplateLitTooComplexError) isSolverError()   {}
func (*RequiredUncountableKeysError) isSolverError() {}
func (*IndexSignatureKeyError) isSolverError()       {}
func (*NoIndexSignatureError) isSolverError()        {}
func (*ExactNonFinalClassError) isSolverError()      {}
func (*MutabilityMismatchError) isSolverError()      {}
func (*BorrowEscapeError) isSolverError()            {}
func (*ClassIntoExactObjectError) isSolverError()    {}
func (*StructuralIntoClassError) isSolverError()     {}
func (*NonClassSuperError) isSolverError()           {}
func (*ImplementsClassError) isSolverError()         {}
func (*CannotExtendFinalClassError) isSolverError()  {}
func (*VarianceMismatchError) isSolverError()        {}
func (*TypeParamNotProducibleError) isSolverError()  {}
func (*IncompatibleOverrideError) isSolverError()    {}
func (*OverrideFormMismatchError) isSolverError()    {}

func (*ConflictingImplementedMemberError) isSolverError()   {}
func (*ClassDoesNotImplementInterfaceError) isSolverError() {}

// --- Per-operand blame (§3.5): each constraint kind follows its operands through
// Prov on demand, falling back to its own site (where it keeps one) ---

func (e *CannotConstrainError) Span() ast.Span {
	span := spanOf(e.prov, e.Sub, e.site)
	if e.unionMismatch == nil {
		return span
	}
	// A union mismatch names one property of the object, so the property's value is blamed
	// when it has a node inside the site.
	inner := ast.Span{}
	if len(e.unionMismatch.causes) == 0 {
		if e.unionMismatch.got != nil {
			inner = spanOf(e.prov, e.unionMismatch.got, e.site)
		}
	} else if cause, ok := e.unionMismatch.causes[0].(*CannotConstrainError); ok && len(e.unionMismatch.causes) == 1 {
		inner = cause.Span()
	}
	if inner != (ast.Span{}) && span.ContainsSpan(inner) {
		return inner
	}
	return span
}
func (e *CannotConstrainError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *FuncArityMismatchError) Span() ast.Span {
	// super call-shape → the CallExpr; degrade → the callee function; else the site.
	return spanOfFirst(e.prov, e.site, e.Super, e.Sub)
}
func (e *FuncArityMismatchError) Related() []ast.Span { return relatedOf(e.prov, e.Sub) } // the fn

func (e *TupleLengthMismatchError) Span() ast.Span {
	// sub tuple literal → degrade to the other tuple → else the site.
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *TupleLengthMismatchError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *MissingPropertyError) Span() ast.Span {
	// The property's inner var → the .foo prop ident; degrade to the receiver;
	// else the site. The property-var arm is the only one reachable from member
	// access (which always records it); the receiver/site arms cover the concrete
	// object <: object case where the property type may be unrecorded.
	ops := make([]soltype.Type, 0, 3)
	if p, ok := e.Super.Prop(e.Name); ok {
		ops = append(ops, p.Type)
	}
	ops = append(ops, e.receivers()...)
	return spanOfFirst(e.prov, e.site, ops...)
}
func (e *MissingPropertyError) Related() []ast.Span { return relatedOf(e.prov, e.receivers()...) }

// receivers returns the types that stand for the receiver, most specific first.
func (e *MissingPropertyError) receivers() []soltype.Type {
	if e.Primitive != nil {
		return []soltype.Type{e.Primitive, e.Sub}
	}
	return []soltype.Type{e.Sub}
}

func (e *InexactTupleIntoExactError) Span() ast.Span {
	return spanOf(e.prov, e.Sub, e.site)
}
func (e *InexactTupleIntoExactError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *InexactIntoExactError) Span() ast.Span {
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *InexactIntoExactError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *ExtraPropertyError) Span() ast.Span {
	// The extra property lives on the sub (source); blame it, degrade to the super
	// (target), else the site.
	ops := make([]soltype.Type, 0, 2)
	if p, ok := e.Sub.Prop(e.Name); ok {
		ops = append(ops, p.Type)
	}
	ops = append(ops, e.Sub)
	return spanOfFirst(e.prov, e.site, ops...)
}
func (e *ExtraPropertyError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *ExtraElementError) Span() ast.Span {
	// The excess element lives on the sub (source) at Index; blame it, degrade to
	// the super (target), else the site.
	ops := make([]soltype.Type, 0, 2)
	if e.Index >= 0 && e.Index < len(e.Sub.Elems) {
		ops = append(ops, e.Sub.Elems[e.Index])
	}
	return spanOfFirst(e.prov, e.site, ops...)
}
func (e *ExtraElementError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *OptionalPropertyError) Span() ast.Span {
	// The optional property lives on the sub (source); blame it, degrade to the super
	// (target), else the site (same shape as ExtraPropertyError).
	ops := make([]soltype.Type, 0, 2)
	if p, ok := e.Sub.Prop(e.Name); ok {
		ops = append(ops, p.Type)
	}
	ops = append(ops, e.Sub)
	return spanOfFirst(e.prov, e.site, ops...)
}
func (e *OptionalPropertyError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *UnknownObjectKeyError) Span() ast.Span {
	// The indexed object is the offending value; blame it, else the constraint site.
	return spanOf(e.prov, e.Object, e.site)
}
func (e *UnknownObjectKeyError) Related() []ast.Span { return nil }

func (e *TupleIndexOutOfRangeError) Span() ast.Span {
	// The indexed tuple is the offending value; blame it, else the constraint site.
	return spanOf(e.prov, e.Tuple, e.site)
}
func (e *TupleIndexOutOfRangeError) Related() []ast.Span { return nil }

func (e *TemplateLitTooComplexError) Span() ast.Span {
	// The template is the offending type; blame it, else the constraint site.
	return spanOf(e.prov, e.Template, e.site)
}
func (e *TemplateLitTooComplexError) Related() []ast.Span { return nil }

func (e *RequiredUncountableKeysError) Span() ast.Span {
	// The key set is what makes the mapped type uninhabited, and it is the operand the source wrote
	// a span for. Blame it, else the constraint site. The mapped member itself is not a Type, so it
	// resolves through no node of its own.
	return spanOf(e.prov, e.Mapped.Keys, e.site)
}
func (e *RequiredUncountableKeysError) Related() []ast.Span { return nil }

func (e *IndexSignatureKeyError) Span() ast.Span {
	// The indexed object is the offending value, matching UnknownObjectKeyError's blame; else the
	// constraint site.
	return spanOf(e.prov, e.Object, e.site)
}
func (e *IndexSignatureKeyError) Related() []ast.Span { return nil }

func (e *NoIndexSignatureError) Span() ast.Span {
	// The indexed object is the offending value, matching UnknownObjectKeyError's blame; else the
	// constraint site.
	return spanOf(e.prov, e.Object, e.site)
}
func (e *NoIndexSignatureError) Related() []ast.Span { return nil }

func (e *ExactNonFinalClassError) Span() ast.Span {
	// The class reference is the operand the source wrote a span for. Blame it, else the
	// constraint site.
	return spanOf(e.prov, e.Class, e.site)
}
func (e *ExactNonFinalClassError) Related() []ast.Span { return nil }

func (e *MutabilityMismatchError) Span() ast.Span {
	// The immutable source borrow is the actual value; blame it, degrade to the
	// mutable target, else the site.
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *MutabilityMismatchError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *BorrowEscapeError) Span() ast.Span {
	// The escaping borrow is the subject; blame it, degrade to the destination it escaped
	// into, else the site.
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *BorrowEscapeError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *ClassIntoExactObjectError) Span() ast.Span {
	// The class instance is the source value; blame it, degrade to the object target,
	// else the site.
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *ClassIntoExactObjectError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *StructuralIntoClassError) Span() ast.Span {
	// The object literal is the source value; blame it, degrade to the class target,
	// else the site.
	return spanOfFirst(e.prov, e.site, e.Sub, e.Super)
}
func (e *StructuralIntoClassError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }

func (e *NonClassSuperError) Span() ast.Span      { return e.Ref.Span() }
func (e *NonClassSuperError) Related() []ast.Span { return nil }

func (e *ImplementsClassError) Span() ast.Span      { return e.Ref.Span() }
func (e *ImplementsClassError) Related() []ast.Span { return nil }

func (e *CannotExtendFinalClassError) Span() ast.Span      { return e.Ref.Span() }
func (e *CannotExtendFinalClassError) Related() []ast.Span { return nil }

func (e *VarianceMismatchError) Span() ast.Span      { return e.Class.Span() }
func (e *VarianceMismatchError) Related() []ast.Span { return nil }

func (e *TypeParamNotProducibleError) Span() ast.Span      { return e.Node.Span() }
func (e *TypeParamNotProducibleError) Related() []ast.Span { return nil }

// Both override diagnostics blame the redeclaring member's source, degrading to the zero
// span when the class declares the name in a form that carries no node of its own.
func (e *ConflictingImplementedMemberError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *ConflictingImplementedMemberError) Related() []ast.Span { return nil }

func (e *ClassDoesNotImplementInterfaceError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *ClassDoesNotImplementInterfaceError) Related() []ast.Span { return nil }

func (e *IncompatibleOverrideError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *IncompatibleOverrideError) Related() []ast.Span { return nil }

func (e *OverrideFormMismatchError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *OverrideFormMismatchError) Related() []ast.Span { return nil }

// spanOf blames op's own source node when that node lies *within* the constraint
// site, and the site itself otherwise (or when op has no entry). The containment
// guard is the M2.5 fix for identifier-flow blame: for f("hi") the operand ("hi")
// is minted inside the call, so the narrower operand wins; for val a: number = x
// the operand (x's type) traces to x's *definition*, which is NOT inside the use
// site, so the use (site) wins — an ident-use error points at the use, not the
// definition (§3.8). In M3+, NodeFor chases interior Origin edges to the nearest
// AST leaf; in M2.5 it is a single lookup.
func spanOf(p NodeResolver, op soltype.Type, site ast.Node) ast.Span {
	if p != nil && site != nil {
		if n, ok := p.NodeFor(op); ok && site.Span().ContainsSpan(n.Span()) {
			return n.Span()
		}
	}
	return spanOfNode(site)
}

// spanOfFirst returns the span of the first operand that resolves through p, in
// the order given, falling back to the site's span (and finally the zero span
// when there is no site). Unlike spanOf it applies no containment guard — its
// callers' subject operands are minted *at* the constraint (a call-shape, a tuple
// literal, a member's field var), so the first resolved operand is already the
// narrowest blame. The site fallback keeps blame off the zero span when an
// operand is unrecorded (a degrade path reachable from M4).
func spanOfFirst(p NodeResolver, site ast.Node, ops ...soltype.Type) ast.Span {
	if p != nil {
		for _, op := range ops {
			n, ok := p.NodeFor(op)
			if !ok {
				continue
			}
			// A type declared in another source, such as a package's `.d.ts` file, names no
			// node of the code being checked, so the site is blamed instead.
			if site != nil && n.Span().SourceID != site.Span().SourceID {
				continue
			}
			return n.Span()
		}
	}
	return spanOfNode(site)
}

// spanOfNode returns site.Span(), or the zero span when site is nil. The zero
// span only arises for a hand-built error with no site; every error the walk
// produces carries one.
func spanOfNode(site ast.Node) ast.Span {
	if site != nil {
		return site.Span()
	}
	return ast.Span{}
}

// relatedOf resolves each operand that has an entry to a related span and drops
// the ones that don't (no fallback — a missing related node is simply omitted),
// deduped by span (§3.6).
func relatedOf(p NodeResolver, ops ...soltype.Type) []ast.Span {
	if p == nil {
		return nil
	}
	var spans []ast.Span
	for _, op := range ops {
		if n, ok := p.NodeFor(op); ok {
			spans = appendUnique(spans, n.Span())
		}
	}
	return spans
}

// appendUnique appends s unless an equal span is already present. ast.Span is a
// plain comparable value (Start/End Location of ints + SourceID), so == suffices.
func appendUnique(spans []ast.Span, s ast.Span) []ast.Span {
	for _, e := range spans {
		if e == s {
			return spans
		}
	}
	return append(spans, s)
}

// --- M2 bridge errors (born in the walk with the offending ast.Node in hand,
// so they self-blame: Span() is the node's own span, no post-hoc stamping) ---

// UnknownIdentifierError fires when a value-position identifier resolves to no
// binding in the scope chain.
type UnknownIdentifierError struct {
	Ident *ast.IdentExpr
}

// NamespaceUsedAsValueError fires when a path expression resolves to a namespace
// in value position. Namespaces are a separate binding sort and never flow as
// values. M4 moves the rejection off inferIdent to the value-position consumer
// (demandValue): a namespace is legal in the object position of a member/index
// chain, so this fires for both a bare `f(Foo)` and a partial chain `f(A.B)` where
// the chain stops at a namespace. Node is the offending path expression (the blame
// span); NS is the namespace it resolved to.
type NamespaceUsedAsValueError struct {
	Node ast.Expr
	NS   *Namespace
}

// UnknownNamespaceMemberError fires when a namespace member access (Foo.bar or the
// constant-keyed Foo["bar"]) names a member the namespace does not declare —
// neither a value nor a nested namespace. Node is the blame span's node. It is the
// member or index expression, or the `typeof Foo.bar` annotation that names the
// member. NS is the namespace, and Name is the absent member.
type UnknownNamespaceMemberError struct {
	Node ast.Node
	NS   *Namespace
	Name string
}

// DynamicNamespaceIndexError fires when a namespace is indexed by a non-constant
// key (Foo[k]). A namespace member is resolved statically, so an index into one
// must be a constant string literal — Foo["bar"], the bracket form of Foo.bar.
// Index is the offending index expression (the blame span); NS is the namespace.
type DynamicNamespaceIndexError struct {
	Index ast.Expr
	NS    *Namespace
}

// InvalidObjectKeyError fires when a computed key `[k]` in an object literal has a type
// that cannot key a property. A property key is a string, a number, or a symbol, so a
// key such as `true` or `{}` names no property. `Key` is the offending key expression,
// which carries the blame span, and `KeyType` is its type.
type InvalidObjectKeyError struct {
	Key     ast.Expr
	KeyType soltype.Type
}

// UniqueSymbolPositionError fires when a `unique symbol` type is written where it cannot
// name one symbol. A `unique symbol` annotation creates a symbol, so it is allowed only on
// a declaration that cannot be reassigned: a `val` declaration, a `static readonly` class
// field, and a `readonly` property of an interface or object type. `Ann` is the
// annotation, which carries the blame span, and `Position` says which rule it broke.
type UniqueSymbolPositionError struct {
	Ann      ast.TypeAnn
	Position uniqueSymbolPosition
}

// uniqueSymbolPosition names the declaration a `unique symbol` annotation types, which
// decides whether the annotation is allowed there.
type uniqueSymbolPosition int

const (
	// uniqueSymbolAllowed is a `val` declaration, a `static readonly` class field, or a
	// `readonly` property of an interface or object type.
	uniqueSymbolAllowed uniqueSymbolPosition = iota
	// uniqueSymbolOnVar is a `var` declaration, which may later hold a different symbol.
	uniqueSymbolOnVar
	// uniqueSymbolOnField is a class field that is not both `static` and `readonly`.
	uniqueSymbolOnField
	// uniqueSymbolOnProperty is a property of an interface or object type that is not
	// `readonly`.
	uniqueSymbolOnProperty
	// uniqueSymbolElsewhere is any other position, such as a parameter, a return type, or
	// a type alias.
	uniqueSymbolElsewhere
)

// InvalidTypeKeyError fires when a computed key `[k]` in an object type annotation names
// no single member. Such a key must have the type of one string literal, one number
// literal, or one unique symbol, so `{[k]: number}` with `k: string` is rejected rather
// than read as an index signature. `Key` is the offending key expression, which carries
// the blame span. `KeyType` is its type, and nil when the key's type is not known.
type InvalidTypeKeyError struct {
	Key     ast.Expr
	KeyType soltype.Type
}

// UnsupportedNodeError is the M2-subset guard: an AST node whose KIND is outside
// the M2 walk's coverage (kind = astKind(Node)). Unlike BodyDeclNotAllowedError
// this is a temporary scope gate, not a permanent language rule — later milestones
// widen coverage and remove arms. The "the node is fine, a FEATURE of it isn't"
// case (e.g. optional chaining on a supported MemberExpr) is UnsupportedFeatureError.
type UnsupportedNodeError struct {
	Node ast.Node
}

// ExprWithoutTypeError fires when inferring Expr produced no type. Every arm of the
// expression walk returns a type, so this marks a checker bug rather than a fault in the
// program. The expression then takes the ErrorType sentinel as its type.
type ExprWithoutTypeError struct {
	Expr ast.Expr
}

// UnsupportedFeatureError is the sibling of UnsupportedNodeError for the case
// where the node kind IS supported but a feature of it is not — e.g. a generic
// function (the FuncExpr is fine, type params are M3) or a borrow of an optional
// chain (the UnaryExpr is fine, &a?.b is not). The node carries the blame span; Feature
// names what is unsupported (not derivable from astKind, which would name the
// supported parent).
type UnsupportedFeatureError struct {
	Node    ast.Node
	Feature string
}

// OptionalChainAssignmentError fires when an assignment's target holds an optional link,
// as in `o?.a = 6` or `a?.b.c = 5`. JavaScript rejects such a target, since the chain may
// short-circuit and leave no place to write. Target is the whole left-hand side.
type OptionalChainAssignmentError struct {
	Target ast.Expr
}

// RegexTypeError fires when a regex annotation cannot be a type. Reason completes the
// sentence the message starts with the annotation, such as "uses lookahead, which RE2 does
// not support".
type RegexTypeError struct {
	Ann    *ast.LitTypeAnn
	Source string
	Reason string
}

// RaisingGetterPropertyError fires when a getter that can raise fills a property
// requirement, as `val o: {x: number, ...} = c` does when `c`'s getter `x` declares
// `throws string`. A read through the property has no place to record the raise, so the
// getter cannot stand in for it. Throws is what the getter can raise and Prop the property's
// type.
type RaisingGetterPropertyError struct {
	Name   string
	Throws soltype.Type
	Prop   soltype.Type
	site   ast.Node
}

// BodyDeclNotAllowedError fires when a statement-level declaration in a function
// body is anything other than a VarDecl. This is a permanent language rule
// (§3.2), not the temporary subset gate above: body decls are VarDecl-only.
type BodyDeclNotAllowedError struct {
	Decl ast.Decl
}

// MissingInitializerError fires when a `val`/`var` declaration has no
// initializer. M2 has no way to bind such a name yet — annotation-only binding
// needs TypeAnn→soltype resolution that lands in a later PR — so this is its own
// kind rather than a generic UnsupportedNodeError: it marks an annotation-driven
// binding the walk can't infer, not an AST node shape outside the subset.
type MissingInitializerError struct {
	Decl *ast.VarDecl
}

// DuplicateDeclarationError fires when a top-level `val`/`var` rebinds a name
// already declared in the module scope. Unlike a function (whose repeated
// top-level declarations are overloads, supported from PR-3), a variable may be
// declared only once per scope; the first binding is kept.
//
// Decl is the rejected redeclaration (the blame span); Previous is the kept first
// declaration, surfaced via Related() as "previously declared here". Name is the
// resolved binding-key name — retained alongside the nodes because it may be a
// qualified key name distinct from the decl's local identifier, and the message
// wants the canonical name (§3.4 caveat).
type DuplicateDeclarationError struct {
	Decl, Previous ast.Decl
	Name           string
}

// NoMatchingOverloadError fires when a call to an overloaded name (PR6) matches
// none of the overload set's arms — every candidate either disagreed on arity or
// failed to accept the supplied argument types. It replaces M2's interim
// OverloadNotSupportedError (overloading is now real).
//
// It is a BRIDGE error: born in resolveOverload with the *ast.CallExpr in hand, so
// it self-blames (Span() is the call) and relates the callee expression. Candidates
// holds the overload arms (declaration order) so the message can list the
// signatures that were tried.
type NoMatchingOverloadError struct {
	Call       *ast.CallExpr
	Candidates []TypeScheme
}

// UnannotatedRecursiveOverloadError fires when an overloaded function participates in
// a mutually-recursive group without annotating the parameters of every arm.
//
// An overload set reaches the fixed point as one intersection of arrows, and the
// arrow-decomposition rule tells its arms apart by which inputs each accepts. Ground
// domains are what make that separation possible; leave them to inference and every arm
// widens to the same `unknown` parameter, which says nothing and reports again as a set
// of indistinguishable arms. Return types carry no such requirement — the fixed point
// infers those through the same decomposition. Self-recursion is not gated, since a
// call there resolves against the arm it selects rather than against a fixed point over
// the whole group.
//
// The binding degrades to its first arm so a later reference still resolves.
//
// It is a BRIDGE error: born in checkOverloadAnnotations with the offending arm's
// declaration in hand, so it self-blames (Span() is the first arm with an un-annotated
// parameter). Name is the overloaded binding's name for the message.
type UnannotatedRecursiveOverloadError struct {
	Decl ast.Decl
	Name string
}

// DuplicateOverloadError fires when two arms of an overload set (PR6) are
// indistinguishable for dispatch: they share an arity and have pointwise-equal
// parameter types, so no call could ever select one over the other. An overload set
// compiles to a single runtime function that dispatches on argument types, so two
// arms accepting exactly the same arguments cannot be told apart at codegen.
//
// It is a BRIDGE error: born in the overload-set builder (module.go) with the
// colliding arms in hand, so it self-blames the duplicate (later) arm and relates the
// earlier arm it collides with. Name is the overloaded binding's name for the message.
type DuplicateOverloadError struct {
	Decl, Previous ast.Decl
	Name           string
}

// ScriptOverloadWithBodyError fires when a script's top level declares one function name
// twice and either declaration has a body. A script binds a `fn` with a body the way it
// binds `val f = fn …`, so a second declaration of the name rebinds it instead of joining
// the first as an overload arm. Decl is the later declaration and Previous the earlier one.
type ScriptOverloadWithBodyError struct {
	Decl, Previous *ast.FuncDecl
}

// TooManyArgsError fires when a DIRECT call supplies more arguments than the
// (concrete) callee declares — the #677 §4.2.3 extra-arg lint, which rejects
// too-many for exact AND inexact callees alike (an inexact function tolerates
// extras only as a callback, not at a visible call site). It is the uniform
// too-many message; the surviving FuncArityMismatchError covers "too few /
// required" and the callback-subtyping accept-set failures.
//
// It is a BRIDGE error: born in inferCall with the *ast.CallExpr in hand, so it
// self-blames (Span() is the call's own span) and relates the callee expression —
// no Prov stamping. Fn is the resolved callee FuncType, retained so the message can
// report the declared parameter count.
type TooManyArgsError struct {
	Call *ast.CallExpr
	Fn   *soltype.FuncType
}

// NotEnoughArgsError fires when a DIRECT call supplies fewer arguments than the
// (concrete) callee REQUIRES — the symmetric twin of TooManyArgsError. `required`
// is the count of non-trailing-optional params (requiredCount), so an optional
// trailing param may be omitted without tripping it. Like TooManyArgsError it is a
// call-site lint over a concrete callee; a deferred (var) callee's too-few still
// surfaces from the accept-set gate as FuncArityMismatchError.
//
// It is a BRIDGE error: born in inferCall with the *ast.CallExpr in hand, so it
// self-blames (Span() is the call) and relates the callee expression. Fn is the
// resolved callee FuncType, retained so the message can report the required count.
type NotEnoughArgsError struct {
	Call *ast.CallExpr
	Fn   *soltype.FuncType
}

// AwaitOutsideAsyncError fires when an `await` expression appears outside the
// body of an `async fn` (the walk's rule, not the type rule — per M3's plan,
// "Awaiting outside an `async` function is rejected by the AST walk, not by the
// type rule"). The argument is still walked (so any errors inside it surface),
// but the await contributes a `never` placeholder so callers don't cascade.
//
// EnclosingFn is the (non-async) function the await sits in, when there is one —
// the function the user would mark `async` to fix the error, surfaced via
// Related(). It is nil when the await is at module top-level (no enclosing fn).
type AwaitOutsideAsyncError struct {
	Await       *ast.AwaitExpr
	EnclosingFn ast.Node
}

// YieldOutsideGenError fires when a `yield` or `yield from` expression appears
// outside the body of a `gen fn`. Like AwaitOutsideAsyncError it is a WALK
// rejection, not a type-rule failure: the operand is still walked so its own
// errors surface, and the yield contributes the error placeholder so callers
// don't cascade. A closure inside a generator body is rejected too, since the
// closure itself is not a generator.
//
// EnclosingFn is the non-generator function the yield sits in, when there is
// one — the function the user would mark `gen` to fix the error, surfaced via
// Related(). It is nil when the yield is at module top-level.
type YieldOutsideGenError struct {
	Yield       *ast.YieldExpr
	EnclosingFn ast.Node
}

// GenReturnNotGeneratorError fires when a `gen fn` declares a return annotation
// that is not the matching Generator form. A generator function's external type
// is always `Generator<Y, R, N>` — `AsyncGenerator<Y, R, N>` when the function
// is also async — so the annotation NAMES that generator; a bare type
// (`gen fn () -> number`) and a generator of the wrong async-ness are both
// rejected. Async records the signature's async-ness so the message names the
// form to write.
//
// Like AsyncReturnNotPromiseError it is a WALK rejection: born in inferFunc
// (resolveGenSinks) with the annotation and function nodes in hand, so it
// self-blames from the annotation's span and relates the function via Related().
type GenReturnNotGeneratorError struct {
	Return ast.TypeAnn // the offending return annotation
	Fn     ast.Node    // the enclosing gen function, surfaced via Related()
	Async  bool        // the signature's async-ness, selecting the expected form
}

// ReturnOutsideFunctionError fires when a `return` statement is reached outside
// any function body — e.g. inside an `if` that is part of a top-level `val`
// initializer. Symmetric to AwaitOutsideAsyncError: the walk rejects it rather
// than silently dropping the return point (a return collected against no enclosing
// function would otherwise vanish).
type ReturnOutsideFunctionError struct {
	Return *ast.ReturnStmt
}

// ForAwaitOutsideAsyncError fires when a `for await (x in xs)` loop appears
// outside the body of an `async fn`. Like AwaitOutsideAsyncError it is a WALK
// rejection, not a type-rule failure: the iterable and body are still walked so
// their own errors surface. EnclosingFn is the non-async function the loop sits
// in, surfaced via Related() as the function to mark `async`; it is nil at module
// top-level where there is no enclosing function.
type ForAwaitOutsideAsyncError struct {
	Loop        *ast.ForInStmt
	EnclosingFn ast.Node
}

// NotIterableError fires when the operand of `for (x in xs)` or `yield from xs` is not
// iterable. Await marks the `for await` form, whose message names the async protocol.
//
// An operand is iterable when the walk can read an element off it. A tuple and a
// generator answer by rules of their own, and everything else answers by declaring
// `[Symbol.iterator]`, or `[Symbol.asyncIterator]` for a `for await`. Each of
// syncElemType, asyncElemType, and delegateElemType states its own rule.
type NotIterableError struct {
	Iterable ast.Expr
	Type     soltype.Type
	Await    bool
}

// AsyncReturnNotPromiseError fires when an `async fn` declares a return annotation
// that is not a `Promise<…>`. An async function's external type is always
// `Promise<T>`, so the annotation NAMES that Promise; a bare type
// (`async fn () -> number`) is rejected — write `-> Promise<number>`, or
// `-> Promise<_>` to let the checker infer the inner from the body.
//
// Like AwaitOutsideAsyncError it is a WALK rejection, not a type-rule failure:
// born in inferFunc with the annotation and function nodes in hand,
// so it self-blames from the annotation's span and relates the function via
// Related() (the signature the user would fix).
type AsyncReturnNotPromiseError struct {
	Return ast.TypeAnn // the offending (non-Promise) return annotation
	Fn     ast.Node    // the enclosing async function, surfaced via Related()
}

// AsyncThrowsClauseError fires when an `async fn` writes a `throws` clause. An async
// function cannot raise — its body's throws are absorbed by the promise it returns —
// so the rejection type is declared in the return annotation, `-> Promise<V, E>`,
// and the clause form belongs to sync functions. Recovery ignores the clause: the
// rejection is still read from the annotation or inferred from the body, so one
// diagnostic covers the fault.
//
// Like AsyncReturnNotPromiseError it is a WALK rejection: born in inferFunc with the
// clause and function nodes in hand, so it self-blames from the clause's span and
// relates the function via Related() (the signature the user would fix).
type AsyncThrowsClauseError struct {
	Throws ast.TypeAnn // the clause's annotation (blame span)
	Fn     ast.Node    // the enclosing async function, surfaced via Related()
}

// InvalidAssignmentTargetError fires when the left-hand side of an assignment
// (`a = expr`) is not an assignable place. M3's only assignable target is an
// IdentExpr resolving to a `var` binding; a literal, call, or any other non-place
// target is rejected here. A member or index target such as `obj.x = …` is instead
// reported as an UnsupportedFeatureError: it is a valid place whose type rule needs
// object/array types (M4), not a fundamentally invalid target.
//
// It is a BRIDGE error: born in inferAssign with the offending target node in hand,
// so it self-blames (Span() is the target's own span); it carries no related node.
type InvalidAssignmentTargetError struct {
	Target ast.Expr // the non-place assignment target (blame span)
}

// CannotAssignToImmutableError fires when a reassignment (`a = expr`) targets a
// binding that is not a `var` — a `val`, a function, a parameter, or a prelude
// binding. The binding-level mutability gate (PR8); `mut`-field / alias / lifetime
// mutability is M4.
//
// It is a BRIDGE error: born in inferAssign with the assignment node in hand, so
// it self-blames the whole assignment (Span()). Decl is the introducing
// declaration — surfaced via Related() as the "declared immutable here" span,
// resolved for a `val`/`fn` decl AND for a parameter (its pattern) — or nil for a
// prelude binding that carries no source node. Name is the target identifier, for
// the message.
type CannotAssignToImmutableError struct {
	Assign *ast.BinaryExpr // the assignment (blame span)
	Name   string          // the target binding's name
	Decl   ast.Node        // the introducing decl, related; nil for prelude bindings
}

// NonExhaustiveMatchError fires when a conditional form does not cover every value its
// scrutinee can take, so a value could fall through every arm. The coverage decision reads
// the scrutinee's union structure and its structural exactness. An exact object or tuple
// scrutinee is covered by a branch matching its shape, and an exact union by a branch per
// member. An inexact scrutinee carries an open tail of unknown values, so it requires a
// catch-all arm, which is an unguarded wildcard `_` or identifier pattern.
//
// It carries the origin of the split whose arms leave the value uncovered. The origin names
// the surface construct the message speaks about and the node it blames, so the wording
// follows the form the user wrote rather than assuming a `match`. The error self-blames that
// whole construct through Span and carries no related node.
//
// The three lists below hold the witnesses: the types the construct leaves uncovered, grouped
// by the edit that would cover each one. NeedsCatchAll is a fourth thing the message can ask
// for, independent of them. A scrutinee can leave named members uncovered, carry an open tail
// of unknown values, or both.
type NonExhaustiveMatchError struct {
	Origin ucs.Origin
	// Unmatched holds the values no arm's pattern names.
	Unmatched []soltype.Type
	// Guarded holds the values named only by arms whose guard can fail. Such an arm covers
	// nothing on its own, since a false condition falls through to the arms below it.
	Guarded []soltype.Type
	// Refutable holds the values named only by arms nesting a sub-pattern that can fail. The
	// `Color.RGB(0, g, b)` of a `match` over `Color` names the variant but matches only when
	// the first field is 0.
	Refutable []soltype.Type
	// OpenTail is the scrutinee a catch-all arm would cover, set for an inexact union, object,
	// or tuple, and for an infinite carrier such as a bare `number`, `string`, or `unknown`.
	// An inexact union sets it alongside its uncovered members, since covering every member
	// still leaves the tail.
	OpenTail soltype.Type
}

// UnreachableMatchArmError fires when a `match` arm can never run, because an arm above it
// already matches every value the scrutinee can take. An unguarded wildcard `_` or
// identifier pattern is such an arm. A guarded one is not, since its condition can be
// false, so the arms below it stay reachable.
//
// The arm is still type-checked. Dead code is code the user can get wrong, and reporting
// only its position would leave a fault inside it to surface later, when the arm above it
// is deleted.
//
// It blames the unreachable arm and carries the covering arm as its related span, so an
// IDE can show both ends of the overlap. Covering is nil when nothing above the arm ran,
// which leaves the error with no related span rather than a wrong one.
//
// Each span runs from the arm's pattern to the end of its body. An ast.MatchCase's own
// span starts where the arm before it ended, so underlining it would reach back onto the
// previous line.
type UnreachableMatchArmError struct {
	Arm      *ast.MatchCase
	Covering *ast.MatchCase
}

// CoveredMatchArmError fires when a `match` arm can never run because the arms above it
// together already cover every value the scrutinee can take. The trailing `_` of
// `match foo { a: string => …, b: number => …, _ => … }` over a `string | number` is such
// an arm. UnreachableMatchArmError reports the case where one catch-all arm covers it alone.
//
// The arm is still type-checked, for the reason UnreachableMatchArmError gives. A `catch`
// arm never draws this error, since a value no signature named can still reach it.
type CoveredMatchArmError struct {
	Arm *ast.MatchCase
}

// MissingCatchArmError fires when a `try` carries no catch arms. The arms are what catch
// an exception, so a `try` without them changes nothing about the block it wraps. Either
// resolution is fine. Dropping the `try` keeps the block saying what it already says, and
// adding an arm makes the `try` do something.
//
// An omitted `catch` and a written-but-empty `catch { }` both land here, since
// `ast.TryCatchExpr` records only the arms and both leave that slice empty. One message
// covers them, because both ways out apply whichever form was written.
//
// It is a bridge error born in `inferTryCatch` with the try/catch node in hand, so it
// self-blames the whole form through `Span` and carries no related node.
type MissingCatchArmError struct {
	Try *ast.TryCatchExpr
}

// UnhandledRethrowError fires when the part of a caught union the catch arms leave
// uncovered cannot reach the enclosing throws sink. `rethrowUnhandled` returns early on a
// catch-all, so this error only ever describes a `try` without one.
//
// It replaces the errors the constraint engine would raise for the same failure. An engine
// error resolves per-operand blame through Prov, and a rethrown member's Prov entry is the
// `throw` inside the try block. Blaming that `throw` would be wrong, because the `try`
// caught it. What fails is the re-raise, which happens at the try/catch, so one error
// blamed there reports the escape once at the site it escapes from.
//
// It is a bridge error born in `rethrowUnhandled` with the try/catch node in hand, so it
// self-blames the whole form through `Span` and carries no related node.
type UnhandledRethrowError struct {
	Try      *ast.TryCatchExpr
	Rethrown soltype.Type
	Sink     soltype.Type
}

// MixedOwnershipError fires when an inferred union or intersection has a borrowed
// member beside an owned one, such as `{x: number} | &{y: number}`, which has no
// single owned-or-borrowed verdict. It blames the inference join where it forms.
type MixedOwnershipError struct {
	Node ast.Node
}

func (*UnknownIdentifierError) isSolverError()              {}
func (*NamespaceUsedAsValueError) isSolverError()           {}
func (*UnknownNamespaceMemberError) isSolverError()         {}
func (*DynamicNamespaceIndexError) isSolverError()          {}
func (*InvalidObjectKeyError) isSolverError()               {}
func (*UniqueSymbolPositionError) isSolverError()           {}
func (*InvalidTypeKeyError) isSolverError()                 {}
func (*InvalidAssignmentTargetError) isSolverError()        {}
func (*CannotAssignToImmutableError) isSolverError()        {}
func (*TooManyArgsError) isSolverError()                    {}
func (*NotEnoughArgsError) isSolverError()                  {}
func (*UnsupportedNodeError) isSolverError()                {}
func (*ExprWithoutTypeError) isSolverError()                {}
func (*UnsupportedFeatureError) isSolverError()             {}
func (*OptionalChainAssignmentError) isSolverError()        {}
func (*BodyDeclNotAllowedError) isSolverError()             {}
func (*RegexTypeError) isSolverError()                      {}
func (*MissingInitializerError) isSolverError()             {}
func (*DuplicateDeclarationError) isSolverError()           {}
func (*NoMatchingOverloadError) isSolverError()             {}
func (*UnannotatedRecursiveOverloadError) isSolverError()   {}
func (*DuplicateOverloadError) isSolverError()              {}
func (*ScriptOverloadWithBodyError) isSolverError()         {}
func (*AwaitOutsideAsyncError) isSolverError()              {}
func (*ForAwaitOutsideAsyncError) isSolverError()           {}
func (*NotIterableError) isSolverError()                    {}
func (*ReturnOutsideFunctionError) isSolverError()          {}
func (*AsyncReturnNotPromiseError) isSolverError()          {}
func (*AsyncThrowsClauseError) isSolverError()              {}
func (*YieldOutsideGenError) isSolverError()                {}
func (*GenReturnNotGeneratorError) isSolverError()          {}
func (*NonExhaustiveMatchError) isSolverError()             {}
func (*UnreachableMatchArmError) isSolverError()            {}
func (*CoveredMatchArmError) isSolverError()                {}
func (*MissingCatchArmError) isSolverError()                {}
func (*UnhandledRethrowError) isSolverError()               {}
func (*MixedOwnershipError) isSolverError()                 {}
func (*MutLeafThroughSharedBorrowError) isSolverError()     {}
func (*MissingSelfReceiverError) isSolverError()            {}
func (*MethodOverloadReceiverMismatchError) isSolverError() {}
func (*DuplicateObjectMemberError) isSolverError()          {}
func (*DuplicateConstructorSignatureError) isSolverError()  {}
func (*FieldInitializerNotAllowedError) isSolverError()     {}
func (*SubclassConstructorRequiredError) isSolverError()    {}
func (*NotConstructibleError) isSolverError()               {}
func (*CallOfFunctionTopError) isSolverError()              {}
func (*CallSignatureRequiresDeclareError) isSolverError()   {}
func (*WriteOnlyPropertyError) isSolverError()              {}
func (*ReadOnlyPropertyError) isSolverError()               {}
func (*SetterArityError) isSolverError()                    {}
func (*SetterReceiverError) isSolverError()                 {}
func (*ConsumingReceiverBorrowedError) isSolverError()      {}
func (*GetterReceiverError) isSolverError()                 {}
func (*RecursiveMethodAnnotationError) isSolverError()      {}
func (*FieldNotInitializedError) isSolverError()            {}
func (*ReadBeforeInitError) isSolverError()                 {}
func (*MethodCallBeforeInitError) isSolverError()           {}
func (*InstancePatternNotClassError) isSolverError()        {}
func (*UnknownExtractorError) isSolverError()               {}
func (*MissingCustomMatcherError) isSolverError()           {}
func (*MalformedCustomMatcherError) isSolverError()         {}
func (*ExtractorPatternArityError) isSolverError()          {}
func (*TuplePatternArityError) isSolverError()              {}
func (*TypeArgArityMismatchError) isSolverError()           {}
func (*LifetimeArgArityMismatchError) isSolverError()       {}
func (*ReservedTypeNameError) isSolverError()               {}
func (*SelfTypeNameError) isSolverError()                   {}
func (*RestParamNotLastError) isSolverError()               {}
func (*RestParamNeedsTypeError) isSolverError()             {}
func (*OptionalRestParamError) isSolverError()              {}
func (*TypeParamDefaultForwardRefError) isSolverError()     {}
func (*TypeParamBoundCycleError) isSolverError()            {}
func (*TypeParamRequiredAfterDefaultError) isSolverError()  {}
func (*NotProductiveAliasError) isSolverError()             {}
func (*ExpansionLimitError) isSolverError()                 {}

// MissingSelfReceiverError fires when a non-static instance method, getter, or
// setter omits its `self` receiver. Such a member cannot read the instance, so the
// receiver is required.
type MissingSelfReceiverError struct {
	Name string
	Elem ast.ClassElem
}

func (e *MissingSelfReceiverError) Span() ast.Span      { return e.Elem.Span() }
func (e *MissingSelfReceiverError) Related() []ast.Span { return nil }
func (e *MissingSelfReceiverError) Message() string {
	return "Instance member '" + soltype.DisplayMemberName(e.Name) + "' must declare a `self` receiver as its first parameter."
}

// MethodOverloadReceiverMismatchError fires when the arms of an overloaded method disagree
// on their `self` receiver, as when one arm declares `&self` and another `&mut self`, or one
// borrows the instance and another consumes it. Overload resolution dispatches on the value
// arguments rather than the receiver, and the receiver check reads one representative arm, so
// every arm must take the same receiver. Elem is the offending arm.
type MethodOverloadReceiverMismatchError struct {
	Name string
	Elem ast.ClassElem
}

func (e *MethodOverloadReceiverMismatchError) Span() ast.Span      { return e.Elem.Span() }
func (e *MethodOverloadReceiverMismatchError) Related() []ast.Span { return nil }
func (e *MethodOverloadReceiverMismatchError) Message() string {
	return "Overloaded method '" + soltype.DisplayMemberName(e.Name) + "' must use the same `self` receiver in every arm."
}

// WriteOnlyPropertyError fires when a setter-only member is read, as in `val v =
// c.value` where `value` is declared only with `set value(...)`. A setter defines a
// write, not a readable value.
type WriteOnlyPropertyError struct {
	Name string
	Site ast.Node
}

func (e *WriteOnlyPropertyError) Span() ast.Span      { return e.Site.Span() }
func (e *WriteOnlyPropertyError) Related() []ast.Span { return nil }
func (e *WriteOnlyPropertyError) Message() string {
	return "Property '" + soltype.DisplayMemberName(e.Name) + "' is write-only; it has a setter but no getter or field to read."
}

// ReadOnlyPropertyError fires when a getter-only member is written, as in `c.value = 5`
// where `value` is declared only with `get value(...)`. A getter defines a read, not a
// writable location. It is the write-side mirror of WriteOnlyPropertyError.
type ReadOnlyPropertyError struct {
	Name string
	Site ast.Node
}

func (e *ReadOnlyPropertyError) Span() ast.Span      { return e.Site.Span() }
func (e *ReadOnlyPropertyError) Related() []ast.Span { return nil }
func (e *ReadOnlyPropertyError) Message() string {
	return "Property '" + soltype.DisplayMemberName(e.Name) + "' is read-only; it has a getter but no setter or field to write."
}

// InstancePatternNotClassError fires when the name in an instance pattern `Name { ... }`
// resolves to no class — either the name is unbound or it names a value or type parameter
// rather than a class. An instance pattern deconstructs a class instance through the named
// class's member view, so the name must be a class.
//
// Node is the node the message underlines. A written pattern blames the whole
// `Name { ... }`. A branch of the UCS IR, whose tag test names the class without keeping
// the pattern that produced it, blames the class name alone.
type InstancePatternNotClassError struct {
	Node ast.Node
	Name string
}

func (e *InstancePatternNotClassError) Span() ast.Span      { return e.Node.Span() }
func (e *InstancePatternNotClassError) Related() []ast.Span { return nil }
func (e *InstancePatternNotClassError) Message() string {
	return "`" + e.Name + "` does not name a class and cannot be used as an instance pattern."
}

// UnknownExtractorError fires when the name in an extractor pattern `Name(...)` resolves to
// no value. A value that resolves but declares no `[Symbol.customMatcher]` is a
// MissingCustomMatcherError instead.
// Node is the node the message underlines, the same choice
// InstancePatternNotClassError makes.
type UnknownExtractorError struct {
	Node ast.Node
	Name string
}

func (e *UnknownExtractorError) Span() ast.Span      { return e.Node.Span() }
func (e *UnknownExtractorError) Related() []ast.Span { return nil }
func (e *UnknownExtractorError) Message() string {
	return "`" + e.Name + "` names no value, so it cannot be used as an extractor pattern"
}

// MissingCustomMatcherError fires when the name in an extractor pattern `Name(...)`
// resolves to a value that declares no `[Symbol.customMatcher]`. The matcher is what says
// which values an extractor pattern binds, so a class without one is not an extractor, even
// when its constructor takes as many parameters as the pattern has arguments.
type MissingCustomMatcherError struct {
	Node ast.Node
	Name string
}

func (e *MissingCustomMatcherError) Span() ast.Span      { return e.Node.Span() }
func (e *MissingCustomMatcherError) Related() []ast.Span { return nil }
func (e *MissingCustomMatcherError) Message() string {
	return "`" + e.Name + "` declares no [Symbol.customMatcher] method, so it cannot be used as an extractor pattern"
}

// MalformedCustomMatcherError fires when the value an extractor pattern names declares a
// `[Symbol.customMatcher]` that is not one method taking one subject and returning a tuple,
// so it says nothing about which values the pattern binds.
type MalformedCustomMatcherError struct {
	Node ast.Node
	Name string
}

func (e *MalformedCustomMatcherError) Span() ast.Span      { return e.Node.Span() }
func (e *MalformedCustomMatcherError) Related() []ast.Span { return nil }
func (e *MalformedCustomMatcherError) Message() string {
	return "the [Symbol.customMatcher] of `" + e.Name + "` must be one method taking a subject and returning a tuple"
}

// ExtractorPatternArityError fires when an extractor pattern `Name(a, b)` supplies a
// different number of sub-patterns than the extractor yields values. Each sub-pattern binds
// one value, so the counts must match. A pattern ending in `...rest` takes Got values and
// any number more, so AtLeast marks that Got is a minimum that exceeds Expected. A matcher
// whose tuple ends in a spread yields Expected values and any number more, so
// ExpectedAtLeast marks that Expected is a minimum that exceeds Got.
// Node is the node the message underlines, the same choice
// InstancePatternNotClassError makes.
type ExtractorPatternArityError struct {
	Node     ast.Node
	Name     string
	Expected int
	Got      int
	AtLeast  bool
	// ExpectedAtLeast marks a matcher yielding Expected values and any number more.
	ExpectedAtLeast bool
}

func (e *ExtractorPatternArityError) Span() ast.Span      { return e.Node.Span() }
func (e *ExtractorPatternArityError) Related() []ast.Span { return nil }
func (e *ExtractorPatternArityError) Message() string {
	expected, got := strconv.Itoa(e.Expected), strconv.Itoa(e.Got)
	if e.ExpectedAtLeast {
		expected = "at least " + expected
	}
	if e.AtLeast {
		got = "at least " + got
	}
	return "extractor pattern `" + e.Name + "` expects " + expected + " arguments but got " + got
}

// TuplePatternArityError fires when a tuple pattern binds a different number of elements
// than the tuple it destructures holds. Expected counts the pattern's fixed elements, and
// AtLeast marks a pattern ending in `...rest`, which accepts any tuple at least that long.
// Value is the tuple the pattern was matched against, and an inexact Value reports its
// length as a minimum. At is the span Span() underlines. Related() points at Value's source
// when one is recorded.
type TuplePatternArityError struct {
	At       ast.Span
	Value    *soltype.TupleType
	Expected int
	AtLeast  bool
	prov     NodeResolver
}

func (e *TuplePatternArityError) Span() ast.Span      { return e.At }
func (e *TuplePatternArityError) Related() []ast.Span { return relatedOf(e.prov, e.Value) }
func (e *TuplePatternArityError) Message() string {
	got := len(e.Value.Elems)
	problem := "not enough elements to unpack"
	if got > e.Expected {
		problem = "too many elements to unpack"
	}
	expected, has := strconv.Itoa(e.Expected), strconv.Itoa(got)
	if e.AtLeast {
		expected = "at least " + expected
	}
	if e.Value.Inexact {
		has = "at least " + has
	}
	return problem + ": the pattern expects " + expected + ", but the value has " + has
}

// TypeDeclKind names the sort of declaration a type reference resolved to. resolveTypeArgs
// reports one arity error for all three sorts, and this is the noun that error renders. An
// enum needs a value of its own because it registers as an alias whose body is the union of
// its variant handles, so without it a bad `Color<…>` reference would call `Color` a type
// alias, naming a declaration the source never wrote.
type TypeDeclKind string

const (
	AliasDeclKind     TypeDeclKind = "type alias"
	ClassDeclKind     TypeDeclKind = "class"
	EnumDeclKind      TypeDeclKind = "enum"
	InterfaceDeclKind TypeDeclKind = "interface"
)

// article returns the indefinite article that reads correctly before the kind's name, so a
// message says "an enum" and "an interface" beside "a class" rather than picking one for all.
func (k TypeDeclKind) article() string {
	switch k[0] {
	case 'a', 'e', 'i', 'o', 'u':
		return "an"
	}
	return "a"
}

// UnknownTypeError fires on a type reference whose name resolves to no declaration: no alias,
// class, enum, or type parameter in scope, and none of the built-in names. It names what the
// source wrote, qualified as written, so `Foo.Bar` reports under that whole path rather than
// under either half.
type UnknownTypeError struct {
	Ref  *ast.TypeRefTypeAnn
	Name string
}

func (*UnknownTypeError) isSolverError()        {}
func (e *UnknownTypeError) Span() ast.Span      { return e.Ref.Span() }
func (e *UnknownTypeError) Related() []ast.Span { return nil }
func (e *UnknownTypeError) Message() string {
	return "cannot find type `" + e.Name + "`"
}

// TypeArgArityMismatchError fires when a generic reference `Name<…>` supplies fewer than the
// required number of type arguments or more than the total parameter count. A trailing
// parameter with a default is optional, so the valid count is the range from Required to
// Total, where Required counts the parameters with no default. The message states a single
// count when every parameter is required and a range when a default makes one optional.
type TypeArgArityMismatchError struct {
	Ref      *ast.TypeRefTypeAnn
	Kind     TypeDeclKind
	Name     string
	Required int
	Total    int
	Got      int
}

// pluralArguments agrees the noun with the count an arity message states, so a declaration
// taking one parameter reads "1 type argument" rather than "1 type arguments".
func pluralArguments(n int) string {
	if n == 1 {
		return "argument"
	}
	return "arguments"
}

func (e *TypeArgArityMismatchError) Span() ast.Span      { return e.Ref.Span() }
func (e *TypeArgArityMismatchError) Related() []ast.Span { return nil }
func (e *TypeArgArityMismatchError) Message() string {
	if e.Required == e.Total {
		return fmt.Sprintf("%s `%s` expects %d type %s but got %d",
			e.Kind, e.Name, e.Total, pluralArguments(e.Total), e.Got)
	}
	return fmt.Sprintf("%s `%s` expects between %d and %d type arguments but got %d", e.Kind, e.Name, e.Required, e.Total, e.Got)
}

// LifetimeArgArityMismatchError fires when a reference `Name<'a, …>` supplies a number of
// lifetime arguments that does not match the declaration's `<'a, …>` clause. A lifetime
// parameter has no default, so the counts must match exactly.
type LifetimeArgArityMismatchError struct {
	Ref      *ast.TypeRefTypeAnn
	Kind     TypeDeclKind
	Name     string
	Expected int
	Got      int
}

func (e *LifetimeArgArityMismatchError) Span() ast.Span      { return e.Ref.Span() }
func (e *LifetimeArgArityMismatchError) Related() []ast.Span { return nil }
func (e *LifetimeArgArityMismatchError) Message() string {
	return fmt.Sprintf("%s `%s` expects %d lifetime arguments but got %d", e.Kind, e.Name, e.Expected, e.Got)
}

// ReservedTypeNameError fires when a `type` declaration uses the name of a built-in intrinsic
// string operator — Uppercase, Lowercase, Capitalize, or Uncapitalize. These are compiler
// operators, not aliases, so a user cannot redefine them.
type ReservedTypeNameError struct {
	Decl *ast.TypeDecl
}

func (e *ReservedTypeNameError) Span() ast.Span      { return e.Decl.Name.Span() }
func (e *ReservedTypeNameError) Related() []ast.Span { return nil }
func (e *ReservedTypeNameError) Message() string {
	return fmt.Sprintf("%q is a built-in type operator and cannot be redefined", e.Decl.Name.Name)
}

// SelfTypeNameError fires when a type declaration of any kind takes the name `Self`. A class
// body binds `Self` to its own instance handle, so a declaration of that name is unreachable
// from inside any class body and reads as the shorthand everywhere else. No precedence rule
// separates the two meanings for a reader, so the name is refused rather than resolved.
//
// The declaration is still bound after the report, so a reference to it resolves and draws its
// own diagnostics instead of cascading from this one.
type SelfTypeNameError struct {
	Kind TypeDeclKind
	Name *ast.Ident
}

func (e *SelfTypeNameError) Span() ast.Span      { return e.Name.Span() }
func (e *SelfTypeNameError) Related() []ast.Span { return nil }
func (e *SelfTypeNameError) Message() string {
	return fmt.Sprintf("%s %s cannot be named %q; the name is bound in every class body to that class's own instance type",
		e.Kind.article(), e.Kind, e.Name.Name)
}

// SelfInInputPositionError fires when `Self` is written in a CONTRAVARIANT position of a class
// member, which is a DIRECT parameter such as `eq(&self, other: Self) -> boolean`. A parameter
// nested inside another parameter is not one, which is why the message says "direct": a `Self`
// in a callback's own parameter list stays legal.
//
// `Self` denotes the class the receiver belongs to, so on a `B extends A` an inherited member
// declared `-> Self` yields B. In an output that is sound and is the point. In a direct
// parameter it is not: `B <: A` lets an A-typed holder call `a.eq(someA)` on a value that is
// really a B, whose `eq` demands a B. TypeScript has this hole and method bivariance hides it.
//
// A `Self` nested inside a callback parameter is contravariant twice, so it is covariant overall
// and stays legal: `each(&self, cb: fn (arr: Self) -> boolean)` reads `arr` at the receiver's
// class. resolveScopedTypeRef counts the enclosing parameter positions and reports only the odd
// counts.
//
// A class that means "this exact class" in a parameter can still write the class by name, which
// keeps the invariant reading available where it is what was intended.
type SelfInInputPositionError struct {
	Ref *ast.TypeRefTypeAnn
}

func (e *SelfInInputPositionError) Span() ast.Span      { return e.Ref.Span() }
func (e *SelfInInputPositionError) Related() []ast.Span { return nil }
func (e *SelfInInputPositionError) isSolverError()      {}
func (e *SelfInInputPositionError) Message() string {
	return "\"Self\" cannot be a method parameter's type. It means the receiver's class, so a subclass " +
		"would accept fewer arguments than its superclass. Write the class by name instead."
}

// RestParamNotLastError fires when a function type annotation writes a `...xs: T` parameter
// somewhere other than the final position, as `fn (...xs: [number], y: string) -> undefined` does.
// A rest parameter binds the arguments left over after the fixed ones, so it means something
// only at the end. The parser accepts one in any position and acceptSet reads the Rest flag
// off the last parameter only, so resolution is where the position is enforced.
type RestParamNotLastError struct {
	Param *ast.RestPat
}

func (e *RestParamNotLastError) Span() ast.Span      { return e.Param.Span() }
func (e *RestParamNotLastError) Related() []ast.Span { return nil }
func (e *RestParamNotLastError) Message() string {
	return "a rest parameter must be the last parameter of a function type"
}

// RestParamNeedsTypeError fires when a function type annotation writes a rest parameter with
// no type annotation, as `fn (...xs) -> undefined` does. The slot's type is what says how many
// arguments the parameter binds. A tuple binds one per element and an array binds zero or
// more, so a rest parameter with no type declares no arity at all.
type RestParamNeedsTypeError struct {
	Param *ast.RestPat
}

func (e *RestParamNeedsTypeError) Span() ast.Span      { return e.Param.Span() }
func (e *RestParamNeedsTypeError) Related() []ast.Span { return nil }
func (e *RestParamNeedsTypeError) Message() string {
	return "a rest parameter in a function type must have a type annotation"
}

// OptionalRestParamError fires when a function type annotation marks a rest parameter `?`,
// as `fn (...xs?: [number]) -> undefined` does. The marker says a parameter may go unsupplied,
// which a rest parameter already settles through its type: an array-typed slot binds zero or
// more arguments and is omittable on its own, and a tuple-typed slot fixes how many
// arguments it binds. So the marker would change nothing on either shape.
type OptionalRestParamError struct {
	Param *ast.RestPat
}

func (e *OptionalRestParamError) Span() ast.Span      { return e.Param.Span() }
func (e *OptionalRestParamError) Related() []ast.Span { return nil }
func (e *OptionalRestParamError) Message() string {
	return "a rest parameter cannot be marked optional"
}

// TypeParamDefaultForwardRefError fires when a type parameter's default names the parameter
// itself or one declared after it, as `type Loop<T = T>` and `type Pair<T = U, U = number>` do.
// A reference that omits a trailing argument fills it from that parameter's default,
// substituting the arguments before it. A default is usable only when every parameter it names
// already has an argument by then, which means only an earlier one. Ref is the offending
// reference, Param the parameter whose default holds it, and Target the parameter it reaches.
type TypeParamDefaultForwardRefError struct {
	Ref    *ast.TypeRefTypeAnn
	Param  string
	Target string
}

func (e *TypeParamDefaultForwardRefError) Span() ast.Span      { return e.Ref.Span() }
func (e *TypeParamDefaultForwardRefError) Related() []ast.Span { return nil }
func (e *TypeParamDefaultForwardRefError) Message() string {
	if e.Param == e.Target {
		return fmt.Sprintf("the default for type parameter `%s` cannot reference `%s` itself", e.Param, e.Target)
	}
	return fmt.Sprintf("the default for type parameter `%s` cannot reference `%s`, which is declared after it", e.Param, e.Target)
}

// TypeParamBoundCycleError fires when a type parameter's bound chain reaches the parameter
// itself through bare parameters of its own list, as `<T: U, U: T>` does above and two lower
// bounds whose members name each other's parameter do below. Such a chain names no type the
// parameter is bounded by, and following it while a body is checked would close on the pair
// it started from. Param is the parameter the cycle is reported at,
// Through the parameters the chain passes on its way back, in order, and Lower whether the
// chain runs through lower bounds rather than upper ones.
type TypeParamBoundCycleError struct {
	Param   *ast.TypeParam
	Through []*ast.TypeParam
	Lower   bool
}

func (e *TypeParamBoundCycleError) Span() ast.Span { return e.Param.Span() }
func (e *TypeParamBoundCycleError) Related() []ast.Span {
	spans := make([]ast.Span, len(e.Through))
	for i, p := range e.Through {
		spans[i] = p.Span()
	}
	return spans
}
func (e *TypeParamBoundCycleError) Message() string {
	side := "above"
	if e.Lower {
		side = "below"
	}
	msg := fmt.Sprintf("type parameter `%s` is bounded %s by itself", e.Param.Name, side)
	quoted := make([]string, len(e.Through))
	for i, p := range e.Through {
		quoted[i] = "`" + p.Name + "`"
	}
	switch len(quoted) {
	case 0:
		return msg
	case 1:
		return msg + " through " + quoted[0]
	default:
		return msg + " through " + strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
	}
}

// TypeParamRequiredAfterDefaultError fires when a type parameter with a default is declared
// before one without, as `type Pair<T = number, U>` does. Arguments bind positionally, so
// omitting the argument for `T` would leave `U` reading the argument written for `T`. Every
// argument up to the last required parameter therefore has to be written, and a default before
// that point can never be reached. Default is the unusable `= …` annotation, Param the parameter
// carrying it, and Target the first parameter after it that has none.
type TypeParamRequiredAfterDefaultError struct {
	Default ast.TypeAnn
	Param   string
	Target  string
}

func (e *TypeParamRequiredAfterDefaultError) Span() ast.Span      { return e.Default.Span() }
func (e *TypeParamRequiredAfterDefaultError) Related() []ast.Span { return nil }
func (e *TypeParamRequiredAfterDefaultError) Message() string {
	return fmt.Sprintf("the default for type parameter `%s` can never be used, since `%s` is declared after it and has no default", e.Param, e.Target)
}

// NotProductiveAliasError fires when a recursive type alias reaches itself with no type constructor
// in between, as `type Grow<T> = Grow<{a: T}>` and `type Bad = Bad` both do. Such a lap emits no
// structure, so the alias satisfies its own equation without naming any type. Name is the alias's
// qualified name, and Through names the other aliases on the cycle for mutual recursion, empty when
// the body names the alias itself.
//
// The message points at the way out. Wrapping the recursive reference in an object, a tuple, or a
// function type makes each lap emit one level, which is what `type List<T> = {head: T, tail?:
// List<T>}` does.
type NotProductiveAliasError struct {
	Decl    *ast.TypeDecl
	Name    string
	Through []string
}

func (e *NotProductiveAliasError) Span() ast.Span      { return e.Decl.Name.Span() }
func (e *NotProductiveAliasError) Related() []ast.Span { return nil }
func (e *NotProductiveAliasError) Message() string {
	through := ""
	if len(e.Through) > 0 {
		through = " through " + quoteJoin(e.Through, "`")
	}
	return fmt.Sprintf(
		"recursive type alias `%s` reaches itself%s without passing under a type constructor, so no "+
			"lap of the recursion emits any structure and the alias names no type; wrap the recursive "+
			"reference in an object, tuple, or function type",
		e.Name, through)
}

// NonReturningRecursionError fires when no finite value has a function's return type, because a
// μ-knot in it has no base case. `fn cons(x: number) { return {head: x, tail: cons(x)} }` infers
// `fn (x: number) -> {head: number, tail: μX0.{head: number, tail: X0}}`. Building the `tail` field
// calls `cons` again before the object literal is finished, and every value of that knot is an
// infinite chain, so the call recurses until the stack runs out. finitelyInhabited in inhabited.go
// decides the question and lists what makes a knot terminate.
//
// It is the value-level twin of NotProductiveAliasError. That one fires on a recursion that emits no
// structure at all. This one fires on a recursion that emits structure forever with nothing to stop
// it.
//
// Site is the node the diagnostic points at, a `fn` declaration's name or a whole function
// expression. Name is what the source called the function, empty for a lambda.
//
// Fn is the function's coalesced display type. The message renders the whole signature rather than
// the return alone because the return can hold a quantified type parameter, and naming a `T0`
// without the `<T0>` binder the signature carries would render a parameter with nothing to tie it
// to.
type NonReturningRecursionError struct {
	Site ast.Node
	Name string
	Fn   soltype.Type
}

func (*NonReturningRecursionError) isSolverError()        {}
func (e *NonReturningRecursionError) Span() ast.Span      { return e.Site.Span() }
func (e *NonReturningRecursionError) Related() []ast.Span { return nil }
func (e *NonReturningRecursionError) Message() string {
	subject := "this function"
	if e.Name != "" {
		subject = "`" + e.Name + "`"
	}
	return fmt.Sprintf(
		"%s has type `%s`, and no finite value inhabits its return type, so a call to it never "+
			"returns; give the recursion a base case, make the recursive property optional, or defer "+
			"the recursive call behind a function or a Promise",
		subject, soltype.PrintAsScheme(e.Fn))
}

// ExpansionLimitError fires when constrain evaluates more than maxUnwrapDepth type operators along
// one constraint path. Two shapes reach it. One is a comparison between two different
// instantiations of a productive but non-regular alias, `Deep<number> <: Deep<string>` for
// `type Deep<T> = {a: Deep<{b: T}>}`, where every lap reaches a pair of instantiations no earlier
// lap did, so the coinductive seen-set never closes and there is no finite answer to give. The other
// is an alias chain longer than the limit, such as two hundred aliases that each name the one below
// them. That one does settle, just not within the budget, so the message names both possibilities.
//
// Sub and Super are the operands the limit was reached on, kept for span resolution. The message
// names only the aliases at their heads, since by then the operands carry arguments the expansion
// has grown far past anything the source wrote.
type ExpansionLimitError struct {
	Sub, Super soltype.Type
	prov       NodeResolver // M2.5: type→node index (§3.5)
	site       ast.Node     // M2.5: constraint node fallback when no operand resolves
}

func (e *ExpansionLimitError) Span() ast.Span      { return spanOf(e.prov, e.Sub, e.site) }
func (e *ExpansionLimitError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }
func (e *ExpansionLimitError) Message() string {
	sub, super := expansionHeadName(e.Sub), expansionHeadName(e.Super)
	subject := fmt.Sprintf("%s with %s", sub, super)
	if _, subIsAlias := e.Sub.(*soltype.AliasType); subIsAlias && sub == super {
		subject = fmt.Sprintf("two instantiations of `%s`", sub)
	}
	return fmt.Sprintf(
		"comparing %s reached the limit of %d type-operator expansions and was cut off; either the "+
			"two sides recurse without ever repeating a pair the check can close on, or their alias "+
			"chains run deeper than the limit unfolds",
		subject, maxUnwrapDepth)
}

// expansionHeadName names the alias an operand refers to, falling back to the operand's rendered
// form when it is not an alias reference. Naming the head is what keeps the message short, since an
// alias reached through two hundred expansions carries an argument far larger than the source wrote.
func expansionHeadName(t soltype.Type) string {
	if at, ok := t.(*soltype.AliasType); ok {
		return at.Name
	}
	return describe(t)
}

// DuplicateObjectMemberError fires on the second member of an object type annotation that
// answers an access an earlier member already answered: two properties of one name, two getters,
// a property beside a getter or a method, and so on. The later member wins so the object still
// carries one member per access, and reporting it is what keeps the earlier one from being
// dropped in silence. The later member carries the blame span.
//
// Two methods of one name are not a redeclaration. They are the arms of an overload set, so they
// merge and no error is reported. A getter and a setter answer different accesses and likewise
// coexist.
//
// A spread reaches none of this. `{...A, a: number}` overrides rather than redeclares, and
// reduceObject merges it once the spread grounds, so an object written with one stays silent.
type DuplicateObjectMemberError struct {
	Name string
	Elem spanned
}

func (e *DuplicateObjectMemberError) Span() ast.Span      { return e.Elem.Span() }
func (e *DuplicateObjectMemberError) Related() []ast.Span { return nil }
func (e *DuplicateObjectMemberError) Message() string {
	return "An object type may declare '" + soltype.DisplayMemberName(e.Name) + "' only once."
}

// DuplicateConstructorSignatureError fires on the second and any later `new (…) -> T` member
// in one object type annotation. soltype.ObjectType.Constructor() returns at most one
// construct signature, and constrain checks a constructor requirement against that one. A
// second signature therefore has nowhere to live, and reporting it is what keeps it from
// being dropped in silence. The extra member carries the blame span.
type DuplicateConstructorSignatureError struct {
	Ctor *ast.ConstructorTypeAnn
}

func (e *DuplicateConstructorSignatureError) Span() ast.Span      { return e.Ctor.Fn.Span() }
func (e *DuplicateConstructorSignatureError) Related() []ast.Span { return nil }
func (e *DuplicateConstructorSignatureError) Message() string {
	return "An object type may declare at most one `new` signature."
}

// FieldInitializerNotAllowedError fires when an instance field declares a `= expr`
// initializer. Instance fields are assigned in the constructor body; only static
// fields may use the initializer form.
type FieldInitializerNotAllowedError struct {
	Field *ast.FieldElem
	// Name is the member name the field's key resolved to.
	Name string
}

func (e *FieldInitializerNotAllowedError) Span() ast.Span      { return e.Field.Span() }
func (e *FieldInitializerNotAllowedError) Related() []ast.Span { return nil }
func (e *FieldInitializerNotAllowedError) Message() string {
	return "Field '" + soltype.DisplayMemberName(e.Name) + "' cannot have a `= expr` initializer; only static fields may use this form. Initialize instance fields in the constructor body."
}

// NotConstructibleError fires on a construction, either `Bitmap()` or a subclass's
// `super()`, of a `declare` class whose every constructor is private. Class is the class's
// registry name and Node is the call.
type NotConstructibleError struct {
	Node  ast.Node
	Class string
}

func (e *NotConstructibleError) Span() ast.Span      { return e.Node.Span() }
func (e *NotConstructibleError) Related() []ast.Span { return nil }
func (e *NotConstructibleError) Message() string {
	// The class renders the way a type naming it does, so a package class reads `ImageBitmap`
	// rather than under its registry name.
	name := soltype.Print(&soltype.ClassType{Name: e.Class})
	return fmt.Sprintf("`%s` cannot be constructed because it declares no public constructor", name)
}

// CallOfFunctionTopError fires on a call whose callee has type `function`, or is a type
// parameter bounded by it.
type CallOfFunctionTopError struct {
	Node ast.Node
}

func (e *CallOfFunctionTopError) Span() ast.Span      { return e.Node.Span() }
func (e *CallOfFunctionTopError) Related() []ast.Span { return nil }
func (e *CallOfFunctionTopError) Message() string {
	return "cannot call a value of type function, since its parameters are unknown; narrow it to a function type first"
}

// SubclassConstructorRequiredError fires when a class with an `extends` clause
// declares no `constructor` block. Synthesizing one would silently skip the required
// `super(...)` call, so the constructor must be written explicitly.
type SubclassConstructorRequiredError struct {
	Decl *ast.ClassDecl
}

func (e *SubclassConstructorRequiredError) Span() ast.Span      { return e.Decl.Name.Span() }
func (e *SubclassConstructorRequiredError) Related() []ast.Span { return nil }
func (e *SubclassConstructorRequiredError) Message() string {
	return "Subclasses must declare an explicit `constructor` block; constructor synthesis is not supported for classes with an `extends` clause."
}

// CallSignatureRequiresDeclareError fires when a class with a body declares a
// `(…) -> T` call signature. Such a class compiles to a JavaScript `class`, and a
// `class` is never callable, so the signature would describe something the output cannot
// be. An ambient `declare class` describes a value the runtime already provides, which may
// be a callable object, so it carries one.
//
// The signature carries the blame and the declaration is related, since the fix is to make
// the class ambient or to drop the member.
type CallSignatureRequiresDeclareError struct {
	Elem *ast.CallableElem
	Decl *ast.ClassDecl
}

func (e *CallSignatureRequiresDeclareError) Span() ast.Span { return e.Elem.Span() }
func (e *CallSignatureRequiresDeclareError) Related() []ast.Span {
	return []ast.Span{e.Decl.Name.Span()}
}
func (e *CallSignatureRequiresDeclareError) Message() string {
	return "Only a `declare class` may declare a call signature; a class with a body compiles to a JavaScript `class`, which is not callable."
}

// spanned is a node that can carry blame without being a whole ast.Node. An
// object-type-annotation member is one: it has a span, and no Accept, since the visitor
// walks the annotation rather than descending into its member list.
type spanned interface{ Span() ast.Span }

// SetterArityError fires when a setter declares other than exactly one value parameter
// beyond its `self` receiver. A setter's single parameter is the value being assigned,
// so `set x(&self)` and `set x(&self, a, b)` are both malformed. The rule is the same for a
// class member and for a setter written in an object type annotation, so Elem is whichever
// node the source wrote and carries the blame span.
type SetterArityError struct {
	Name  string
	Elem  spanned
	Count int // value parameters declared, excluding `self`
}

func (e *SetterArityError) Span() ast.Span      { return e.Elem.Span() }
func (e *SetterArityError) Related() []ast.Span { return nil }
func (e *SetterArityError) Message() string {
	return "Setter '" + soltype.DisplayMemberName(e.Name) + "' must declare exactly one value parameter; found " + strconv.Itoa(e.Count) + "."
}

// GetterReceiverError fires when an instance getter consumes its receiver, declaring `self`
// or `mut self`. Reading a property leaves the instance where it was, so a getter borrows it
// through `&self` or `&mut self`.
type GetterReceiverError struct {
	Name string
	Elem *ast.GetterElem
}

func (e *GetterReceiverError) Span() ast.Span      { return e.Elem.Span() }
func (e *GetterReceiverError) Related() []ast.Span { return nil }
func (e *GetterReceiverError) Message() string {
	return "Getter '" + soltype.DisplayMemberName(e.Name) + "' must borrow its receiver with `&self` or `&mut self`; reading through it leaves the instance in place."
}

// SetterReceiverError fires when a setter in a class, an interface, or an object type declares
// a receiver other than `&mut self`. Writing through a setter mutates the instance, so a shared
// `&self` receiver holds no mutable access to do it with. A consuming `self` or `mut self`
// receiver would move the instance on every write. A static setter has no instance to mutate
// and declares no receiver, so it never reaches this. Member is the setter's declaration.
type SetterReceiverError struct {
	Name   string
	Member ast.Node
}

// invalidSetterReceiver reports whether recv is a written receiver a setter cannot declare.
// An absent receiver is not one, since whether a member may omit it depends on where it is
// declared.
func invalidSetterReceiver(recv *ast.MethodReceiver) bool {
	return recv != nil && (!recv.Mut || recv.Consumes())
}

func (e *SetterReceiverError) Span() ast.Span      { return e.Member.Span() }
func (e *SetterReceiverError) Related() []ast.Span { return nil }
func (e *SetterReceiverError) Message() string {
	return "Setter '" + soltype.DisplayMemberName(e.Name) + "' must declare a `&mut self` receiver; writing through it mutates the instance."
}

// ConsumingReceiverBorrowedError fires when a member that consumes its receiver, one declared
// `self` or `mut self`, is reached through a borrow. Calling it would move the instance, and a
// borrow has no instance to give up. In `fn f(p: &C) { p.finish() }` the caller still owns
// what p points at, so `finish` cannot take it. Site is the member access.
type ConsumingReceiverBorrowedError struct {
	Name string
	Site ast.Node
}

func (e *ConsumingReceiverBorrowedError) Span() ast.Span      { return e.Site.Span() }
func (e *ConsumingReceiverBorrowedError) Related() []ast.Span { return nil }
func (e *ConsumingReceiverBorrowedError) Message() string {
	return "'" + soltype.DisplayMemberName(e.Name) + "' takes its receiver by value, so it moves the instance and cannot be reached through a borrow."
}

// RecursiveMethodAnnotationError fires when a group of mutually recursive methods
// in one class has no return-type annotation anywhere in the cycle. A method's
// signature is pre-declared before its body is walked so a sibling call resolves,
// but an un-annotated return in a cycle stays an inference variable that the cycle
// cannot ground on its own. An annotation on any member of the cycle breaks it, so
// every member reports until one is annotated.
type RecursiveMethodAnnotationError struct {
	Name  string
	Elem  *ast.MethodElem
	Group []string // the mutually recursive method names, sorted lexicographically for a stable message
}

func (e *RecursiveMethodAnnotationError) Span() ast.Span      { return e.Elem.Span() }
func (e *RecursiveMethodAnnotationError) Related() []ast.Span { return nil }
func (e *RecursiveMethodAnnotationError) Message() string {
	return "Mutually recursive method '" + soltype.DisplayMemberName(e.Name) + "' must declare a return type; the cycle " + strings.Join(displayMemberNames(e.Group), ", ") + " has no annotated return to ground it."
}

// FieldNotInitializedError fires when a constructor body has a reachable exit on
// which one or more required instance fields are still uninitialized. FieldNames
// lists the missing fields in sorted order, so the message is deterministic.
type FieldNotInitializedError struct {
	FieldNames []string
	Ctor       *ast.ConstructorElem
}

func (e *FieldNotInitializedError) Span() ast.Span      { return e.Ctor.Fn.Body.Span }
func (e *FieldNotInitializedError) Related() []ast.Span { return nil }
func (e *FieldNotInitializedError) Message() string {
	if len(e.FieldNames) == 1 {
		return "Field '" + soltype.DisplayMemberName(e.FieldNames[0]) + "' is not initialized on every path through the constructor."
	}
	return "Fields " + quoteJoin(displayMemberNames(e.FieldNames), "'") + " are not initialized on every path through the constructor."
}

// ReadBeforeInitError fires when a constructor reads `self.f` on a path where field
// `f` has not yet been assigned. It blames the read.
type ReadBeforeInitError struct {
	FieldName string
	Read      ast.Node
}

func (e *ReadBeforeInitError) Span() ast.Span      { return e.Read.Span() }
func (e *ReadBeforeInitError) Related() []ast.Span { return nil }
func (e *ReadBeforeInitError) Message() string {
	return "Field '" + selfMemberPath(e.FieldName) + "' is read before it has been initialized."
}

// MethodCallBeforeInitError fires when a constructor calls a method on `self` on a
// path where one or more required fields are not yet assigned. The called method may
// read any field, so every required field must be initialized first. MissingFields
// lists the still-unassigned fields in sorted order.
type MethodCallBeforeInitError struct {
	MissingFields []string
	Call          ast.Node
}

func (e *MethodCallBeforeInitError) Span() ast.Span      { return e.Call.Span() }
func (e *MethodCallBeforeInitError) Related() []ast.Span { return nil }
func (e *MethodCallBeforeInitError) Message() string {
	return "Cannot call a method on `self` before all required fields are initialized; missing " + quoteJoin(displayMemberNames(e.MissingFields), "'") + "."
}

// displayMemberNames renders each member name the way soltype.DisplayMemberName does.
func displayMemberNames(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = soltype.DisplayMemberName(name)
	}
	return out
}

// selfMemberPath renders a read of the member called `name` off `self` the way the
// source writes it. An ordinary name reads `self.name`. A member keyed off a symbol reads
// as an index, `self[Symbol.iterator]` or `self[sym]`.
func selfMemberPath(name string) string {
	if soltype.IsSymbolMemberName(name) {
		return "self" + soltype.DisplayMemberName(name)
	}
	return "self." + name
}

// quoteJoin renders names as a comma-separated list, each wrapped in quote, for a diagnostic that
// has several names to report. Callers pass the quote the rest of their message uses for that sort
// of name: a single quote for a field and a backtick for a type.
func quoteJoin(names []string, quote string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = quote + n + quote
	}
	return strings.Join(quoted, ", ")
}

func (e *MixedOwnershipError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *MixedOwnershipError) Related() []ast.Span { return nil }
func (e *MixedOwnershipError) Message() string {
	return "a union or intersection mixes owned and borrowed members. Make ownership uniform first. Clone the borrowed member to own it, or borrow the owned member."
}

// Span underlines the construct the origin blames. A synthetic origin has no span of its
// own, so NearestSpan follows its cause chain to the construct it was minted while lowering.
//
// An origin whose chain reaches no surface node at all yields the zero span, which points at
// line 0 of whichever file holds source ID 0. Every construct the coverage check runs on
// lowers from a node the user wrote, so the miss is recovery rather than a position any
// diagnostic reaches.
func (e *NonExhaustiveMatchError) Span() ast.Span {
	span, _ := e.Origin.NearestSpan()
	return span
}
func (e *NonExhaustiveMatchError) Related() []ast.Span { return nil }

// Message names the surface construct the uncovered split lowered from, then the edit that
// would cover what escapes. Only a `match` reports this today. An `if val` and a `val … else`
// each write an `else` path, so no value falls through either one.
func (e *NonExhaustiveMatchError) Message() string {
	return constructName(e.Origin.Kind) + " is not exhaustive; " + e.advice()
}

// advice renders the edit each group of witnesses calls for, as one clause per group. The
// branches to add lead, then the guarded group, the refutable one, and last the open tail. An
// error carrying nothing at all falls back to asking for a catch-all rather than trailing off
// after the semicolon.
func (e *NonExhaustiveMatchError) advice() string {
	clauses := make([]string, 0, 4)
	if names := witnessList(e.Unmatched); names != "" {
		if len(e.Unmatched) == 1 {
			clauses = append(clauses, "add a branch for "+names)
		} else {
			clauses = append(clauses, "add branches for "+names)
		}
	}
	if names := witnessList(e.Guarded); names != "" {
		if len(e.Guarded) == 1 {
			clauses = append(clauses, names+" is matched only by a guarded branch, whose guard can fail, so add an unguarded branch for it")
		} else {
			clauses = append(clauses, names+" are matched only by guarded branches, whose guards can fail, so add unguarded branches for them")
		}
	}
	if names := witnessList(e.Refutable); names != "" {
		if len(e.Refutable) == 1 {
			clauses = append(clauses, names+" is matched only by a branch whose own pattern can fail, so add a branch that matches it irrefutably")
		} else {
			clauses = append(clauses, names+" are matched only by branches whose own patterns can fail, so add branches that match them irrefutably")
		}
	}
	if e.OpenTail != nil {
		clauses = append(clauses, "`"+soltype.Print(e.OpenTail)+
			"` admits values no pattern names, so add a catch-all branch")
	}
	if len(clauses) == 0 {
		return "add a catch-all branch"
	}
	return strings.Join(clauses, "; ")
}

// witnessList renders one group of witnesses as a backticked, comma-separated list, and the
// empty string for an empty group so a caller can drop the clause.
func witnessList(types []soltype.Type) string {
	if len(types) == 0 {
		return ""
	}
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = witnessString(t)
	}
	return quoteJoin(names, "`")
}

// witnessString renders one uncovered value as the thing a covering arm would name. A
// generic enum variant drops its type arguments, so a `MyOption<number>` scrutinee missing
// its empty case reads `MyOption.None` rather than `MyOption.None<number>`. The arm writes
// the bare variant, and the arguments belong to the value it destructures.
func witnessString(t soltype.Type) string {
	if ct, isClass := t.(*soltype.ClassType); isClass && ct.Variant && len(ct.TypeArgs) > 0 {
		return soltype.Print(&soltype.ClassType{Name: ct.Name, Final: ct.Final, Variant: true})
	}
	return soltype.Print(t)
}

// constructName renders an origin kind as the phrase a message uses to name the surface
// construct. It is distinct from OriginKind.String, which names the part of the construct a
// node lowered from: an arm of a `match` rather than the `match` itself.
func constructName(kind ucs.OriginKind) string {
	switch kind {
	case ucs.OriginMatchArm:
		return "match"
	case ucs.OriginIfVal:
		return "if val"
	case ucs.OriginValElse:
		return "val ... else"
	case ucs.OriginGuard:
		return "guard"
	case ucs.OriginCatchArm:
		return "catch"
	default:
		return "conditional"
	}
}

func (e *UnreachableMatchArmError) Span() ast.Span { return matchArmSpan(e.Arm) }
func (e *UnreachableMatchArmError) Related() []ast.Span {
	if e.Covering == nil {
		return nil
	}
	return []ast.Span{matchArmSpan(e.Covering)}
}

// matchArmSpan returns the span running from an arm's pattern to the end of its body,
// which is the text the user reads as the arm. An arm whose body is neither an expression
// nor a block underlines its pattern alone.
func matchArmSpan(arm *ast.MatchCase) ast.Span {
	pattern := arm.Pattern.Span()
	body, ok := ucs.BodySpan(arm.Body)
	if !ok {
		return pattern
	}
	return ast.MergeSpans(pattern, body)
}
func (e *UnreachableMatchArmError) Message() string {
	return "this match arm is unreachable because an arm above it matches every value; drop it, or move it above that arm"
}

func (e *CoveredMatchArmError) Span() ast.Span      { return matchArmSpan(e.Arm) }
func (e *CoveredMatchArmError) Related() []ast.Span { return nil }
func (e *CoveredMatchArmError) Message() string {
	return "this match arm is unreachable because the arms above it already cover every value; drop it"
}

func (e *MissingCatchArmError) Span() ast.Span       { return e.Try.Span() }
func (e *MissingCatchArmError) Related() []ast.Span  { return nil }
func (e *UnhandledRethrowError) Span() ast.Span      { return e.Try.Span() }
func (e *UnhandledRethrowError) Related() []ast.Span { return nil }
func (e *UnhandledRethrowError) Message() string {
	return "the catch arms leave " + soltype.Print(e.Rethrown) + " uncovered, so it is rethrown, and the enclosing `throws " +
		soltype.Print(e.Sink) + "` does not admit it. Cover it with a catch arm, or widen the enclosing clause"
}

func (e *MissingCatchArmError) Message() string {
	return "a `try` with no catch arms catches nothing; drop the `try` and keep its block, or add at least one catch arm"
}

// MutLeafThroughSharedBorrowError fires when a destructuring pattern marks a leaf
// `mut` while the scrutinee is an immutable `&` borrow. A `mut` leaf projects mutable
// access to the value it binds, which cannot be obtained through a shared borrow, so the leaf is
// rejected. It self-blames the leaf's pattern node.
type MutLeafThroughSharedBorrowError struct {
	Node ast.Node
}

func (e *MutLeafThroughSharedBorrowError) Span() ast.Span      { return e.Node.Span() }
func (e *MutLeafThroughSharedBorrowError) Related() []ast.Span { return nil }
func (e *MutLeafThroughSharedBorrowError) Message() string {
	return "cannot bind a `mut` leaf through an immutable borrow; the scrutinee must be owned or a `&mut` borrow"
}

// LifetimeBoundNotSatisfiedError fires when a function body does not establish an
// outlives relation its signature declares. A declared `<'a: 'b>` asserts 'a outlives
// 'b, and the body must prove that from its borrows, joins, and stores. When the
// inferred lifetime graph does not prove it, the declared bound is unfounded and
// rejected here. Sub and Super are the two lifetime names written without the leading
// `'`, so `<'a: 'b>` gives Sub "a" and Super "b".
//
// It is a BRIDGE error: born in inferFunc with the LifetimeParam binder in hand, so it
// self-blames the `'a: 'b` binder through Span and carries no related node.
type LifetimeBoundNotSatisfiedError struct {
	Sub   string
	Super string
	Param *ast.LifetimeParam
}

func (*LifetimeBoundNotSatisfiedError) isSolverError()        {}
func (e *LifetimeBoundNotSatisfiedError) Span() ast.Span      { return e.Param.Span() }
func (e *LifetimeBoundNotSatisfiedError) Related() []ast.Span { return nil }
func (e *LifetimeBoundNotSatisfiedError) Message() string {
	return fmt.Sprintf(
		"declared lifetime bound '%s: '%s is not satisfied; the body does not make '%s outlive '%s",
		e.Sub, e.Super, e.Sub, e.Super)
}

// LifetimeRelationUndeclaredError fires when a body imposes an outlives relation between two
// lifetimes its signature declares, or between one of them and 'static, that the declared
// bounds do not imply. `fn f<'a, 'b>(x: &'a T, y: &'b T) -> &'b T { return x }` needs 'a to
// outlive 'b. Sub and Super are the two names without the leading `'`, and Super is
// "static" for 'static. Super may name an enclosing function's lifetime. Shadowed marks one
// that the signature hides by binding the same name, so no bound can name it. Owner is the
// possessive of the function that binds Super, as "run's", when Super's name also denotes a
// farther lifetime, and "" otherwise. Param is Sub's binder, which the error blames.
type LifetimeRelationUndeclaredError struct {
	Sub      string
	Super    string
	Shadowed bool
	Owner    string
	Param    *ast.LifetimeParam
}

func (*LifetimeRelationUndeclaredError) isSolverError()        {}
func (e *LifetimeRelationUndeclaredError) Span() ast.Span      { return e.Param.Span() }
func (e *LifetimeRelationUndeclaredError) Related() []ast.Span { return nil }
func (e *LifetimeRelationUndeclaredError) Message() string {
	if e.Shadowed {
		return fmt.Sprintf(
			"the body requires '%s to outlive the enclosing function's '%s, which this signature's own '%s hides; rename it and add the bound",
			e.Sub, e.Super, e.Super)
	}
	super := "'" + e.Super
	if e.Owner != "" {
		super = e.Owner + " " + super
	}
	return fmt.Sprintf(
		"the body requires '%s to outlive %s, but the signature does not declare it; add the bound '%s: '%s",
		e.Sub, super, e.Sub, e.Super)
}

// ClassLifetimeRelationUndeclaredError fires when a member's body requires a lifetime its
// class declares to outlive a lifetime the member's own `<…>` list names, and the member's
// signature does not imply it. Class and Member are the two names without their quote, and
// Param is the member's binder for Member, which the error blames. No bound in the
// member's list can name the class's lifetime as the longer one, so the error suggests
// writing the class's lifetime in place of the member's.
type ClassLifetimeRelationUndeclaredError struct {
	Class  string
	Member string
	Param  *ast.LifetimeParam
}

func (*ClassLifetimeRelationUndeclaredError) isSolverError()        {}
func (e *ClassLifetimeRelationUndeclaredError) Span() ast.Span      { return e.Param.Span() }
func (e *ClassLifetimeRelationUndeclaredError) Related() []ast.Span { return nil }
func (e *ClassLifetimeRelationUndeclaredError) Message() string {
	return fmt.Sprintf(
		"the body requires the class's '%s to outlive '%s, but the signature does not imply it; write '%s in place of '%s",
		e.Class, e.Member, e.Class, e.Member)
}

// CallOnlyFuncKeptError fires when a body keeps a function parameter whose type is written with no
// lifetime past the call. Such a parameter, as `g` in `fn f(g: fn () -> undefined)`, is only called
// during the call, so a caller lends it a closure's captures for that call alone. `onClick(g)`
// against `declare fn onClick(handler: 'static fn () -> undefined)` keeps it for 'static. Name is
// the parameter's name, and Optional marks one written `g?`. Written is the parameter's
// annotation. Static says the body keeps it for 'static. Keeper is the name of a lifetime of the
// signature, as "'a", that the body keeps the parameter for when it does not keep it for
// 'static, and "" when the signature names none. Deferred names the kind of function whose body
// reads the parameter and can run after the call returns, as in "a generator", and is ""
// otherwise. Param is the parameter's pattern. Read is the first read of the parameter in that
// body when Deferred is set, and nil otherwise. The error blames Read when it is set and Param
// otherwise, and relates Param when it blames Read.
type CallOnlyFuncKeptError struct {
	Name     string
	Optional bool
	Written  *ast.FuncTypeAnn
	Static   bool
	Keeper   string
	Deferred string
	Param    ast.Node
	Read     ast.Node
}

func (*CallOnlyFuncKeptError) isSolverError() {}
func (e *CallOnlyFuncKeptError) Span() ast.Span {
	if e.Read != nil {
		return e.Read.Span()
	}
	return e.Param.Span()
}
func (e *CallOnlyFuncKeptError) Related() []ast.Span {
	if e.Read != nil {
		return []ast.Span{e.Param.Span()}
	}
	return nil
}
func (e *CallOnlyFuncKeptError) Message() string {
	var kept string
	switch {
	case e.Static:
		kept = "it is stored where it lives for the whole program"
	case e.Deferred != "":
		kept = fmt.Sprintf("it is read by %s, which can run after the call returns", e.Deferred)
	default:
		kept = "it is kept after the call returns"
	}
	// Print fails only for a node that is not a script, expression, statement, declaration,
	// pattern, or type annotation, and Written is always a type annotation.
	written, _ := printer.Print(e.Written, printer.DefaultOptions())
	lifetime := "'static"
	if e.Keeper != "" {
		lifetime = e.Keeper
	}
	// The fix keeps the parameter's `?`, so a caller that omits the argument still checks.
	marker := ""
	if e.Optional {
		marker = "?"
	}
	return fmt.Sprintf("'%s' may borrow values that live only during the call, but %s; write `%s%s: %s %s` to keep it",
		e.Name, kept, e.Name, marker, lifetime, written)
}

// FuncKeptForStaticError fires when a function that may hold a borrow shorter than 'static flows
// into a slot that keeps it for 'static, such as a `'static fn` parameter or a module-level
// binding annotated `fn () -> undefined`. Sub is the source, a FuncType whose Lt is a lifetime
// other than 'static. Super is the destination, a FuncType whose Lt is nil or 'static. It is the
// function form of BorrowEscapeError.
//
// blameConstraintErrors fills the rest from what the checker knows about the source and the
// site. source names the source, as "`show`" or "this closure". borrowed is the name of a
// binding the source borrows, as `cfg`, and "" when the checker does not know one. local says
// borrowed is a `val` or `var` local, which could move to module level. keeper names what keeps
// the function, as "`sink`". inferred says Super is the type of a closure that borrows nothing,
// which an unannotated binding took from its initializer, rather than a written type.
type FuncKeptForStaticError struct {
	Sub   *soltype.FuncType
	Super *soltype.FuncType
	prov  NodeResolver
	site  ast.Node

	source   string
	borrowed string
	local    bool
	keeper   string
	inferred bool
}

func (*FuncKeptForStaticError) isSolverError() {}
func (e *FuncKeptForStaticError) Span() ast.Span {
	// The source is blamed. A source with no node of its own, such as a binding's
	// instantiated type, falls back to the site rather than to the destination.
	return spanOfFirst(e.prov, e.site, e.Sub)
}
func (e *FuncKeptForStaticError) Related() []ast.Span { return relatedOf(e.prov, e.Super) }
func (e *FuncKeptForStaticError) Message() string {
	source, keeper := e.source, e.keeper
	if source == "" {
		source = "this function"
	}
	if keeper == "" {
		keeper = "its destination"
	}
	if e.inferred {
		holds := "may hold borrows"
		if e.borrowed != "" {
			holds = fmt.Sprintf("borrows `%s`", e.borrowed)
		}
		target := e.keeper
		if target == "" {
			target = "it"
		}
		return fmt.Sprintf("%s %s, but %s has the type of a closure that borrows nothing; annotate %s with a function type to let it hold one that borrows",
			source, holds, keeper, target)
	}
	holds := "may hold borrows that do not live for 'static"
	if e.borrowed != "" {
		holds = fmt.Sprintf("borrows `%s`", e.borrowed)
	}
	reason := keeper + " keeps it for 'static"
	fix := "pass a function that borrows nothing"
	if e.local && e.borrowed != "" {
		fix += fmt.Sprintf(", or declare `%s` at module level", e.borrowed)
	}
	if in := e.Super.ElidedIn; in != nil {
		reason = elidedLifetimeReason(in)
		fix += elidedLifetimeFix(in)
	}
	return fmt.Sprintf("%s %s, but %s; %s", source, holds, reason, fix)
}

// elidedLifetimeReason returns the clause saying that the function type or method `in` describes
// is 'static because it is written with no lifetime.
func elidedLifetimeReason(in *soltype.ElidedLifetime) string {
	what := fmt.Sprintf("a function type in `%s`", in.Decl)
	if in.Method != "" {
		what = fmt.Sprintf("method `%s` of `%s`", in.Method, in.Decl)
	}
	return what + " has no lifetime, which means 'static there"
}

// elidedLifetimeFix returns the clause that suggests writing one of the lifetimes the
// declaration `in` names declares, or "" when it declares none.
func elidedLifetimeFix(in *soltype.ElidedLifetime) string {
	switch {
	case in.Param == "":
		return ""
	case in.Method != "":
		return fmt.Sprintf(", or write one of `%s`'s lifetimes on it, as in `%s %s(…) -> …`", in.Decl, in.Param, in.Method)
	default:
		return fmt.Sprintf(", or write one of `%s`'s lifetimes on it, as in `%s fn (…) -> …`", in.Decl, in.Param)
	}
}

// LifetimeBinderNotSatisfiedError fires when a value is checked against a signature that
// quantifies a lifetime and works only for some choices of it. The signature's caller chooses
// the lifetime, so a closure passed where `fn <'a>(q: &'a T) -> &'a T` is expected has to
// accept every 'a, and one returning a captured borrow does not. Name is the lifetime's source
// name with its quote, Requires says what the value requires of it in the message's words, and
// Node is where the value met the signature.
type LifetimeBinderNotSatisfiedError struct {
	Name     string
	Requires string
	Node     ast.Node
}

func (*LifetimeBinderNotSatisfiedError) isSolverError() {}

// Span is the site's span. A violation a trial under a probe returns has no site until the
// caller blames it, and reads as an empty span until then rather than failing.
func (e *LifetimeBinderNotSatisfiedError) Span() ast.Span {
	if e.Node == nil {
		return ast.Span{}
	}
	return e.Node.Span()
}
func (e *LifetimeBinderNotSatisfiedError) Related() []ast.Span { return nil }
func (e *LifetimeBinderNotSatisfiedError) Message() string {
	return fmt.Sprintf("the caller of this signature chooses %s, but the value requires %s", e.Name, e.Requires)
}

// CallbackBorrowEscapeError fires when a function keeps a borrow of its argument in a type its
// destination fixes across calls. Passing `fn id<A>(x: A) -> A` as `f: fn (x: &T) -> U` would make
// `U` a borrow of `x`, which nothing relates to the value `x` borrows. Node is the site.
type CallbackBorrowEscapeError struct {
	Node ast.Node
}

func (*CallbackBorrowEscapeError) isSolverError() {}

// Span is the site's span, and an empty one for a trial's error no caller has blamed yet.
func (e *CallbackBorrowEscapeError) Span() ast.Span {
	if e.Node == nil {
		return ast.Span{}
	}
	return e.Node.Span()
}
func (e *CallbackBorrowEscapeError) Related() []ast.Span { return nil }
func (e *CallbackBorrowEscapeError) Message() string {
	return "this function keeps a borrow of its argument after it returns, but the type it is checked against does not say how long that borrow lives"
}

// UndeclaredLifetimeError fires when a signature uses a named lifetime that its own
// `<…>` quantifier list does not bind. A `&'x` borrow or a bound's right-hand side
// names `'x`, but no `<'x>` binder introduces it, so the name is a forgotten
// declaration or a typo. Either way it is a hard error the author must resolve. Name is
// the used name without the leading `'`.
//
// The clause shapes only the hint, not the severity. With no `<…>` clause the message
// prompts adding one. With a clause that binds other names the message suggests the
// nearest declared siblings by edit distance when one is close, since the miss is likely
// a typo, and otherwise prompts declaring the name. Recovery mints a fresh lifetime
// through namedLifetime so the signature stays well-formed and later checks proceed.
type UndeclaredLifetimeError struct {
	Name        string
	Suggestions []string // nearest declared siblings by edit distance; empty when none is close
	hasClause   bool     // whether the signature carries any `<…>` binder at all
	// binder names what the missing `<…>` clause belongs to, so the hint points at the
	// declaration the reader has to edit. Empty reads as "function signature", the case a
	// signature's own scan reports. A class, interface or type alias declaration's scan names
	// that declaration instead.
	binder string
	span   ast.Span
}

// binderOrDefault resolves the binder label the hint names, defaulting to the function
// signature a use inside one belongs to.
func (e *UndeclaredLifetimeError) binderOrDefault() string {
	if e.binder == "" {
		return "function signature"
	}
	return e.binder
}

func (*UndeclaredLifetimeError) isSolverError()        {}
func (e *UndeclaredLifetimeError) Span() ast.Span      { return e.span }
func (e *UndeclaredLifetimeError) Related() []ast.Span { return nil }

func (e *UndeclaredLifetimeError) Message() string {
	msg := "lifetime '" + e.Name + " is used but not declared"
	switch {
	case !e.hasClause:
		msg += "; add `<'" + e.Name + ">` to the enclosing " + e.binderOrDefault()
	case len(e.Suggestions) > 0:
		msg += "; did you mean '" + strings.Join(e.Suggestions, " or '") + "?"
	default:
		// A clause exists but no declared name is close enough to be a likely typo, so
		// point at declaring the name rather than guessing a correction.
		list := "signature"
		if e.binder != "" {
			list = e.binder
		}
		msg += "; add `<'" + e.Name + ">` to the " + list + "'s lifetime list"
	}
	return msg
}

// DuplicateTypeParamError fires when a declaration's `<…>` list binds the same type
// parameter name more than once, as in `<T, T>`. A reference to the name can only mean one
// of them, so the repeat binds nothing a program can reach and a caller has no way to say
// which parameter an argument fills. Name is the repeated name, Param the redundant binder
// and the blame span, and First the kept binder, surfaced through Related.
type DuplicateTypeParamError struct {
	Name  string
	Param *ast.TypeParam
	First *ast.TypeParam
}

func (*DuplicateTypeParamError) isSolverError()        {}
func (e *DuplicateTypeParamError) Span() ast.Span      { return e.Param.Span() }
func (e *DuplicateTypeParamError) Related() []ast.Span { return []ast.Span{e.First.Span()} }
func (e *DuplicateTypeParamError) Message() string {
	return fmt.Sprintf("type parameter `%s` is declared more than once", e.Name)
}

// DuplicateLifetimeParamError fires when a signature's `<…>` list binds the same
// lifetime name more than once, as in `<'a, 'a>`. The repeat binds nothing new and is
// almost certainly a typo, so it is a hard error. Name is the repeated name without the
// leading `'`. Param is the redundant binder, the blame span; First is the kept binder,
// surfaced through Related.
type DuplicateLifetimeParamError struct {
	Name  string
	Param *ast.LifetimeParam
	First *ast.LifetimeParam
}

func (*DuplicateLifetimeParamError) isSolverError()        {}
func (e *DuplicateLifetimeParamError) Span() ast.Span      { return e.Param.Span() }
func (e *DuplicateLifetimeParamError) Related() []ast.Span { return []ast.Span{e.First.Span()} }
func (e *DuplicateLifetimeParamError) Message() string {
	return "lifetime parameter '" + e.Name + " is declared more than once"
}

// UnusedLifetimeParamError fires when a signature declares a `<'a>` binder that no
// `&'a` borrow and no bound right-hand side references. The program is well-typed; the
// binder is dead weight. Name is the declared name without the leading `'`. It is the
// symmetric companion of UndeclaredLifetimeError — the same signature scan read the
// other way, binders with no use rather than uses with no binder — and is always a
// warning.
type UnusedLifetimeParamError struct {
	Name  string
	Param *ast.LifetimeParam
}

func (*UnusedLifetimeParamError) isSolverError()        {}
func (e *UnusedLifetimeParamError) Span() ast.Span      { return e.Param.Span() }
func (e *UnusedLifetimeParamError) Related() []ast.Span { return nil }
func (e *UnusedLifetimeParamError) IsWarning() bool     { return true }
func (e *UnusedLifetimeParamError) Message() string {
	return "lifetime parameter '" + e.Name + " is declared but never used"
}

// UnusedTypeParamError fires when a type alias, a class, or an enum declares a `<T>` binder
// that nothing in the declaration mentions, and that no sibling parameter's bound or default
// mentions either. What counts as the declaration differs by sort — an alias's body, a
// class's members and supers, an enum's variant parameters — and the conclusion does not.
// The program is well-typed; the binder is dead weight. It is the type-sort twin of
// UnusedLifetimeParamError and is likewise always a warning. Name is the declared name,
// and Param is the binder, which carries the blame span.
//
// A leading underscore quiets it, so `type Ignore<_T> = number` reports nothing. Write a
// binder that way to keep one the source has not filled in yet.
type UnusedTypeParamError struct {
	Name  string
	Param *ast.TypeParam
}

func (*UnusedTypeParamError) isSolverError()        {}
func (e *UnusedTypeParamError) Span() ast.Span      { return e.Param.Span() }
func (e *UnusedTypeParamError) Related() []ast.Span { return nil }
func (e *UnusedTypeParamError) IsWarning() bool     { return true }
func (e *UnusedTypeParamError) Message() string {
	return "type parameter " + e.Name + " is declared but never used"
}

// StaticMemberNamesClassParamError fires when a static member's type names one of its class's
// type parameters, as `static s(x: T)` in `class Holder<T>` does. A static naming `Self`
// in a generic class is reported the same way, since `Self` resolves to the class handle
// carrying every parameter. Class is the class's source name, Member the static member's,
// Param the parameter's, and Node the member's declaration.
type StaticMemberNamesClassParamError struct {
	Class  string
	Member string
	Param  string
	Node   ast.Node
}

func (*StaticMemberNamesClassParamError) isSolverError()        {}
func (e *StaticMemberNamesClassParamError) Span() ast.Span      { return e.Node.Span() }
func (e *StaticMemberNamesClassParamError) Related() []ast.Span { return nil }
func (e *StaticMemberNamesClassParamError) Message() string {
	return fmt.Sprintf("static member `%s` names type parameter `%s`, which belongs to instances of `%s`",
		e.Member, e.Param, e.Class)
}

// StaticMemberNamesClassLifetimeError is the lifetime twin of StaticMemberNamesClassParamError.
// It fires when a static member's type names one of its class's lifetime parameters, as
// `static s(p: &'a {value: number})` in `class Holder<'a>` does. Class is the class's source
// name, Member the static member's, Lifetime the parameter's name with its leading quote,
// and Node the member's declaration.
type StaticMemberNamesClassLifetimeError struct {
	Class    string
	Member   string
	Lifetime string
	Node     ast.Node
}

func (*StaticMemberNamesClassLifetimeError) isSolverError()        {}
func (e *StaticMemberNamesClassLifetimeError) Span() ast.Span      { return e.Node.Span() }
func (e *StaticMemberNamesClassLifetimeError) Related() []ast.Span { return nil }
func (e *StaticMemberNamesClassLifetimeError) Message() string {
	return fmt.Sprintf("static member `%s` names lifetime parameter `%s`, which belongs to instances of `%s`",
		e.Member, e.Lifetime, e.Class)
}

// UnreachableTypeParamError fires when a type alias's body mentions a `<T>` binder, but no
// argument passed to it can appear in the type an instantiation denotes. Every instantiation
// of the alias is then one type, so a caller who writes an argument there says nothing by
// writing it. `type Deep<T> = {a: Deep<{b: T}>}` pushes its payload one unfolding deeper
// forever, and `Deep<number>` and `Deep<string>` are both `{a: {a: …}}`.
//
// It is a warning for the same reason UnusedTypeParamError is. The program checks either
// way, and a leading underscore quiets it.
//
// Alias is the alias's qualified name and Params are its parameter names in declaration
// order, both used to render the two instantiations the message names. Index is the
// unreachable parameter's position, and Param is its binder, which carries the blame span.
type UnreachableTypeParamError struct {
	Alias  string
	Params []string
	Index  int
	Param  *ast.TypeParam
}

func (*UnreachableTypeParamError) isSolverError()        {}
func (e *UnreachableTypeParamError) Span() ast.Span      { return e.Param.Span() }
func (e *UnreachableTypeParamError) Related() []ast.Span { return nil }
func (e *UnreachableTypeParamError) IsWarning() bool     { return true }
func (e *UnreachableTypeParamError) Message() string {
	return "no argument passed to type parameter " + e.Params[e.Index] +
		" can appear in the type, so " + e.instantiation("number") + " and " +
		e.instantiation("string") + " are the same type"
}

// instantiation renders a reference to the alias with the unreachable parameter filled by
// arg and every other parameter left under its own name. The two renderings the message
// pairs then differ in exactly the position the warning is about. `type Pair<T, U>` with U
// unreachable gives `Pair<T, number>`.
func (e *UnreachableTypeParamError) instantiation(arg string) string {
	args := slices.Clone(e.Params)
	args[e.Index] = arg
	return e.Alias + "<" + strings.Join(args, ", ") + ">"
}

// UnusedThrowsClauseError fires when a signature declares `throws T` but no `throw` and no
// call in the body can raise anything. The program is well-typed, since the body's `never`
// is below every declared type, but the clause obliges every caller to handle an exception
// that cannot occur. Ann is the clause the source wrote, which carries the blame span.
//
// It is the exceptional twin of UnusedLifetimeParamError: a declaration the body never
// uses, reported as a warning because a signature may be deliberately conservative.
// `throws _` never reaches here, since a wildcard asks for inference rather than declaring
// anything.
type UnusedThrowsClauseError struct {
	Ann      ast.TypeAnn
	Declared soltype.Type
}

func (*UnusedThrowsClauseError) isSolverError()        {}
func (e *UnusedThrowsClauseError) Span() ast.Span      { return e.Ann.Span() }
func (e *UnusedThrowsClauseError) Related() []ast.Span { return nil }
func (e *UnusedThrowsClauseError) IsWarning() bool     { return true }
func (e *UnusedThrowsClauseError) Message() string {
	return "the body raises nothing, so the declared `throws " + soltype.Print(e.Declared) +
		"` is unreachable; drop the clause"
}

// UndeclaredRaiseError fires when something a function body does can raise a value the
// function's declared `throws` does not admit. A function with no clause declares that it
// raises nothing, so `fn f() -> number { throw "x" }` reports one.
//
//   - `Site` is the expression that raises and `What` names it, as "calling `g`" does.
//   - `Throws` is what it can raise.
//   - `Fn` is the function's name, and empty for an anonymous function.
//   - `Ann` is the annotation that declared the function's `throws`, and nil for no clause.
//     `Form` says whether it is a `throws` clause, a `Promise<V, E>` return annotation, or
//     a `Generator<Y, R, N, E>` one.
//   - `Declared` is the type `Ann` declares.
type UndeclaredRaiseError struct {
	Site     ast.Node
	What     string
	Throws   soltype.Type
	Fn       string
	Ann      ast.TypeAnn
	Form     throwsForm
	Declared soltype.Type
}

func (*UndeclaredRaiseError) isSolverError()        {}
func (e *UndeclaredRaiseError) Span() ast.Span      { return e.Site.Span() }
func (e *UndeclaredRaiseError) Related() []ast.Span { return nil }
func (e *UndeclaredRaiseError) Message() string {
	fn := "the enclosing function"
	if e.Fn != "" {
		fn = "`" + e.Fn + "`"
	}
	raised := soltype.Print(e.Throws)
	switch {
	case e.Ann == nil:
		return fmt.Sprintf("%s can throw `%s`, but it doesn't declare it; add `throws %s` to %s's signature",
			fn, raised, soltype.Print(widen(e.Throws)), fn)
	case e.Form == throwsPromise && !statesRejectionType(e.Ann):
		return fmt.Sprintf("%s doesn't state a rejection type even though it can throw `%s`", fn, raised)
	case e.Form == throwsPromise:
		return fmt.Sprintf("%s can throw `%s`, which %s's rejection type `%s` does not admit",
			e.What, raised, fn, soltype.Print(e.Declared))
	case e.Form == throwsGenerator:
		return fmt.Sprintf("%s can throw `%s`, which %s's raise type `%s` does not admit",
			e.What, raised, fn, soltype.Print(e.Declared))
	default:
		return fmt.Sprintf("%s can throw `%s`, which %s's `throws %s` does not admit",
			e.What, raised, fn, soltype.Print(e.Declared))
	}
}

// statesRejectionType reports whether the `Promise` return annotation `ann` writes its
// rejection slot, as `Promise<number, string>` does and `Promise<number>` does not.
func statesRejectionType(ann ast.TypeAnn) bool {
	ref, isRef := ann.(*ast.TypeRefTypeAnn)
	return !isRef || len(ref.TypeArgs) >= 2
}

// InferredRecvFuncReadError fires when a member read that is not called on the spot reads a
// function off a receiver whose type is only inferred, as `val g = o.m` does inside
// `fn f(o) { val g = o.m; return g() }`. Nothing says whether `m` is a method or a field
// holding a function, so codegen cannot tell whether to bind the read to `o`. Read is the
// member read, Recv the receiver's name and Name the member's.
//
// It is a warning, since the read is well-typed and a field holding a plain function needs
// no binding.
type InferredRecvFuncReadError struct {
	Read *ast.MemberExpr
	Recv string
	Name string
}

func (*InferredRecvFuncReadError) isSolverError()        {}
func (e *InferredRecvFuncReadError) Span() ast.Span      { return e.Read.Span() }
func (e *InferredRecvFuncReadError) Related() []ast.Span { return nil }
func (e *InferredRecvFuncReadError) IsWarning() bool     { return true }
func (e *InferredRecvFuncReadError) Message() string {
	return fmt.Sprintf("`%s.%s` reads a function off `%s`, whose type is only inferred, so it cannot tell whether `%s` is a method to bind to `%s`; annotate `%s`'s type",
		e.Recv, e.Name, e.Recv, e.Name, e.Recv, e.Recv)
}

// GenThrowsClauseError fires when a `gen fn` writes a `throws` clause. A generator does
// not raise at the call: obtaining one runs no body code, so what the body raises
// surfaces at `next(v)` and belongs on the generator the function returns. The return
// annotation's fourth argument is the surface that declares it.
//
// It is the generator twin of AsyncThrowsClauseError and a WALK rejection like it: born
// in inferFunc with the clause and function nodes in hand, so it self-blames from the
// clause's span and relates the function via Related(). The raise type is still read from
// the annotation or inferred from the body, so one diagnostic covers the fault.
type GenThrowsClauseError struct {
	Throws ast.TypeAnn // the clause's annotation (blame span)
	Fn     ast.Node    // the enclosing generator function, surfaced via Related()
}

func (*GenThrowsClauseError) isSolverError() {}
func (e *GenThrowsClauseError) Span() ast.Span {
	return e.Throws.Span()
}
func (e *GenThrowsClauseError) Related() []ast.Span {
	if e.Fn == nil {
		return nil
	}
	return []ast.Span{e.Fn.Span()}
}
func (e *GenThrowsClauseError) Message() string {
	return "generator function cannot have a throws clause; declare the raise type in the return type as Generator<..., E>"
}

// GeneratorWithoutYieldError fires when a `gen fn` body contains no `yield` and no
// `yield from`. The program is well-typed — the function returns a generator whose Yield
// slot is `never` — but that generator finishes on the first `next()` without ever
// producing a value, so the marker gives the caller nothing and costs them a generator to
// unwrap. Fn is the function the marker sits on, which carries the blame span.
//
// It is the generator twin of UnusedThrowsClauseError: a declaration the body never uses,
// reported as a warning rather than an error because the signature is still honest about
// what it returns. Async selects the wording, since an `async gen fn` returns an
// AsyncGenerator.
type GeneratorWithoutYieldError struct {
	Fn    ast.Node
	Async bool
}

func (*GeneratorWithoutYieldError) isSolverError()        {}
func (e *GeneratorWithoutYieldError) Span() ast.Span      { return e.Fn.Span() }
func (e *GeneratorWithoutYieldError) Related() []ast.Span { return nil }
func (e *GeneratorWithoutYieldError) IsWarning() bool     { return true }
func (e *GeneratorWithoutYieldError) Message() string {
	kind := "Generator"
	if e.Async {
		kind = "AsyncGenerator"
	}
	return "the body never yields, so this returns an empty " + kind +
		"; add a `yield` or drop the `gen`"
}

// UnreachableReturnAnnotationError fires when a signature declares `-> R` but every path
// through the body leaves along the exceptional edge, so the body's return type is `never`
// and no caller can observe an R. The program is well-typed, since `never` is below every
// declared type. Ann is the annotation the source wrote, which carries the blame span.
//
// It is a warning rather than an error because a not-yet-implemented stub is written this
// way, `fn f() -> number { throw "todo" }`, and because a signature may be dictated by an
// interface the body cannot narrow.
type UnreachableReturnAnnotationError struct {
	Ann      ast.TypeAnn
	Declared soltype.Type
}

func (*UnreachableReturnAnnotationError) isSolverError()        {}
func (e *UnreachableReturnAnnotationError) Span() ast.Span      { return e.Ann.Span() }
func (e *UnreachableReturnAnnotationError) Related() []ast.Span { return nil }
func (e *UnreachableReturnAnnotationError) IsWarning() bool     { return true }
func (e *UnreachableReturnAnnotationError) Message() string {
	return "every path through the body throws, so the declared return type `" +
		soltype.Print(e.Declared) + "` is unreachable; the body returns `never`"
}

// AmbiguousUnionCommitWarning fires when a value matches more than one member of a union-super
// trial, so the committed choice is not evident from the source. For `5 <: (T | number)` number
// commits, yet T would also match by pinning to 5. It is a warning rather than an error, since
// the program still type-checks under the committed branch and the user can annotate to fix it.
type AmbiguousUnionCommitWarning struct {
	Union     *soltype.UnionType
	Committed soltype.Type // the member the trial committed
	Alternate soltype.Type // another member that would also have matched
	prov      NodeResolver
	site      ast.Node
	// shownUnion, shownCommitted, and shownAlternate are the three types as the message
	// renders them, each with every rigid type parameter's variable under the parameter's
	// name. blameConstraintErrors assigns them, and nil leaves the type itself to render.
	shownUnion, shownCommitted, shownAlternate soltype.Type
}

func (*AmbiguousUnionCommitWarning) isSolverError()    {}
func (e *AmbiguousUnionCommitWarning) IsWarning() bool { return true }
func (e *AmbiguousUnionCommitWarning) Span() ast.Span {
	return spanOf(e.prov, e.Union, e.site)
}
func (e *AmbiguousUnionCommitWarning) Related() []ast.Span { return nil }
func (e *AmbiguousUnionCommitWarning) Message() string {
	return fmt.Sprintf("ambiguous match against %s: committed %s, but %s would also match; annotate to disambiguate",
		describe(shownOr(e.shownUnion, e.Union)), describe(shownOr(e.shownCommitted, e.Committed)),
		describe(shownOr(e.shownAlternate, e.Alternate)))
}

// shownOr returns shown, the display copy a diagnostic carries for t, or t itself when
// shown is nil.
func shownOr(shown, t soltype.Type) soltype.Type {
	if shown != nil {
		return shown
	}
	return t
}

func (e *UnknownIdentifierError) Span() ast.Span      { return e.Ident.Span() }
func (e *UnknownIdentifierError) Related() []ast.Span { return nil }
func (e *UnknownIdentifierError) Message() string {
	return "Unknown identifier: " + e.Ident.Name
}

func (e *NamespaceUsedAsValueError) Span() ast.Span      { return e.Node.Span() }
func (e *NamespaceUsedAsValueError) Related() []ast.Span { return nil }
func (e *NamespaceUsedAsValueError) Message() string {
	return "Namespace used as a value: " + e.NS.Name
}

func (e *UnknownNamespaceMemberError) Span() ast.Span      { return e.Node.Span() }
func (e *UnknownNamespaceMemberError) Related() []ast.Span { return nil }
func (e *UnknownNamespaceMemberError) Message() string {
	return "Namespace " + e.NS.Name + " has no member: " + e.Name
}

func (e *DynamicNamespaceIndexError) Span() ast.Span      { return e.Index.Span() }
func (e *DynamicNamespaceIndexError) Related() []ast.Span { return nil }
func (e *DynamicNamespaceIndexError) Message() string {
	return "Namespace " + e.NS.Name + " can only be indexed by a constant string"
}

func (e *InvalidObjectKeyError) Span() ast.Span      { return e.Key.Span() }
func (e *InvalidObjectKeyError) Related() []ast.Span { return nil }
func (e *InvalidObjectKeyError) Message() string {
	return "Invalid object key: " + soltype.Print(e.KeyType)
}

func (e *UniqueSymbolPositionError) Span() ast.Span      { return e.Ann.Span() }
func (e *UniqueSymbolPositionError) Related() []ast.Span { return nil }
func (e *UniqueSymbolPositionError) Message() string {
	switch e.Position {
	case uniqueSymbolOnVar:
		return "A binding whose type is `unique symbol` must be declared with `val`."
	case uniqueSymbolOnField:
		return "A class field whose type is `unique symbol` must be `static` and `readonly`."
	case uniqueSymbolOnProperty:
		return "A property whose type is `unique symbol` must be `readonly`."
	default:
		return "A `unique symbol` type is only allowed on a `val` declaration, a `static readonly` class field, or a `readonly` property."
	}
}

func (e *InvalidTypeKeyError) Span() ast.Span      { return e.Key.Span() }
func (e *InvalidTypeKeyError) Related() []ast.Span { return nil }
func (e *InvalidTypeKeyError) Message() string {
	const msg = "A computed key in an object type must be a string literal, number literal, or unique symbol"
	if e.KeyType == nil {
		return msg
	}
	return msg + ", not " + soltype.Print(e.KeyType)
}

func (e *InvalidAssignmentTargetError) Span() ast.Span      { return e.Target.Span() }
func (e *InvalidAssignmentTargetError) Related() []ast.Span { return nil }
func (e *InvalidAssignmentTargetError) Message() string {
	return "Invalid assignment target: " + astKind(e.Target)
}

func (e *CannotAssignToImmutableError) Span() ast.Span { return e.Assign.Span() }
func (e *CannotAssignToImmutableError) Related() []ast.Span {
	// Point at the introducing declaration (the "declared immutable here" span) when
	// there is one — a `val`/`fn` decl or a parameter's pattern; a prelude binding
	// carries no source node, so the related list is then empty.
	if e.Decl == nil {
		return nil
	}
	return []ast.Span{e.Decl.Span()}
}
func (e *CannotAssignToImmutableError) Message() string {
	return "Cannot assign to immutable binding: " + e.Name
}

func (e *TooManyArgsError) Span() ast.Span { return e.Call.Span() }
func (e *TooManyArgsError) Related() []ast.Span {
	// Span() uses the call's own span and never derefs Callee; Related() does, so
	// guard a nil Callee (not produced by the parser, but possible in a hand-built
	// AST) to uphold the "never panic on malformed AST" guarantee.
	if e.Call.Callee == nil {
		return nil
	}
	return []ast.Span{e.Call.Callee.Span()}
}
func (e *TooManyArgsError) Message() string {
	return fmt.Sprintf("Too many arguments: expected at most %d, but got %d",
		len(e.Fn.Params), len(e.Call.Args))
}

func (e *NotEnoughArgsError) Span() ast.Span { return e.Call.Span() }
func (e *NotEnoughArgsError) Related() []ast.Span {
	if e.Call.Callee == nil {
		return nil
	}
	return []ast.Span{e.Call.Callee.Span()}
}
func (e *NotEnoughArgsError) Message() string {
	return fmt.Sprintf("Not enough arguments: expected at least %d, but got %d",
		requiredCount(e.Fn), len(e.Call.Args))
}

func (e *ExprWithoutTypeError) Span() ast.Span      { return e.Expr.Span() }
func (e *ExprWithoutTypeError) Related() []ast.Span { return nil }
func (e *ExprWithoutTypeError) Message() string {
	return fmt.Sprintf("internal error: the checker inferred no type for this %s; please report this as a bug", astKind(e.Expr))
}

func (e *UnsupportedNodeError) Span() ast.Span      { return e.Node.Span() }
func (e *UnsupportedNodeError) Related() []ast.Span { return nil }
func (e *UnsupportedNodeError) Message() string {
	return "Unsupported: " + astKind(e.Node)
}

func (e *OptionalChainAssignmentError) Span() ast.Span      { return e.Target.Span() }
func (e *OptionalChainAssignmentError) Related() []ast.Span { return nil }
func (e *OptionalChainAssignmentError) Message() string {
	return "cannot assign through an optional chain, since `?.` may short-circuit and leave no place to write"
}

func (e *UnsupportedFeatureError) Span() ast.Span      { return e.Node.Span() }
func (e *UnsupportedFeatureError) Related() []ast.Span { return nil }
func (e *UnsupportedFeatureError) Message() string {
	return "Unsupported: " + e.Feature
}

func (e *RegexTypeError) Span() ast.Span      { return e.Ann.Span() }
func (e *RegexTypeError) Related() []ast.Span { return nil }
func (e *RegexTypeError) Message() string {
	return "regex type " + e.Source + " " + e.Reason
}

// ShadowedAlternativeError fires on an alternative of a regex type that can never take part
// in a match, because an alternative before it always matches first. In `/^(?<A>a|ab).*$/`
// the `a` always wins, so `ab` is reported. It is a warning, since the type is well formed
// and only the alternative is dead.
//
//   - `Alt` is the dead alternative's source and `At` its span inside the annotation.
//   - `By` is the earlier alternative that matches first, and empty when only the earlier
//     alternatives together cover `Alt`.
type ShadowedAlternativeError struct {
	Alt string
	By  string
	At  ast.Span
}

func (*ShadowedAlternativeError) isSolverError()        {}
func (e *ShadowedAlternativeError) Span() ast.Span      { return e.At }
func (e *ShadowedAlternativeError) Related() []ast.Span { return nil }
func (e *ShadowedAlternativeError) IsWarning() bool     { return true }
func (e *ShadowedAlternativeError) Message() string {
	if e.By == "" {
		return "`" + e.Alt + "` can never match, because the alternatives before it always match first"
	}
	return "`" + e.Alt + "` can never match, because `" + e.By + "` before it always matches first"
}

func (e *BodyDeclNotAllowedError) Span() ast.Span      { return e.Decl.Span() }
func (e *BodyDeclNotAllowedError) Related() []ast.Span { return nil }
func (e *BodyDeclNotAllowedError) Message() string {
	return "Declaration not allowed in function body: " + astKind(e.Decl)
}

func (e *MissingInitializerError) Span() ast.Span      { return e.Decl.Span() }
func (e *MissingInitializerError) Related() []ast.Span { return nil }
func (e *MissingInitializerError) Message() string {
	if name, ok := varName(e.Decl); ok {
		return "Variable declaration requires an initializer: " + name
	}
	return "Variable declaration requires an initializer"
}

func (e *DuplicateDeclarationError) Span() ast.Span      { return e.Decl.Span() }
func (e *DuplicateDeclarationError) Related() []ast.Span { return []ast.Span{e.Previous.Span()} }
func (e *DuplicateDeclarationError) Message() string {
	return "Duplicate declaration: " + e.Name
}

func (e *NoMatchingOverloadError) Span() ast.Span { return e.Call.Span() }
func (e *NoMatchingOverloadError) Related() []ast.Span {
	if e.Call.Callee == nil {
		return nil
	}
	return []ast.Span{e.Call.Callee.Span()}
}
func (e *NoMatchingOverloadError) Message() string {
	var sb strings.Builder
	sb.WriteString("No matching overload for this call")
	for _, s := range e.Candidates {
		sb.WriteString("\n  ")
		sb.WriteString(renderScheme(s))
	}
	return sb.String()
}

func (e *UnannotatedRecursiveOverloadError) Span() ast.Span      { return e.Decl.Span() }
func (e *UnannotatedRecursiveOverloadError) Related() []ast.Span { return nil }
func (e *UnannotatedRecursiveOverloadError) Message() string {
	return "Overloaded function in a recursive group must annotate its parameters: " + e.Name
}

func (e *DuplicateOverloadError) Span() ast.Span      { return e.Decl.Span() }
func (e *DuplicateOverloadError) Related() []ast.Span { return []ast.Span{e.Previous.Span()} }
func (e *DuplicateOverloadError) Message() string {
	return "Overload arms must have distinguishable parameter types: " + e.Name
}

func (e *ScriptOverloadWithBodyError) Span() ast.Span      { return e.Decl.Span() }
func (e *ScriptOverloadWithBodyError) Related() []ast.Span { return []ast.Span{e.Previous.Span()} }
func (e *ScriptOverloadWithBodyError) Message() string {
	return "A script cannot overload a function declared with a body: " + e.Decl.Name.Name
}

func (e *AwaitOutsideAsyncError) Span() ast.Span { return e.Await.Span() }
func (e *AwaitOutsideAsyncError) Related() []ast.Span {
	// Point at the enclosing function (the one to make `async`) when there is one;
	// empty at module top-level.
	if e.EnclosingFn != nil {
		return []ast.Span{e.EnclosingFn.Span()}
	}
	return nil
}
func (e *AwaitOutsideAsyncError) Message() string {
	return "await can only be used inside an async function"
}

func (e *ReturnOutsideFunctionError) Span() ast.Span      { return e.Return.Span() }
func (e *ReturnOutsideFunctionError) Related() []ast.Span { return nil }
func (e *ReturnOutsideFunctionError) Message() string {
	return "return can only be used inside a function"
}

func (e *YieldOutsideGenError) Span() ast.Span { return e.Yield.Span() }
func (e *YieldOutsideGenError) Related() []ast.Span {
	// Point at the enclosing function (the one to mark `gen`) when there is one;
	// empty at module top-level, mirroring AwaitOutsideAsyncError.
	if e.EnclosingFn != nil {
		return []ast.Span{e.EnclosingFn.Span()}
	}
	return nil
}
func (e *YieldOutsideGenError) Message() string {
	if e.Yield.IsDelegate {
		return "yield from can only be used inside a generator function"
	}
	return "yield can only be used inside a generator function"
}

func (e *GenReturnNotGeneratorError) Span() ast.Span { return e.Return.Span() }
func (e *GenReturnNotGeneratorError) Related() []ast.Span {
	// Point at the enclosing gen function (the signature to fix). Guard a nil Fn to
	// uphold the "never panic on malformed AST" guarantee, even though inferFunc
	// always supplies the function node.
	if e.Fn == nil {
		return nil
	}
	return []ast.Span{e.Fn.Span()}
}
func (e *GenReturnNotGeneratorError) Message() string {
	if e.Async {
		return "async generator function return type must be an AsyncGenerator; write AsyncGenerator<...>"
	}
	return "generator function return type must be a Generator; write Generator<...>"
}

func (e *ForAwaitOutsideAsyncError) Span() ast.Span { return e.Loop.Span() }
func (e *ForAwaitOutsideAsyncError) Related() []ast.Span {
	// Point at the enclosing function to mark `async` when there is one; empty at
	// module top-level, mirroring AwaitOutsideAsyncError.
	if e.EnclosingFn != nil {
		return []ast.Span{e.EnclosingFn.Span()}
	}
	return nil
}
func (e *ForAwaitOutsideAsyncError) Message() string {
	return "for await can only be used inside an async function"
}

func (e *NotIterableError) Span() ast.Span      { return e.Iterable.Span() }
func (e *NotIterableError) Related() []ast.Span { return nil }
func (e *NotIterableError) Message() string {
	if e.Await {
		return describe(e.Type) + " is not an async iterable"
	}
	return describe(e.Type) + " is not iterable"
}

func (e *AsyncReturnNotPromiseError) Span() ast.Span { return e.Return.Span() }
func (e *AsyncReturnNotPromiseError) Related() []ast.Span {
	// Point at the enclosing async function (the signature to fix). Guard a nil Fn
	// to uphold the "never panic on malformed AST" guarantee, even though inferFunc
	// always supplies the function node.
	if e.Fn == nil {
		return nil
	}
	return []ast.Span{e.Fn.Span()}
}
func (e *AsyncReturnNotPromiseError) Message() string {
	return "async function return type must be a Promise; write Promise<...> or Promise<_>"
}

func (e *AsyncThrowsClauseError) Span() ast.Span { return e.Throws.Span() }
func (e *AsyncThrowsClauseError) Related() []ast.Span {
	// Point at the enclosing async function (the signature to fix), guarding a nil Fn
	// the way AsyncReturnNotPromiseError does.
	if e.Fn == nil {
		return nil
	}
	return []ast.Span{e.Fn.Span()}
}
func (e *AsyncThrowsClauseError) Message() string {
	return "async function cannot have a throws clause; declare the rejection type in the return type as Promise<..., E> or Promise<_, _>"
}

func (e *CannotConstrainError) Message() string {
	sub, super := shownOr(e.shownSub, e.Sub), shownOr(e.shownSuper, e.Super)
	msg, ok := describeMemberMismatch(e.wantMember, e.gotMember)
	switch {
	case ok:
	case e.unionMismatch != nil:
		msg = e.unionMismatch.message()
	case e.isObjectUnion:
		msg = fmt.Sprintf("cannot constrain %s <: %s",
			soltype.PrintElided(sub, describeMaxDepth), soltype.PrintElided(super, describeMaxDepth))
	default:
		msg = fmt.Sprintf("cannot constrain %s <: %s", describe(sub), describe(super))
	}
	if e.commitUnion != nil {
		// An earlier value committed the e.commitVar branch of e.commitUnion, pinning that
		// var. This later use forces an incompatible bound onto the same var, so the
		// breadcrumb names the union choice that caused the conflict.
		msg += fmt.Sprintf("; %s was committed to a branch of %s by an earlier match, so it cannot also satisfy %s",
			describe(e.commitVar), describe(e.commitUnion), describe(e.Super))
	}
	return msg
}

// describeMemberMismatch renders how an object source fails the member want of an object target.
// got is the member the source declares in its place, or nil when it declares none. For the
// target `{(n: number) -> string}`:
//
//   - `{}` gives "object is missing a call signature".
//   - `{new (n: number) -> string}` gives "object declares a construct signature, not a call
//     signature".
//
// ok is false when want is nil. It is also false when both members are of one kind, since the
// kind is then not what differs.
func describeMemberMismatch(want, got soltype.ObjTypeElem) (msg string, ok bool) {
	if want == nil {
		return "", false
	}
	wantKind := memberKind(want)
	if got == nil {
		return "object is missing " + wantKind, true
	}
	gotKind := memberKind(got)
	if gotKind == wantKind {
		return "", false
	}
	if name := soltype.ObjElemName(want); name != "" {
		return fmt.Sprintf("object declares member `%s` as %s, not %s", soltype.DisplayMemberName(name), gotKind, wantKind), true
	}
	return fmt.Sprintf("object declares %s, not %s", gotKind, wantKind), true
}

// memberKind names the kind of an object member with its article, such as "a method". Unlike
// memberForm it leaves out the member's modifiers and receiver.
func memberKind(elem soltype.ObjTypeElem) string {
	switch elem.(type) {
	case *soltype.PropertyElem:
		return "a property"
	case *soltype.MethodElem:
		return "a method"
	case *soltype.GetterElem:
		return "a getter"
	case *soltype.SetterElem:
		return "a setter"
	case *soltype.CallableElem:
		return "a call signature"
	case *soltype.ConstructorElem:
		return "a construct signature"
	}
	return "a member"
}

func (e *FuncArityMismatchError) Message() string {
	return fmt.Sprintf("cannot constrain function of %s <: function of %s",
		describeArity(e.SubLo, e.SubHi), describeArity(e.SuperLo, e.SuperHi))
}

// describeArity renders one accept-set as prose. A single-point range is "arity 2", an open
// one is "arity 1 or more", and a proper range is "arity 1 to 3".
func describeArity(lo, hi int) string {
	switch {
	case hi == unboundedArity:
		return fmt.Sprintf("arity %d or more", lo)
	case lo == hi:
		return fmt.Sprintf("arity %d", lo)
	default:
		return fmt.Sprintf("arity %d to %d", lo, hi)
	}
}

func (e *TupleLengthMismatchError) Message() string {
	return fmt.Sprintf("cannot constrain tuple of length %d <: tuple of length %d",
		len(e.Sub.Elems), len(e.Super.Elems))
}

func (e *SpreadNotTupleError) Span() ast.Span      { return e.Spread.Span() }
func (e *SpreadNotTupleError) Related() []ast.Span { return nil }
func (e *SpreadNotTupleError) Message() string {
	return "cannot spread " + describe(e.Operand) + " into a tuple"
}

func (e *SpreadOperandNotListError) Span() ast.Span      { return e.Spread.Span() }
func (e *SpreadOperandNotListError) Related() []ast.Span { return nil }
func (e *SpreadOperandNotListError) Message() string {
	return "cannot spread " + e.operandName() + " into a tuple"
}

// operandName renders the operand the way the source wrote it. A bare reference is
// named as written, so an unbounded `<T>` reads as `T` rather than as the variable
// `T` resolved to. Anything else is described from its resolved type, which is what
// the tuple-literal form does.
func (e *SpreadOperandNotListError) operandName() string {
	if ref, isRef := e.Spread.Value.(*ast.TypeRefTypeAnn); isRef && len(ref.TypeArgs) == 0 {
		return ast.QualIdentToString(ref.Name)
	}
	return describe(e.Operand)
}

func (e *InexactTupleSpreadError) Span() ast.Span      { return e.Spread.Span() }
func (e *InexactTupleSpreadError) Related() []ast.Span { return nil }
func (e *InexactTupleSpreadError) Message() string {
	return "cannot spread an inexact tuple except as the last element"
}

func (e *SpreadNotObjectError) Span() ast.Span      { return e.Spread.Span() }
func (e *SpreadNotObjectError) Related() []ast.Span { return nil }
func (e *SpreadNotObjectError) Message() string {
	return "cannot spread " + describe(e.Operand) + " into an object"
}

func (e *MissingPropertyError) Message() string {
	if e.found != nil {
		if want, ok := e.Super.Prop(e.Name); ok {
			if msg, ok := describeMemberMismatch(want, e.found); ok {
				return msg
			}
		}
	}
	return "object is missing property: " + soltype.DisplayMemberName(e.Name)
}

func (e *InexactIntoExactError) Message() string {
	return "cannot constrain inexact object <: exact object"
}

func (e *InexactTupleIntoExactError) Message() string {
	return "cannot constrain inexact tuple <: exact tuple"
}

func (e *ExtraPropertyError) Message() string {
	return "object has extra property: " + soltype.DisplayMemberName(e.Name)
}

func (e *ExtraElementError) Message() string {
	return "tuple has extra element at index " + strconv.Itoa(e.Index)
}

func (e *OptionalPropertyError) Message() string {
	return "object property is optional but required: " + soltype.DisplayMemberName(e.Name)
}

func (e *UnknownObjectKeyError) Message() string {
	if soltype.IsSymbolMemberName(e.Key) {
		return fmt.Sprintf("object %s has no property %s", soltype.Print(e.Object), soltype.DisplayMemberName(e.Key))
	}
	return fmt.Sprintf("object %s has no property %q", soltype.Print(e.Object), e.Key)
}

func (e *TupleIndexOutOfRangeError) Message() string {
	return fmt.Sprintf("index %s is out of range for tuple %s",
		strconv.FormatFloat(e.Index, 'f', -1, 64), soltype.Print(e.Tuple))
}

func (e *RequiredUncountableKeysError) Message() string {
	keys := describe(e.Mapped.Keys)
	fixed := &soltype.MappedElem{
		Key: e.Mapped.Key, Keys: e.Mapped.Keys, Value: e.Mapped.Value,
		Optional: soltype.ModAdd, Readonly: e.Mapped.Readonly,
	}
	return fmt.Sprintf("no object has a field at every key of %s, so %s is uninhabited; write %s instead",
		keys, describeMapped(e.Mapped), describeMapped(fixed))
}

func (e *IndexSignatureKeyError) Message() string {
	sigs := e.Object.IndexSignatures()
	accepted := make([]string, len(sigs))
	for i, sig := range sigs {
		accepted[i] = describe(sig.Keys)
	}
	return fmt.Sprintf("index signature of %s accepts a key of type %s, not %s",
		soltype.Print(e.Object), strings.Join(accepted, " or "), describe(e.Index))
}

func (e *NoIndexSignatureError) Message() string {
	return fmt.Sprintf("object %s has no index signature to read a key of type %s",
		soltype.Print(e.Object), describe(e.Index))
}

func (e *ExactNonFinalClassError) Message() string {
	name := soltype.Print(e.Class)
	return fmt.Sprintf("class %s is not final, so a subclass instance may carry members %s does not "+
		"declare and Exact<%s> cannot close it; declare %s as `final` instead",
		name, name, name, name)
}

func (e *TemplateLitTooComplexError) Message() string {
	return fmt.Sprintf("template literal type %s is too complex to reduce; it expands to more than %d members",
		soltype.Print(e.Template), maxTemplateLitCombinations)
}

func (e *MutabilityMismatchError) Message() string {
	return fmt.Sprintf("cannot constrain immutable %s <: mutable %s",
		describeBorrowInner(e.Sub.Inner), describeBorrowInner(e.Super.Inner))
}

func (e *ClassIntoExactObjectError) Message() string {
	return fmt.Sprintf("cannot constrain class %s <: exact object", describe(e.Sub))
}

func (e *StructuralIntoClassError) Message() string {
	return fmt.Sprintf("cannot constrain object <: class %s", describe(e.Super))
}

func (e *ImplementsClassError) Message() string {
	return fmt.Sprintf("`%s` is a class, and only a `declare class` may name a class in `implements`. Implement an interface instead.", e.Name)
}

func (e *NonClassSuperError) Message() string {
	return fmt.Sprintf("`%s` does not name a class and cannot be extended or implemented.", e.Name)
}

func (e *CannotExtendFinalClassError) Message() string {
	return fmt.Sprintf("Cannot extend `%s`; it is a final class and has no subclasses.", e.Name)
}

func (e *VarianceMismatchError) Message() string {
	msg := fmt.Sprintf("type parameter `%s` is declared %s but is actually %s",
		e.Name, e.Declared, e.Inferred)
	if e.LowerBounded != "" {
		msg += fmt.Sprintf("; a lower-bounded binder, `%s`, moves `%s` out of the input position",
			e.LowerBounded, e.Name)
	}
	return msg
}

func (e *TypeParamNotProducibleError) Message() string {
	return fmt.Sprintf("the body forces type parameter `%s` to `%s`, so it cannot stand for an arbitrary type",
		e.Name, describe(e.Floor))
}

func (e *ConflictingImplementedMemberError) Message() string {
	return fmt.Sprintf("class `%s` implements `%s` and `%s`, which declare `%s` differently: `%s` and `%s`",
		e.Class, e.First, e.Second, soltype.DisplayMemberName(e.Member), soltype.Print(e.FirstMember), soltype.Print(e.SecondMember))
}

func (e *ClassDoesNotImplementInterfaceError) Message() string {
	if e.Reason == "missing" {
		return fmt.Sprintf("Class '%s' does not implement interface '%s': missing member '%s'",
			e.Class, e.Interface, e.Member)
	}
	return fmt.Sprintf("Class '%s' does not implement interface '%s': member '%s' %s",
		e.Class, e.Interface, e.Member, e.Reason)
}

func (e *IncompatibleOverrideError) Message() string {
	return fmt.Sprintf("class `%s` redeclares inherited member `%s` with %s `%s`, which is not compatible with `%s` declared by `%s`",
		e.Class, soltype.DisplayMemberName(e.Member), e.Position, soltype.Print(e.SubType), soltype.Print(e.SuperType), e.SuperClass)
}

func (e *OverrideFormMismatchError) Message() string {
	return fmt.Sprintf("class `%s` redeclares inherited member `%s` as %s, but `%s` declares it as %s",
		e.Class, soltype.DisplayMemberName(e.Member), e.Form, e.SuperClass, e.SuperForm)
}

// describeBorrowInner renders the pointee of a borrow for a diagnostic. An immutable
// field read routes its result through a fresh field-read variable (fieldReadBorrow),
// so the borrow's inner can be an inference variable whose raw `t{N}` name means
// nothing to a user. When it is, resolve it to a concrete bound so the message names
// the actual shape — `immutable object`, not `immutable t3`. Prefer a lower bound, the
// value that flowed in; fall back to an upper bound, then to the type parameter the variable
// was read from, then to the bare variable. A rigid type parameter renders under its own name.
//
// A bound that borrows the variable itself is not resolved, since rendering it reaches
// the same variable again. Such a bound renders the variable bare.
func describeBorrowInner(t soltype.Type) string {
	if v, ok := t.(*soltype.TypeVarType); ok && v.Rigid == nil {
		if b, ok := concreteBoundOf(v); ok && !borrowsVar(b, v) {
			return describe(b)
		}
		if param := typeParamBelow(v, set.NewSet[*soltype.TypeVarType]()); param != nil {
			return describe(param)
		}
	}
	return describe(t)
}

// typeParamBelow returns the first rigid type parameter reached from v through the variables
// among its lower bounds, or nil when there is none. seen holds the variables already visited.
func typeParamBelow(v *soltype.TypeVarType, seen set.Set[*soltype.TypeVarType]) *soltype.TypeVarType {
	if v.Rigid != nil {
		return v
	}
	if seen.Contains(v) {
		return nil
	}
	seen.Add(v)
	for _, b := range v.LowerBounds {
		if below, isVar := b.(*soltype.TypeVarType); isVar {
			if param := typeParamBelow(below, seen); param != nil {
				return param
			}
		}
	}
	return nil
}

// borrowsVar reports whether t is a borrow whose inner is v.
func borrowsVar(t soltype.Type, v *soltype.TypeVarType) bool {
	ref, ok := t.(*soltype.RefType)
	return ok && ref.Inner == soltype.RefInner(v)
}

// concreteBoundOf returns a non-variable bound of v, preferring lower bounds, or
// ok=false when every bound is itself a variable or v has none. It never recurses
// through a variable bound, so it cannot loop on a cyclic bound graph.
func concreteBoundOf(v *soltype.TypeVarType) (soltype.Type, bool) {
	for _, b := range v.LowerBounds {
		if _, isVar := b.(*soltype.TypeVarType); !isVar {
			return b, true
		}
	}
	for _, b := range v.UpperBounds {
		if _, isVar := b.(*soltype.TypeVarType); !isVar {
			return b, true
		}
	}
	return nil, false
}

func (e *BorrowEscapeError) Message() string {
	// describe renders a borrow without its `&`, so the prefix is added here. Without it
	// `&Array<number>` flowing into `Array<number>` would print the same type twice.
	return fmt.Sprintf("cannot use borrowed &%s as owned %s", describe(e.Sub), describe(e.Super))
}

// Span covers the `mut` keyword alone, which is the part the message asks the user to move.
func (e *OwnedMutTypeError) Span() ast.Span {
	span := e.Ann.Span()
	span.End.Offset = span.Start.Offset + len("mut")
	return span
}
func (e *OwnedMutTypeError) Related() []ast.Span { return nil }
func (e *OwnedMutTypeError) Message() string {
	return "`mut` is not allowed in an owned type; the binding that owns a value decides whether it is mutable, so write `mut` on the binding, as in `mut p: T` or `val mut x: T`, or write `&mut T` for a mutable borrow"
}

func (e *SharedAwaitIntoMutError) Span() ast.Span      { return e.Await.Span() }
func (e *SharedAwaitIntoMutError) Related() []ast.Span { return nil }
func (e *SharedAwaitIntoMutError) Message() string {
	return fmt.Sprintf("cannot bind the value '%s' settles to with `mut`, since awaiting '%s' again yields the same value; await a call that makes a new promise instead", e.Source, e.Source)
}

func (e *ImmutableBindingError) Span() ast.Span { return spanOfNode(e.Site) }
func (e *ImmutableBindingError) Related() []ast.Span {
	if e.Decl == nil {
		return nil
	}
	return []ast.Span{e.Decl.Span()}
}
func (e *ImmutableBindingError) Message() string {
	if e.Unmovable {
		return fmt.Sprintf("cannot mutate '%s': a call moves its argument only into a parameter typed as an object, tuple, or class, so `mut` has no effect on this one; annotate it as `mut %s: T` with such a type, or as `%s: &mut T`", e.Name, e.Name, e.Name)
	}
	if e.Foreign {
		return fmt.Sprintf("cannot mutate '%s' because its binding is immutable; the standard library declares it without `mut`", e.Name)
	}
	return fmt.Sprintf("cannot mutate '%s' because its binding is immutable; declare it as `%s`", e.Name, e.Fix)
}

func (e *ReadonlyFieldError) Span() ast.Span      { return spanOfNode(e.site) }
func (e *ReadonlyFieldError) Related() []ast.Span { return nil }
func (e *ReadonlyFieldError) Message() string {
	return fmt.Sprintf("cannot assign to '%s' because it is a readonly property", soltype.DisplayMemberName(e.Field))
}

func (e *UnionFieldWriteError) Span() ast.Span      { return spanOfNode(e.Target) }
func (e *UnionFieldWriteError) Related() []ast.Span { return nil }
func (e *UnionFieldWriteError) Message() string {
	receiver := writtenPlaceName(e.Receiver, "the receiver")
	target := writtenPlaceName(e.Target, soltype.DisplayMemberName(e.Field))
	fix := fmt.Sprintf("narrow '%s' with a `match` and write through the narrowed binding", receiver)
	member := soltype.Print(e.Member)
	return fmt.Sprintf(
		"cannot assign %s to '%s', since '%s' may hold %s '%s', whose '%s' is %s; %s",
		soltype.Print(e.Source), target, receiver, indefiniteArticle(member), member,
		soltype.DisplayMemberName(e.Field), soltype.Print(e.FieldType), fix,
	)
}

// indefiniteArticle returns "an" when name starts with a vowel letter and "a" otherwise, so a
// message reads "an 'A'" and "a 'B'".
func indefiniteArticle(name string) string {
	if name != "" && strings.ContainsRune("AEIOUaeiou", rune(name[0])) {
		return "an"
	}
	return "a"
}

func (e *RaisingGetterPropertyError) Span() ast.Span      { return spanOfNode(e.site) }
func (e *RaisingGetterPropertyError) Related() []ast.Span { return nil }
func (e *RaisingGetterPropertyError) Message() string {
	name := soltype.DisplayMemberName(e.Name)
	return fmt.Sprintf("the getter `%s` can throw `%s`, which the property `%s: %s` cannot",
		name, describe(e.Throws), name, describe(e.Prop))
}

func (e *ReadonlyFieldSubtypeError) Span() ast.Span      { return spanOfNode(e.site) }
func (e *ReadonlyFieldSubtypeError) Related() []ast.Span { return nil }
func (e *ReadonlyFieldSubtypeError) Message() string {
	return fmt.Sprintf("readonly field '%s' cannot satisfy a writable field requirement", soltype.DisplayMemberName(e.Field))
}

// describe renders a RAW, uncoalesced type for in-flight error messages (t0,
// function, number). Distinct from soltype.Print, which renders coalesced
// output as user-facing Escalier syntax (see m1-implementation-plan §2.2). It
// lives in solver because it walks bound-carrying variables, and its wording
// matches the spike's verbatim so test assertions stay stable.
// describeMapped renders a mapped member in describe's raw mid-constrain form, so a rejected
// constraint over a symbolic mapped type names it in full rather than the default `?`. It picks
// between the shorthand and the long form on the same rule soltype's printMapped uses, so one member
// reads the same in a diagnostic as it does in a printed type. The enclosing object supplies the
// braces and any trailing `...`.
//
// The modifiers render too, because equalObjElem reads them when it decides whether two inert mapped
// members are equal. Omitting one lets a rejection print both sides identically, so
// `{[K: keyof T]: T[K]}` against its `?`-adding twin would read as a type failing to satisfy itself.
func describeMapped(t *soltype.MappedElem) string {
	out := ""
	switch t.Readonly {
	case soltype.ModAdd:
		out += "readonly "
	case soltype.ModRemove:
		out += "-readonly "
	case soltype.ModNone:
	}
	shorthand := soltype.MappedShorthandForm(t)
	if shorthand {
		out += "[" + t.Key.Name + ": " + describe(t.Keys) + "]"
		out += soltype.ShorthandOptionalMarker(t.Optional)
	} else {
		out += "[" + describe(t.Name) + "]"
		switch t.Optional {
		case soltype.ModAdd:
			out += "+?"
		case soltype.ModRemove:
			out += "-?"
		case soltype.ModNone:
		}
	}
	out += ": " + describe(t.Value)
	if !shorthand {
		out += " for " + t.Key.Name + " in " + describe(t.Keys)
	}
	if t.Check != nil && t.Extends != nil {
		out += " if " + describe(t.Check) + " : " + describe(t.Extends)
	}
	return out
}

// describeMaxDepth bounds how deep describe renders a nominal reference's type arguments before
// PrintElided replaces the rest with an ellipsis. A reduction can leave a residual whose alias
// argument is far larger than any type the source wrote, and rendering that in full buries the
// diagnostic. Grounding a chain of aliases that each spread the one below them twice is the shape
// that reaches that size; see maxExpandKeyChars.
//
// Three levels render every message the test suite asserts in full, so four leaves one level of
// headroom over what a hand-written annotation reaches. An ordinary diagnostic is therefore
// unaffected and only a machine-grown argument elides.
const describeMaxDepth = 4

func describe(t soltype.Type) string {
	switch t := t.(type) {
	case *soltype.PrimType:
		return primName(t.Prim)
	case *soltype.LitType:
		switch l := t.Lit.(type) {
		case *soltype.StrLit:
			return strconv.Quote(l.Value)
		case *soltype.NumLit:
			// JavaScript numbers are IEEE 754 doubles, and NumLit.Value is a
			// float64, so render at 64-bit precision — bitSize 32 would round
			// through float32 and misrender values beyond float32's range/mantissa
			// (e.g. 0.123456789, 16777217). Note codegen/printer.go still uses
			// bitSize 32 here, which is the same latent bug on the emit path.
			return strconv.FormatFloat(l.Value, 'f', -1, 64)
		case *soltype.BoolLit:
			return strconv.FormatBool(l.Value)
		}
		return "?"
	case *soltype.FuncType:
		return "function"
	case *soltype.TupleType:
		if tupleHasSpread(t) {
			// A tuple carrying an unreduced `...P` spread renders structurally so a rejected
			// constraint names it `[...t1, number]` rather than the bare nominal "tuple". A plain
			// tuple stays nominal, since spelling out every element would be verbose.
			parts := make([]string, 0, len(t.Elems)+1)
			for _, el := range t.Elems {
				parts = append(parts, describe(el))
			}
			if t.Inexact {
				parts = append(parts, "...")
			}
			return "[" + strings.Join(parts, ", ") + "]"
		}
		return "tuple"
	case *soltype.ObjectType:
		if !soltype.HasResidualElem(t.Elems) {
			return "object"
		}
		// A residual object renders structurally like the KeyofType arm, so a rejected constraint
		// reads `{...t1, x: number}` rather than the nominal `object`. A spread element shows `...`
		// over its raw mid-constrain operand, a property shows `name: <type>`, and a mapped member
		// shows the surface form describeMapped builds. No other member kind appears in a residual.
		parts := make([]string, 0, len(t.Elems)+1)
		for _, e := range t.Elems {
			switch e := e.(type) {
			case *soltype.SpreadElem:
				parts = append(parts, "..."+describe(e.Type))
			case *soltype.PropertyElem:
				parts = append(parts, e.Name+": "+describe(e.Type))
			case *soltype.MappedElem:
				parts = append(parts, describeMapped(e))
			}
		}
		if t.Inexact {
			// A trailing `...` marks the residual inexact, matching soltype.Print and the UnionType
			// arm so a diagnostic naming the spread reads `{...t1, ...}`.
			parts = append(parts, "...")
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *soltype.ClassType:
		// A class instance renders nominally under its display name, `Point` or
		// `Box<number>`, so a diagnostic naming it matches the printer's surface form.
		return soltype.PrintElided(t, describeMaxDepth)
	case *soltype.AliasType:
		// An alias reference renders under its own name, `Point` or `Box<number>`, so a
		// diagnostic naming it matches the printer's surface form rather than the expanded
		// body the constraint actually compares.
		return soltype.PrintElided(t, describeMaxDepth)
	case *soltype.GeneratorType:
		// Rendered structurally rather than under a bare name, so a rejected constraint
		// names the slot types, `Generator<number, undefined, never>`. The slots are
		// compact and say what failed, where a function or tuple spelled out would be
		// verbose, which is why those stay nominal. The raise type joins them only when
		// the generator can raise, matching the printer.
		slots := describe(t.Yield) + ", " + describe(t.Ret) + ", " + describe(t.Next)
		if t.Raises() {
			slots += ", " + describe(t.Throws)
		}
		return t.Name() + "<" + slots + ">"
	case *soltype.KeyofType:
		// A `keyof` residual renders structurally, recursing like the generator arm, so a
		// rejected constraint names it `keyof <operand>` rather than the default `?`. The
		// operand renders in describe's raw mid-constrain form, so a type-variable operand
		// shows as `t1`, not the coalesced printer's param name. describe is the second
		// per-node type renderer beside soltype.Print; both carry the residual, so a later
		// operator node must add an arm here as well as there.
		return "keyof " + describe(t.Operand)
	case *soltype.IndexType:
		// A `T[K]` residual renders structurally, recursing like the keyof arm, so a rejected
		// constraint names it `<target>[<index>]` rather than the default `?`. Both operands
		// render in describe's raw mid-constrain form.
		return describe(t.Target) + "[" + describe(t.Index) + "]"
	case *soltype.TypeofType:
		// A `typeof` query names the value it references, matching the printer. constrain
		// unwraps it to the resolved type before comparing, so a diagnostic rarely names the
		// query itself, but a rejected bound that still carries it reads `typeof x`.
		return "typeof " + t.Ident
	case *soltype.CondType:
		// A conditional residual renders structurally as the surface syntax, recursing like the
		// keyof arm, so a rejected constraint over a symbolic conditional names it in full rather
		// than the default `?`. Every operand renders in describe's raw mid-constrain form.
		return "if " + describe(t.Check) + " : " + describe(t.Extends) +
			" { " + describe(t.Then) + " } else { " + describe(t.Else) + " }"
	case *soltype.InferType:
		// An `infer U` binder renders with its keyword and a reference to the name renders bare, the
		// same split the printer makes, so a rejected constraint over a conditional carrying a
		// capture reads the way the source wrote it.
		if t.Binder {
			return "infer " + t.Name
		}
		return t.Name
	case *soltype.MappedKeyType:
		// A mapped type's key variable renders as its bare name, matching the printer, so a rejected
		// constraint over a symbolic mapped type reads the way the source wrote it.
		return t.Name
	case *soltype.RestSpreadType:
		// A `...P` spread element renders `...` over its operand, reached in place when the
		// enclosing spread-carrying TupleType arm above describes its elements. The operand renders
		// in describe's raw mid-constrain form.
		return "..." + describe(t.Operand)
	case *soltype.TemplateLitType:
		// A template literal residual renders `q0${i0}…qn` structurally, recursing like the
		// keyof arm, so a rejected constraint names it the way the source wrote it. Each
		// interpolation renders in describe's raw mid-constrain form.
		var b strings.Builder
		b.WriteString("`")
		for i, quasi := range t.Quasis {
			b.WriteString(quasi)
			if i < len(t.Interps) {
				b.WriteString("${" + describe(t.Interps[i]) + "}")
			}
		}
		b.WriteString("`")
		return b.String()
	case *soltype.StringIntrinsicType:
		// An intrinsic string-operator residual renders `Uppercase<operand>` structurally, recursing
		// like the keyof arm. The operand renders in describe's raw mid-constrain form.
		return t.Kind.String() + "<" + describe(t.Operand) + ">"
	case *soltype.ExactnessType:
		// An exactness residual renders `Exact<operand>` structurally, recursing like the keyof arm.
		// The operand renders in describe's raw mid-constrain form.
		return t.Kind.String() + "<" + describe(t.Operand) + ">"
	case *soltype.RecursiveType:
		// A μ-knot renders `μX0.<body>`, recursing like the keyof arm, so a rejected constraint over
		// a recursive type says so instead of falling to the default `?`. The body renders in
		// describe's nominal form, so a knot over an object reads `μX0.object` and the binder's name
		// has nothing referring back to it. Naming the recursion is the point here. The coalesced
		// printer is what renders the fields.
		return "μ" + t.Binder.DisplayName() + "." + describe(t.Body)
	case *soltype.RecursiveVarType:
		// A reference to the enclosing knot's binder renders as that binder's name. It is reachable
		// through a body describe does render structurally, such as a tuple or a union.
		return t.DisplayName()
	case *soltype.RefType:
		// A borrow renders with its `mut` prefix over the nominal inner (`mut object`),
		// recursing like the Promise arm. Neither the `&` nor the lifetime is rendered.
		// A raw `'l{id}` in a diagnostic is noise. A message that has to tell a borrow
		// from an owned value adds the `&` itself, as BorrowEscapeError.Message does.
		prefix := ""
		if t.Mut {
			prefix = "mut "
		}
		return prefix + describeBorrowInner(t.Inner)
	case *soltype.NullType:
		return "null"
	case *soltype.UndefinedType:
		return "undefined"
	case *soltype.NeverType:
		return "never"
	case *soltype.UnknownType:
		return "unknown"
	case *soltype.FunctionTopType:
		return "function"
	case *soltype.ErrorType:
		return "error"
	case *soltype.UnionType:
		return joinDescribe(t.Types, " | ")
	case *soltype.IntersectionType:
		return joinDescribe(t.Types, " & ")
	case *soltype.NegationType:
		// A complement renders `~T` over the nominal inner, recursing like the union and
		// intersection arms. A union or intersection operand is parenthesized, since its `|`
		// or `&` would otherwise bind past the `~` and `~number | string` reads back as
		// `(~number) | string`. Every other operand renders as one word or a delimited form,
		// so none can run on. Giving describe the precedence data Print already has is #1092.
		inner := describe(t.Inner)
		switch t.Inner.(type) {
		case *soltype.UnionType, *soltype.IntersectionType:
			return "~(" + inner + ")"
		}
		return "~" + inner
	case *soltype.TypeVarType:
		// A rigid parameter renders under its source name, as its skolem does.
		if t.Rigid != nil {
			return t.Rigid.Name
		}
		return "t" + strconv.Itoa(t.ID)
	case *soltype.SkolemType:
		// A skolem renders under its source parameter name, so a rejected `return 5`
		// against `fn <T>(x: T) -> T` reads `cannot constrain 5 <: T`.
		return t.Name
	case *soltype.UniqueSymbolType:
		// A rejected pair of symbols reads under the same form the printer gives, so the
		// ids that tell them apart are what a reader compares. Without this arm both sides
		// render `?` and the message says nothing about which symbols were involved.
		return soltype.Print(t)
	case *soltype.RegexType:
		return t.Source
	}
	return "?"
}

func joinDescribe(types []soltype.Type, sep string) string {
	parts := make([]string, len(types))
	for i, t := range types {
		parts[i] = describe(t)
	}
	return strings.Join(parts, sep)
}

// primName maps a Prim to the surface name used in raw error messages.
func primName(p soltype.Prim) string {
	switch p {
	case soltype.NumPrim:
		return "number"
	case soltype.StrPrim:
		return "string"
	case soltype.BoolPrim:
		return "boolean"
	case soltype.SymPrim:
		return "symbol"
	case soltype.BigIntPrim:
		return "bigint"
	}
	return "?"
}

// primOf maps a Lit concrete to the Prim it is a literal of: *NumLit -> NumPrim,
// *StrLit -> StrPrim, *BoolLit -> BoolPrim. Used by the LitType <: PrimType arm
// of constrain (a literal is a subtype of its primitive).
func primOf(lit soltype.Lit) soltype.Prim {
	switch lit.(type) {
	case *soltype.NumLit:
		return soltype.NumPrim
	case *soltype.StrLit:
		return soltype.StrPrim
	case *soltype.BoolLit:
		return soltype.BoolPrim
	}
	panic(fmt.Sprintf("primOf: unhandled Lit %T", lit))
}

// SuperOutsideConstructorError fires on a `super(…)` written outside a constructor body.
// The call runs the superclass constructor, which only makes sense while an instance is
// being constructed. Node is the call.
type SuperOutsideConstructorError struct{ Node ast.Node }

// SuperWithoutSuperclassError fires on a `super(…)` in the constructor of a class that
// declares no `extends` clause, so there is no superclass constructor to run. Node is the
// call.
type SuperWithoutSuperclassError struct{ Node ast.Node }

// MissingSuperCallError fires when a subclass constructor never runs its superclass's. The
// members the class inherits do not exist until it does. Class is the superclass and Node
// the constructor.
type MissingSuperCallError struct {
	Class string
	Node  ast.Node
}

// MultipleSuperCallsError fires on a `super(…)` that some path reaches with the superclass
// constructor already run. The superclass constructor runs once per instance. Node is the
// surplus call.
type MultipleSuperCallsError struct{ Node ast.Node }

// ConditionalSuperCallError fires when a constructor calls `super(…)` on some paths through
// its body but not all, such as a call in an `if` with no `else`. Class is the superclass and
// Node the constructor.
type ConditionalSuperCallError struct {
	Class string
	Node  ast.Node
}

// SuperCallAfterSelfError fires when a constructor mentions `self` at a point some reaching
// path has not yet run its superclass's constructor, so it reads or writes members that may
// not exist. Node is the mention of `self`.
type SuperCallAfterSelfError struct{ Node ast.Node }

func (*SuperOutsideConstructorError) isSolverError() {}
func (*SuperWithoutSuperclassError) isSolverError()  {}
func (*MissingSuperCallError) isSolverError()        {}
func (*MultipleSuperCallsError) isSolverError()      {}
func (*ConditionalSuperCallError) isSolverError()    {}
func (*SuperCallAfterSelfError) isSolverError()      {}

func (e *SuperOutsideConstructorError) Span() ast.Span      { return spanOfNode(e.Node) }
func (e *SuperOutsideConstructorError) Related() []ast.Span { return nil }
func (e *SuperWithoutSuperclassError) Span() ast.Span       { return spanOfNode(e.Node) }
func (e *SuperWithoutSuperclassError) Related() []ast.Span  { return nil }
func (e *MissingSuperCallError) Span() ast.Span             { return spanOfNode(e.Node) }
func (e *MissingSuperCallError) Related() []ast.Span        { return nil }
func (e *MultipleSuperCallsError) Span() ast.Span           { return spanOfNode(e.Node) }
func (e *MultipleSuperCallsError) Related() []ast.Span      { return nil }
func (e *ConditionalSuperCallError) Span() ast.Span         { return spanOfNode(e.Node) }
func (e *ConditionalSuperCallError) Related() []ast.Span    { return nil }
func (e *SuperCallAfterSelfError) Span() ast.Span           { return spanOfNode(e.Node) }
func (e *SuperCallAfterSelfError) Related() []ast.Span      { return nil }

func (*SuperOutsideConstructorError) Message() string {
	return "`super(…)` may only be called inside a constructor."
}

func (*SuperWithoutSuperclassError) Message() string {
	return "`super(…)` needs a superclass to call; this class declares no `extends` clause."
}

func (e *MissingSuperCallError) Message() string {
	return fmt.Sprintf("A subclass constructor must call `super(…)`; the members inherited from `%s` do not exist until it does.", e.Class)
}

func (*MultipleSuperCallsError) Message() string {
	return "`super(…)` may only be called once per constructor."
}

func (e *ConditionalSuperCallError) Message() string {
	return fmt.Sprintf("`super(…)` runs on only some paths through this constructor; the members inherited from `%s` do not exist on the others.", e.Class)
}

func (*SuperCallAfterSelfError) Message() string {
	return "`super(…)` must run before `self` is used, since the inherited members do not exist until it does."
}
