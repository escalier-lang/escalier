package solver

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/provenance"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/escalier-lang/escalier/internal/solver/ucs"
)

// inferLiteral types a literal expression and records it in Info. A number, string, or
// boolean literal types as its singleton soltype.LitType. `null` and `undefined` type as
// the atoms atomLitOf returns. Neither carries provenance, for the reason atomLitOf gives.
// A regex literal types as an instance of `RegExp`, which regexpInstance returns. A bigint
// literal falls through to the subset guard until soltype.Lit grows a member for it
// (§ soltype/type.go Prim/Lit note).
func (c *checker) inferLiteral(e *ast.LiteralExpr) soltype.Type {
	if atom, _, isAtom := atomLitOf(e.Lit); isAtom {
		c.recordType(e, atom)
		return atom
	}
	if _, isRegex := e.Lit.(*ast.RegexLit); isRegex {
		// A regex literal evaluates to a `RegExp` object, so it types as the class rather
		// than as a soltype.RegexType. A RegexType is a set of strings, the type a regex
		// annotation names.
		t := c.regexpInstance()
		c.recordType(e, t)
		if _, failed := t.(*soltype.ErrorType); !failed {
			c.recordProv(t, e, LiteralInference)
		}
		return t
	}
	var lit soltype.Lit
	switch l := e.Lit.(type) {
	case *ast.NumLit:
		lit = &soltype.NumLit{Value: l.Value}
	case *ast.StrLit:
		lit = &soltype.StrLit{Value: l.Value}
	case *ast.BoolLit:
		lit = &soltype.BoolLit{Value: l.Value}
	default:
		return c.reportUnsupported(e.Lit)
	}
	t := &soltype.LitType{Lit: lit}
	c.recordType(e, t)
	c.recordProv(t, e, LiteralInference)
	return t
}

// inferIdent resolves a value-position identifier through the scope chain — the
// production form of the spike's *Var case crossed with design-notes §"The
// constraint-generating AST walk". M3 (PR1) slots in the instantiation hook M2
// left as a TODO: an ordinary binding instantiates its sole scheme at the current
// level, so a polymorphic let gives each use fresh variables (a MonoScheme
// instantiates to itself, preserving M2's behavior for the monomorphic bindings).
//
// An overloaded binding's value-position type is the intersection of its arms,
// resolved through the probe — that is PR6 and unreachable today (M2 rejects
// multi-FuncDecl names, so no overloaded binding is ever bound), so PR1 asserts
// the single-scheme invariant rather than branching on it.
//
// A namespace name in value position is an error — namespaces are a separate
// binding sort and never flow as values. M4 moves that rejection OFF inferIdent
// to the value-position consumer (demandValue): a namespace is legal in the
// OBJECT position of a member/index chain (Foo.bar, A.B.c), so resolvePath
// surfaces it and only a consumer that needs a value rejects it. The error then
// fires once for both `f(Foo)` and a partial chain `f(A.B)`.
func (c *checker) inferIdent(scope *Scope, lvl int, e *ast.IdentExpr) soltype.Type {
	return c.demandValue(c.resolveIdentPath(scope, lvl, e, false, false), e)
}

// pathResult is what resolvePath returns. A path expression resolves to a value or to a
// namespace, or its resolution failed. At most one of value, ns, and err is set.
type pathResult struct {
	// value is the instantiated type of a path that resolves to a value. It may hold the
	// ErrorType recovery sentinel, which is still a value rather than an err, so a leaf
	// whose error was already reported is not reported again.
	value soltype.Type
	// ns is the namespace a path resolves to, as `Foo` does in `Foo.bar`.
	ns *Namespace
	// err marks a resolution that failed. Its diagnostic is already reported, and the
	// caller recovers.
	err bool
	// shortCircuits marks a value read through an optional link whose receiver may be
	// `null` or `undefined`. An optional link is a member, index, or call written `?.`,
	// `?[`, or `?(`. When the receiver is nullish, such a link stops the whole chain and
	// the chain yields `undefined`, so `a?.b.c` never reads `.c` off a missing `a`.
	//
	// value leaves that `undefined` out, so each later link of the chain reads the defined
	// value. chainValue adds it back once the outermost link is resolved.
	shortCircuits bool
	// place is the binding value is an owned layer of, or nil when value is not one. See
	// ownedPlace. For a namespace bound beside a value, as `import "web:performance"`
	// binds `performance`, it names that value's binding. A member read that ns.AsValue
	// answers reads the value through it.
	place *ownedPlace
}

// ownedPlace names the binding a value is read from when no borrow lies between the
// binding and the value, so the value is one of the owned layers of what the binding
// holds. `p`, `p.a`, and `p.a[0]` are owned layers of `p` when `p` holds an owned object,
// and `q.a` is not one when `q` holds a borrow. A write, a `&mut` borrow, or a `&mut self`
// call through an owned layer mutates the binding's value, so it needs the binding to be
// `mut`. Through a borrow, the borrow's own mutability decides instead.
type ownedPlace struct {
	name string
	b    ValueBinding
}

// placeOf returns the place a read of value off the binding b, named name, comes from, or nil
// when value is not an owned layer of b. A value that holds a borrow is not one. Neither is
// the object a class declaration binds, which holds the class's constructor and statics and
// which no binding owns.
func placeOf(name string, b ValueBinding, value soltype.Type) *ownedPlace {
	if _, isClass := bindingDecl(b).(*ast.ClassDecl); isClass || holdsBorrow(value) {
		return nil
	}
	return &ownedPlace{name: name, b: b}
}

// asValuePlace returns the place value comes from when it is read off the binding
// valuePlace names, or nil when valuePlace is nil or value is not an owned layer of it.
// valuePlace is the place a namespace resolved with, as pathResult.place documents.
func asValuePlace(valuePlace *ownedPlace, value soltype.Type) *ownedPlace {
	if valuePlace == nil {
		return nil
	}
	return placeOf(valuePlace.name, valuePlace.b, value)
}

// fieldPlace returns the place a value read off a receiver at recv comes from. A value that
// holds a borrow starts no owned layer, and a receiver that is not an owned layer passes
// none on.
func fieldPlace(recv *ownedPlace, value soltype.Type) *ownedPlace {
	if recv == nil || holdsBorrow(value) {
		return nil
	}
	return recv
}

// noteMutPlace records in Info that the path read e is an owned layer of a `mut` binding,
// when place says it is.
func (c *checker) noteMutPlace(e ast.Expr, place *ownedPlace) {
	if place != nil && place.b.Mut {
		c.info.mutPlaces.Add(e)
	}
}

// holdsBorrow reports whether t is a borrow, or a variable or union that may hold one.
func holdsBorrow(t soltype.Type) bool {
	return isBorrowType(t) || len(heldBorrows(t)) > 0 || hasBorrowMember(t)
}

// inferPlace infers e in value position, the way inferExpr does, and also returns the place
// its value is an owned layer of. A mutating operation on e, such as `&mut e`, reads the
// place to decide whether e may be mutated. e must hold no optional link, since a chain
// that short-circuits yields `undefined` rather than the place's value.
func (c *checker) inferPlace(scope *Scope, lvl int, e ast.Expr) (soltype.Type, *ownedPlace) {
	var r pathResult
	switch e := e.(type) {
	case *ast.IdentExpr:
		c.markLifetimes(e)
		r = c.resolveIdentPath(scope, lvl, e, false, false)
		return c.demandValue(r, e), r.place
	case *ast.MemberExpr:
		c.markLifetimes(e)
		r = c.resolveMemberPath(scope, lvl, e, false)
	case *ast.IndexExpr:
		c.markLifetimes(e)
		r = c.resolveIndexPath(scope, lvl, e, false)
	default:
		return c.inferExpr(scope, lvl, e), nil
	}
	return c.chainValue(lvl, r, e), r.place
}

// ownedMutation reports whether a mutating operation at site acts on an owned layer of a
// binding, given the value t that the operation's target reads and the place t is an owned
// layer of. A mutating operation is a write, a `&mut` borrow, or a `&mut self` call. The
// binding's mutability decides such an operation, so its caller skips the `&mut` requirement
// it puts on any other target. An owned layer of an immutable binding reports
// ImmutableBindingError at site, and the result is still true, so the one fault does not also
// fail the operation's requirement.
//
// It returns false for every other target, whose own type decides: a borrow, whose
// mutability is its own, a temporary that no binding owns, and a value with no layer to
// mutate, such as a number.
func (c *checker) ownedMutation(site ast.Node, t soltype.Type, place *ownedPlace) bool {
	owned, _ := c.ownedOrUnsettledMutation(site, t, place)
	return owned
}

// ownedOrUnsettledMutation is ownedMutation, and also reports whether the decision waits on
// the value's type. A value no lower bound has typed yet may still turn out to be a borrow, as
// a callback's parameter does once the call it is passed to types it, and then the binding
// plays no part. Such an operation through an immutable binding is recorded as an
// unsettledMutation rather than reported, and its caller asks only for what the operation
// reads.
func (c *checker) ownedOrUnsettledMutation(site ast.Node, t soltype.Type, place *ownedPlace) (owned, unsettled bool) {
	if place == nil {
		return false, false
	}
	if _, layered := t.(soltype.RefInner); !layered || isBorrowUnion(t) {
		return false, false
	}
	if !place.b.Mut {
		if v, ok := t.(*soltype.TypeVarType); ok && c.fn != nil && !holdsKnownValue(v, set.NewSet[*soltype.TypeVarType]()) {
			c.fn.unsettledMutations = append(c.fn.unsettledMutations, unsettledMutation{site: site, place: place, value: v})
			return true, true
		}
		c.reportImmutableBinding(site, place)
	}
	return true, false
}

// holdsKnownValue reports whether some lower bound of v, followed through lower bounds that
// are themselves variables, is a type rather than a variable. seen holds the variables on the
// current path.
func holdsKnownValue(v *soltype.TypeVarType, seen set.Set[*soltype.TypeVarType]) bool {
	if seen.Contains(v) {
		return false
	}
	seen.Add(v)
	defer seen.Remove(v)
	for _, lb := range v.LowerBounds {
		inner, isVar := lb.(*soltype.TypeVarType)
		if !isVar || holdsKnownValue(inner, seen) {
			return true
		}
	}
	return false
}

// unsettledMutation is a mutating operation at site through place, an owned layer of an
// immutable binding as far as the operation could tell. value is the layer's type, which had
// no lower bound yet, so the value may yet turn out to be a borrow.
type unsettledMutation struct {
	site  ast.Node
	place *ownedPlace
	value *soltype.TypeVarType
}

// settleUnsettledMutations hands mutations, collected by a body that has just been walked, to
// the body enclosing it. A body at module top level hands them to pendingMutations, which
// checkPendingMutations checks.
func (c *checker) settleUnsettledMutations(mutations []unsettledMutation) {
	if c.fn == nil {
		c.pendingMutations = append(c.pendingMutations, mutations...)
		return
	}
	c.fn.unsettledMutations = append(c.fn.unsettledMutations, mutations...)
}

// checkPendingMutations decides each mutation in pendingMutations by what its value turned
// out to hold, then empties pendingMutations. A value that holds no borrow is an owned layer
// of the immutable binding, which reports ImmutableBindingError. A value that holds a borrow
// is mutated through the borrow, which must be `&mut`.
func (c *checker) checkPendingMutations() {
	for _, m := range c.pendingMutations {
		borrows := reachableBorrows(m.value, set.NewSet[*soltype.TypeVarType]())
		if len(borrows) == 0 {
			c.reportImmutableBinding(m.site, m.place)
			continue
		}
		for _, b := range borrows {
			if b.Mut {
				continue
			}
			mutable := &soltype.RefType{Mut: true, Lt: b.Lt, Inner: b.Inner}
			c.blameConstraintErrors(m.site, []SolverError{&MutabilityMismatchError{Sub: b, Super: mutable}})
		}
	}
	c.pendingMutations = nil
}

// reachableBorrows returns the borrows among t's lower bounds, following lower bounds that
// are themselves variables. seen holds the variables on the current path.
func reachableBorrows(t soltype.Type, seen set.Set[*soltype.TypeVarType]) []*soltype.RefType {
	switch t := t.(type) {
	case *soltype.RefType:
		if t.Lt != nil {
			return []*soltype.RefType{t}
		}
	case *soltype.TypeVarType:
		if seen.Contains(t) {
			return nil
		}
		seen.Add(t)
		defer seen.Remove(t)
		var out []*soltype.RefType
		for _, lb := range t.LowerBounds {
			out = append(out, reachableBorrows(lb, seen)...)
		}
		return out
	}
	return nil
}

// reportImmutableBinding reports ImmutableBindingError at site for a mutating operation
// through place, whose binding is immutable.
func (c *checker) reportImmutableBinding(site ast.Node, place *ownedPlace) {
	decl := bindingDecl(place.b)
	err := &ImmutableBindingError{Name: place.name, Decl: decl, Site: site, Fix: mutDeclFix(place.name, decl)}
	// A parameter written `mut` stays immutable when a call does not move its argument
	// into it. The message says why the `mut` has no effect.
	if ip, ok := decl.(*ast.IdentPat); ok && ip.Mutable {
		err.Unmovable = true
	}
	// The value a `std:` or `web:` package binds beside its namespace, as
	// `import "std:console"` binds `console`, is not one this code can rewrite, so the
	// message suggests no new declaration.
	if place.b.Members != nil && IsSchemePrefixedImport(place.b.Members.Name) {
		err.Foreign = true
	}
	c.report(err)
}

// mutDeclFix returns the declaration that makes the binding named name mutable, as the
// user would write it. decl is the binding's declaration.
func mutDeclFix(name string, decl ast.Node) string {
	switch decl := decl.(type) {
	case *ast.VarDecl:
		if decl.Kind == ast.VarKind {
			return "var mut " + name
		}
		return "val mut " + name
	case nil:
		if name == "self" {
			return "mut self"
		}
	}
	return "mut " + name
}

// resolvePath resolves an ident / member / index chain to a value or a namespace
// WITHOUT demanding either: the OBJECT position of a member/index tolerates a
// namespace (so Foo.bar and A.B.c walk through), while demandValue — called by
// every value-position consumer — rejects a namespace result. Any other
// expression kind in path position is an ordinary value expression.
// objPos marks that e sits in the OBJECT position of a member/index chain — a step
// on the path's spine rather than the whole place read. A spine step records no
// use-after-move use of its own, since the outermost place read records the full
// place that subsumes it: reading `pair.a.id` records one use of `pair.a.id`, not a
// separate whole-binding use of `pair` that would wrongly collide with a partial
// move of a sibling. inferExpr never threads objPos, so an off-spine subexpression
// such as a call argument or an index key resolves with objPos false and records its
// own uses.
func (c *checker) resolvePath(scope *Scope, lvl int, e ast.Expr, objPos bool) pathResult {
	switch e := e.(type) {
	case *ast.IdentExpr:
		return c.resolveIdentPath(scope, lvl, e, objPos, objPos)
	case *ast.MemberExpr:
		return c.resolveMemberPath(scope, lvl, e, objPos)
	case *ast.IndexExpr:
		return c.resolveIndexPath(scope, lvl, e, objPos)
	case *ast.CallExpr:
		// inferExpr marks every expression it infers, and a call resolved here bypasses it.
		c.markLifetimes(e)
		return c.resolveCallPath(scope, lvl, e, nil)
	default:
		return pathResult{value: c.inferExpr(scope, lvl, e)}
	}
}

// demandValue collapses a pathResult for a value-position consumer: a namespace
// result becomes a NamespaceUsedAsValueError blaming node, and an already-reported
// failure recovers to the ErrorType sentinel.
func (c *checker) demandValue(r pathResult, node ast.Expr) soltype.Type {
	switch {
	case r.err:
		return &soltype.ErrorType{}
	case r.ns != nil:
		return c.report(&NamespaceUsedAsValueError{Node: node, NS: r.ns})
	default:
		return r.value
	}
}

// chainValue is demandValue for the outermost link of a member, index, or call chain.
// When an optional link of the chain may short-circuit, the chain's value is the join
// of the read and `undefined`. Over `o: {e?: {f: string}}`, `o.e?.f` is
// `string | undefined`.
func (c *checker) chainValue(lvl int, r pathResult, node ast.Expr) soltype.Type {
	t := c.demandValue(r, node)
	if r.err || r.ns != nil || !r.shortCircuits {
		return t
	}
	res := c.freshAt(lvl)
	c.recordProv(res, node, OptionalChainJoin)
	c.constrain(node, t, res)
	c.constrain(node, &soltype.UndefinedType{}, res)
	c.recordType(node, res)
	return res
}

// definedReceiver returns the receiver an optional link reads through, which is recv with
// its `null` and `undefined` members removed, and reports whether recv may be nullish. A
// receiver that is only `null` or `undefined` reads through as `never`, because the link
// always short-circuits and the read never runs. A borrow of a nullable union reads
// through as the same borrow of the union's other members.
func definedReceiver(recv soltype.Type) (soltype.Type, bool) {
	if narrowed, ok := withoutNullish(recv); ok {
		return narrowed, true
	}
	if ref, isRef := recv.(*soltype.RefType); isRef {
		if narrowed, ok := withoutNullish(ref.Inner); ok {
			if inner, isInner := narrowed.(soltype.RefInner); isInner {
				return &soltype.RefType{Mut: ref.Mut, Lt: ref.Lt, Inner: inner}, true
			}
		}
	}
	if isNullish(groundedCarrier(recv)) {
		return &soltype.NeverType{}, true
	}
	return recv, false
}

// hasOptionalLink reports whether e is a member, index, or call chain with an optional link,
// following each link's object or callee. `a?.b.c` has one, and `f(a?.b).c` has none,
// because an argument is not a link of the chain.
func hasOptionalLink(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.MemberExpr:
		return e.OptChain || hasOptionalLink(e.Object)
	case *ast.IndexExpr:
		return e.OptChain || hasOptionalLink(e.Object)
	case *ast.CallExpr:
		return e.OptChain || hasOptionalLink(e.Callee)
	default:
		return false
	}
}

// isNullish reports whether t is `null`, `undefined`, or a union of only those.
func isNullish(t soltype.Type) bool {
	u, isUnion := soltype.CarrierOf(t).(*soltype.UnionType)
	if !isUnion {
		return isNullishAtom(t)
	}
	return len(u.Types) > 0 && !slices.ContainsFunc(u.Types, func(member soltype.Type) bool {
		return !isNullishAtom(member)
	})
}

// resolveIdentPath looks a bare identifier up in the value sort first, then the
// namespace sort, returning whichever it finds.
//
// objPos is the flag resolvePath documents. chainRoot marks that e is the root of a
// member or index chain, read or written. A root reads the binding's scheme, and any
// other read of a binding that carries a Nominal type reads that type.
//
// Any binding still in scope has at least one scheme: inferComponent pre-binds
// each group member to a fresh MonoScheme, and on failure deletes the binding
// (scope.removeValue) rather than leaving it with an empty Schemes slice. So the
// len > 0 check should never fail in practice — but Schemes is a slice, not a
// guaranteed-non-empty field, so we guard it anyway: a malformed empty binding
// degrades to an unknown-identifier error instead of panicking on Schemes[0].
func (c *checker) resolveIdentPath(scope *Scope, lvl int, e *ast.IdentExpr, objPos, chainRoot bool) pathResult {
	// A declaration binds under its namespace-qualified name, so `base` written in
	// namespace `math` finds its sibling `math.base` before a root-namespace `base`.
	if b, ok := c.lookupValueBinding(scope, e.Name); ok && len(b.Schemes) > 0 {
		// `import "pkg" as p` over a `.d.ts` writing `export = f` binds `p` as both
		// f's value and the package's namespace. A member read `p.x` looks in the
		// namespace, which reads `x` off f's value when the namespace has no `x`.
		if objPos && b.Members != nil {
			c.recordDecl(e, b)
			// The identifier names the value as well as the namespace, so it is an owned
			// layer of a `mut` binding the way any other read of one is. An editor reads
			// that record to offer `&mut self` members after `performance.`.
			c.noteMutPlace(e, placeOf(e.Name, b, b.DisplayType()))
			return pathResult{ns: b.Members, place: &ownedPlace{name: e.Name, b: b}}
		}
		t := c.bindingValue(lvl, b)
		c.noteOuterRead(e, t)
		c.noteCallOnlyRead(e, t)
		c.noteFrameClosureRead(b, t)
		// A bare `self` that leaves the body, as in `return self` or `f(self)`, is an
		// instance of the class. The structural view shares the class body's own element
		// pointers, so letting it escape into a member's inferred signature would make the
		// body contain itself.
		if b.Nominal != nil && !chainRoot {
			t = b.Nominal
		}
		c.recordType(e, t)
		// An editor jumps from a read to the binding it resolved to.
		c.recordDecl(e, b)
		// A spine step of a member chain emits no read here, since the outermost member read
		// emits one of the full place instead.
		if !objPos {
			c.emitRead(e)
		}
		place := placeOf(e.Name, b, t)
		c.noteMutPlace(e, place)
		return pathResult{value: t, place: place}
	}
	if ns, ok := scope.GetNamespace(e.Name); ok {
		return pathResult{ns: ns}
	}
	c.report(&UnknownIdentifierError{Ident: e})
	return pathResult{err: true}
}

// bindingValue instantiates a value binding at lvl for value position. An
// overloaded binding (PR6) — `val g = f`, or `f` passed as an argument — is the
// intersection of its arms (the one scoped lattice exception; see
// overloadIntersection and constrain's IntersectionType arm). An ordinary binding
// instantiates its sole scheme, so each use gets fresh variables. A direct call
// `f(x)` to an overloaded name never reaches here: inferCall intercepts the
// overloaded callee and routes it through resolveOverload first.
func (c *checker) bindingValue(lvl int, b ValueBinding) soltype.Type {
	if b.IsOverloaded() {
		return c.overloadIntersection(lvl, b)
	}
	return c.instantiate(b.Schemes[0], lvl)
}

// astKind returns a short surface name for any AST node — an expression,
// literal, declaration, or pattern — used in the M2 subset-guard error messages.
// It strips the leading "*ast." from the Go type name so e.g. *ast.BinaryExpr
// renders as "BinaryExpr". One helper serves every guard site (inferExpr,
// inferLiteral, inferDeclDef) so the format lives in a single place.
func astKind(n any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", n), "*ast.")
}

// inferFuncExpr types a function expression as a soltype.FuncType and records it
// in Info. It delegates to inferFunc, the shared core also used by inferFuncDecl,
// factored so neither side owns the other. A `<T>` type-param list resolves into
// the function's own FuncType.TypeParams, quantified by value-binding
// generalization and freshened per call. An un-annotated param gets a fresh var,
// which generalization turns into a quantifier or coalesces to unknown/never at
// render time.
func (c *checker) inferFuncExpr(scope *Scope, lvl int, e *ast.FuncExpr) soltype.Type {
	t := c.inferFunc(scope, lvl, e.FuncSig, e.Body, e, true, false)
	c.setClosureRetention(scope, lvl, e, t)
	c.recordType(e, t)
	// The closure reads or writes what it captures from the body it is written in.
	c.recordClosureCaptures(scope, e)
	return t
}

// inferFunc is the shared function-typing core for FuncExpr and FuncDecl. It
// opens a child scope, binds each param (its annotation resolved to a soltype,
// or a fresh var when un-annotated), types the body block in that scope, and
// builds the n-ary soltype.FuncType. The return type is built solely from the
// body's `return` statements (joinReturnPoints); a body with no return produces
// `undefined`. When the signature carries a return annotation the inferred return is
// constrained against it and the annotated type becomes the function's return
// type. A bodyless (declare/ambient) function adopts its return annotation
// without constraining anything. node supplies the span stamped onto a
// return-annotation constraint failure.
func (c *checker) inferFunc(scope *Scope, lvl int, sig ast.FuncSig, body *ast.Block, node ast.Node, allowTypeParams, inClass bool) *soltype.FuncType {
	// Give this function its own named-lifetime scope so a `&'a` in its signature
	// resolves consistently across its params and return, without sharing the name
	// with a sibling function. Restored on exit so a nested function does not clobber
	// the outer scope's names.
	//
	// The scope starts from the parameters of an enclosing class and of each enclosing
	// function, so a member writing the class's `&'a`, or a closure writing its enclosing
	// function's `'a`, reaches the variable that parameter carries. A name this signature
	// rebinds shadows the outer one, and nestedLifetimeScope drops those. namedLifetime
	// allocates the map on first use, so a plain function with no `&'a` annotation pays no
	// allocation.
	//
	// outerScope, outerBounds and outerOwners are the enclosing functions' lifetimes before this
	// signature hides the names it binds, for checkSignatureImpliesBodyLifetimes to read.
	outerScope, outerBounds, outerOwners := c.enclosingLifetimes, c.enclosingBounds, c.enclosingOwners
	defer c.enterLifetimeScope(sig.LifetimeParams)()
	// Take the name inferMemberBodies left for this member, and clear it so a lambda nested in
	// the body walked below is not blamed under the member's name. It is empty for every function
	// that is not a class member.
	memberName := c.memberName
	c.memberName = ""
	recv := c.memberReceiver
	c.memberReceiver = nil
	// Take what inferMemberFunc left for binding this member's `self`, and clear it so a lambda
	// nested in the body walked below binds no `self` of its own. It is nil for every function
	// that is not an instance member, a constructor included, since a constructor binds its own.
	member := c.memberSelf
	c.memberSelf = nil
	// Take the argument marker inferCallArgs left, and clear it so a lambda nested in the body
	// is not taken for a call argument.
	isArg := c.argFunc != nil && ast.Node(c.argFunc) == node
	c.argFunc = nil
	// Take the context parameter types recorded for this function, so a lambda nested in the
	// body does not read them.
	contextTypes := c.takeContextParamTypes(node)
	// Report any named lifetime the signature uses without binding it in its own `<…>`
	// list, and the symmetric unused binder. Run before resolving the params so the scan
	// reads the written names, not what namedLifetime has since interned.
	c.checkLifetimeDeclarations(sig.LifetimeParams, recv, sig.Params, sig.Return, sig.Throws)
	// Resolve a standalone function's type parameters into a child scope so a param or
	// return annotation reads each `T` as one shared var. The var is minted above the
	// generalization level, so value-binding generalization quantifies it into
	// FuncType.TypeParams and instantiate freshens it per call. A non-generic function
	// reuses the enclosing scope and carries no type parameters.
	//
	// allowTypeParams is false for the positions that cannot quantify a parameter of their
	// own: a constructor, whose arguments infer the class's parameters instead, and a getter
	// or setter, which has no call site to instantiate a binder from. A binder written there
	// is reported as an unsupported feature and the signature infers monomorphically.
	declScope := scope
	var typeParams []*soltype.TypeParam
	if len(sig.TypeParams) > 0 {
		if allowTypeParams {
			declScope = scope.Child()
			// A type parameter's bound constrains a parameter's type, so a function type in it
			// gets a fresh lifetime as one written in the parameter would.
			restore := c.elideFuncsAs(elideFresh)
			typeParams = c.resolveTypeParams(declScope, lvl, sig.TypeParams)
			restore()
		} else {
			c.reportUnsupportedFeature(node, "TypeParam")
		}
	}
	// A lifetime binder is reported in the same positions, since a getter or setter has no
	// call site to instantiate one from and a constructor's lifetimes are the class's.
	if !allowTypeParams && len(sig.LifetimeParams) > 0 {
		c.reportUnsupportedFeature(node, "LifetimeParam")
	}
	fnScope := declScope.Child()
	// A function type written with no lifetime in a parameter gets a fresh one. returnElision
	// reads the lifetimes the receiver and parameters mint after inputMark to decide the
	// return type's.
	defer c.elideFuncsAs(elideFresh)()
	inputMark := c.ctx.lifetimeCounter
	// An instance member binds `self` in its own scope and carries the receiver as its
	// SelfParam. Both borrow at one lifetime, which a written `&'a self` resolves here in
	// the member's named-lifetime scope, so the body's `self` and the signature agree with
	// every other `'a` the signature writes.
	var selfParam *soltype.FuncParam
	if member != nil {
		lt := c.receiverLifetime(recv, lvl)
		c.bindSelf(fnScope, recv, lt, member.class, member.body)
		if recv != nil {
			selfParam = receiverParam(recv, lt, member.class)
		}
	}
	params := make([]*soltype.FuncParam, len(sig.Params))
	// paramTypes maps each bound parameter name to its soltype, consumed by the M4
	// G1 liveness pre-pass to seed parameter alias mutability.
	paramTypes := make(map[string]soltype.Type, len(sig.Params))
	// defaults holds each parameter default until the body's context is open, so a raise
	// or a use inside one belongs to this function.
	var defaults []paramDefaultSite
	// callOnlyParams holds the parameters whose function type is written with no lifetime.
	var callOnlyParams []callOnlyParam
	// A lifetime the enclosing body minted can sit at the level of this function's parameters,
	// so the counter tells those lifetimes apart. outerMark is -1 for a function with no
	// enclosing body.
	outerMark := -1
	if c.fn != nil {
		outerMark = c.ctx.lifetimeCounter
	}
	for i, p := range sig.Params {
		// A `...xs: Array<E>` parameter binds the slot rather than one argument. restParamSlot
		// unwraps the marker to the pattern underneath and reports the forms that cannot carry
		// it, so `...xs` binds `xs` at the slot's own type and the flag rides onto the
		// FuncParam below.
		pat, rest, optional := c.restParamSlot(p, i == len(sig.Params)-1)
		// An unannotated parameter the closure's context types is bound at that type, so the
		// body is checked against what the parameter receives. `contextual` marks such a
		// parameter. Its type belongs to the context, so it gets no provenance of its own.
		//
		// A borrow is bound at a copy with a lifetime of its own, as an unannotated borrow
		// parameter would mint. The check of the closure against its context relates that
		// lifetime to the context's, and returnElision counts it as an input. The copy carries
		// no provenance, so an error about what the body does with the borrow blames the body's
		// use of the parameter. In
		// `val f: fn (b: &Box) -> number = fn (b) { val owned: Box = b ... }` the error is
		// reported at the `b` the body moves.
		var pt soltype.Type
		written, contextual := false, false
		if p.TypeAnn == nil && !rest && i < len(contextTypes) && contextTypes[i] != nil {
			pt, contextual = contextTypes[i], true
			pt = c.contextBorrowCopy(pt, lvl)
		} else {
			pt, written = c.writtenParamType(declScope, p, lvl)
		}
		// A caller fills the parameter, so the lower bounds the body sees are not all it
		// can hold.
		c.markOpenVar(pt)
		// A generic function in parameter position is a rank-2 callback such as
		// `g: <V>(x: V) -> V`. Its `<V>` binder is kept on the parameter's FuncType so a
		// caller's argument is checked against it by skolemizing `V`, and a call to the
		// parameter inside this body instantiates `V` per use. constrain's FuncType arm
		// performs both steps.
		// Rule 2 of PR 3. A bare annotation is owned and only an `&` annotation
		// borrows. An `&` annotation already mints its lifetime in
		// resolveLifetimeAnn, so a parameter has nothing to attach here.
		// An `open` un-annotated param keeps its usage-inferred object inexact at
		// display time (B2). The marker only makes sense for an inferred var; an
		// annotated param's exactness is fixed by its annotation, and paramType
		// returns the resolved annotation (not a var) in that case.
		if p.Open {
			if v, ok := pt.(*soltype.TypeVarType); ok {
				v.Open = true
			}
		}
		// F3 makes an unannotated parameter that does not escape a borrow. A parameter the body
		// only reads through does not escape, so it borrows immutably, as `p` in
		// `fn read(p) { return p.x }` does. A destructuring parameter whose leaves the body only
		// reads through borrows the same way, as `{x}` in `fn take({x}) { return x }` does. Its
		// leaves then bind as borrows too. A function passed as a call argument keeps a plain
		// variable for each parameter, since the callee's signature gives each one its type.
		if v, ok := pt.(*soltype.TypeVarType); ok && !written {
			c.addUnannotatedParamVar(v)
			// A closure's context has to type a parameter the closure leaves unannotated. A
			// class member is typed by its own signature, which checkMemberSignatures checks.
			if fe, isClosure := node.(*ast.FuncExpr); isClosure && memberName == "" && member == nil && recv == nil {
				c.queueParamTypeCheck(fe, p, pat, v)
			}
		}
		if v, ok := pt.(*soltype.TypeVarType); ok && !written && !isArg && body != nil && paramOnlyReadThrough(pat, rest, optional, body) {
			pt = soltype.NewRef(false, c.ctx.freshLifetime(lvl), v)
			c.addReadThroughVar(v)
		}
		if name, ok := identPatName(pat); ok {
			// The param's IdentPat IS its definition site, so record it as the binding's
			// source — symmetric to a val/var/fn binding (inferVarDecl/module.go). This
			// lets CannotAssignToImmutableError point "declared immutable here" at the
			// parameter (see bindingDecl). pat is an ast.Node (*ast.Param is not).
			sources := []provenance.Provenance{&ast.NodeProvenance{Node: pat}}
			if p.TypeAnn == nil && !contextual {
				// An un-annotated param's type is the fresh var minted here, so a
				// param-type mismatch blames the param. An annotated param's blame
				// instead rides on its annotation, recorded by resolveTypeAnn.
				c.recordProv(pt, pat, ParamBinding)
			}
			if def := paramDefault(p); def != nil {
				// A default sees only the parameters ahead of it, so it is inferred later in a
				// scope holding just the bindings made so far. An unannotated `mut` parameter
				// may write what the default fills it with, so its default's literals widen to
				// their primitives, as a `mut` binding's initializer does. An annotated one checks the default against
				// the annotation as written.
				ip, isIdent := pat.(*ast.IdentPat)
				widens := isIdent && ip.Mutable && p.TypeAnn == nil && !contextual
				defaults = append(defaults, paramDefaultSite{def: def, param: pt, scope: snapshotScope(declScope, fnScope), widens: widens})
			}
			// A `mut p: T` parameter may mutate the `T` it owns. The caller moves its
			// argument into `p` either way, so the signature keeps the plain `T`. An
			// unannotated `mut p` is mutable too, and its type is inferred from its uses.
			//
			// A call moves its argument into a written type only when the type is a
			// concrete owned shape. An annotation naming a union, an intersection, or a type
			// parameter leaves the caller holding the value, so a write through it would
			// change a value the caller can still read. Its binding stays immutable, and a
			// write through it reports that the `mut` has no effect.
			ip, isIdent := pat.(*ast.IdentPat)
			mutable := isIdent && ip.Mutable && !((written || contextual) && c.notMovedInto(pt))
			if isIdent && ip.Mutable && !mutable {
				c.info.inertMut.Add(ip)
			}
			// A parameter whose function type is written with no lifetime is only called during
			// the call, unless the signature ties the lifetime to the result.
			bodyT := pt
			if ft, isFn := pt.(*soltype.FuncType); isFn && body != nil && isElidedFuncType(p.TypeAnn) {
				if lt, isVar := ft.Lt.(*soltype.LifetimeVar); isVar {
					c.noteCallOnlyParam(lt)
					callOnlyParams = append(callOnlyParams, callOnlyParam{name: name, node: pat, param: i, optional: p.Optional, ann: p.TypeAnn.(*ast.FuncTypeAnn), lt: lt, outerMark: outerMark})
				}
			}
			// A parameter binding never generalizes — its var is fixed for the body — so
			// it is a MonoScheme; instantiate returns bodyT unchanged at every use.
			fnScope.defineValue(name, ValueBinding{Schemes: []TypeScheme{monoScheme(bodyT)}, Sources: sources, Mut: mutable})
			paramTypes[name] = pt
			c.recordType(pat, pt)
			// An `x?` parameter (parsed onto ast.Param.Optional) lowers the function's
			// `required` count without dropping the param — carried onto the soltype so
			// the accept-set rule and the printer (x?: T) see it. KNOWN GAP (M6): the
			// in-body binding keeps the param's declared type (pt), NOT widened to
			// `pt | undefined`, so a body that reads an omitted optional sees it at the
			// narrower type. Widening needs undefined/unions (M6); M3 has neither.
			params[i] = &soltype.FuncParam{Pattern: &soltype.IdentPat{Name: name}, Type: pt, Optional: optional, Rest: rest}
		} else if pat != nil {
			// M4 E1: a destructuring parameter such as `{x, y}` or `[a, b]`. bindPattern
			// binds each leaf into the function scope against the param's type and returns
			// the soltype mirror the printer renders. It also writes each leaf's type into
			// paramTypes, keyed by leaf name, so the liveness pre-pass seeds the leaf's
			// alias mutability. An un-annotated destructuring param mints a fresh var pt
			// whose mismatch blame should point at the pattern.
			if p.TypeAnn == nil && !contextual {
				c.recordProv(pt, pat, ParamBinding)
			}
			mirror := c.bindPattern(fnScope, lvl, pat, pt, paramTypes)
			params[i] = &soltype.FuncParam{Pattern: mirror, Type: pt, Optional: optional, Rest: rest}
		} else {
			// A pattern-less param is not reachable from the real parser, which
			// synthesizes a placeholder. Blame the enclosing function rather than a nil
			// Span(), honoring the "never a panic" guarantee. Bind a synthetic name so
			// the parameter still types.
			c.reportUnsupported(node)
			name := fmt.Sprintf("arg%d", i)
			fnScope.defineValue(name, ValueBinding{Schemes: []TypeScheme{monoScheme(pt)}})
			paramTypes[name] = pt
			params[i] = &soltype.FuncParam{Pattern: &soltype.IdentPat{Name: name}, Type: pt, Optional: optional, Rest: rest}
		}
		if contextual {
			if c.contextTypedParams == nil {
				c.contextTypedParams = set.NewSet[*soltype.FuncParam]()
			}
			c.contextTypedParams.Add(params[i])
		}
	}

	c.fnElision = c.returnElision(inputMark, sig.LifetimeParams)
	c.noteSignatureLifetimes(sig.LifetimeParams)
	// The clause is the sink every throw and call is checked against, so it resolves
	// before the body: `never` for no clause, which is how omitting it declares that the
	// function raises nothing; T for `throws T`; a fresh var for `throws _` or a bad one.
	// The clause form belongs to sync functions; the async arm below rejects one.
	var declaredThrows soltype.Type = &soltype.NeverType{}
	// A lifetime the return type leaves out takes the one the signature's inputs give it.
	retLts := newReturnLifetimes(selfParam, params, recv, &sig, signatureHead(node, memberName), c.lifetimeNamesInScope())
	if sig.Throws != nil && !sig.Async {
		declaredThrows = c.freshAt(lvl)
		// A borrow the clause writes with no lifetime is tied to every input from the
		// signature, so the body cannot narrow it to the inputs it happens to throw.
		if annT, ok := c.resolveReturnAnn(declScope, sig.Throws, lvl, retLts.throwsLifetimes()); ok {
			declaredThrows = annT
		}
	}
	// An async fn cannot raise: its body's throws become the promise's rejection, so a
	// `-> Promise<V, E>` return annotation's E is the only surface that declares them.
	// It resolves before the body the way a sync clause does, and the three async locals
	// below carry that one classification to every later consumer. A written E seeds the
	// sink and every exceptional exit is checked against it. A nil sink leaves the
	// rejection to be inferred, minted lazily by throwsSink. A `throws` clause is
	// rejected here.
	var asyncAnnT soltype.Type
	asyncAnnOK := false
	// asyncInner and asyncRejects are the annotation's two slots, read once here so the
	// body check and the throws sink each take theirs. asyncIsPromise is what says the
	// annotation was a promise at all, since either slot may legitimately hold `never`.
	var asyncInner, asyncRejects soltype.Type
	asyncIsPromise := false
	if sig.Async {
		if sig.Return != nil {
			asyncAnnT, asyncAnnOK = c.resolveReturnAnn(declScope, sig.Return, lvl, retLts)
			if inner, errT, isPromise := c.ctx.promiseParts(asyncAnnT); asyncAnnOK && isPromise {
				asyncInner, asyncRejects, asyncIsPromise = inner, errT, true
			}
		}
		if sig.Throws != nil {
			c.report(&AsyncThrowsClauseError{Throws: sig.Throws, Fn: node})
		}
		if asyncIsPromise {
			declaredThrows = asyncRejects
		} else {
			declaredThrows = nil
		}
	}

	// A generator's yield sink and `next` resolve before the body for the reason the
	// throws clause does, so each `yield` is checked at its own site. The return
	// annotation on a `gen fn` names the external Generator, and its slots seed the sinks.
	//
	// A generator cannot raise at the call either: its body's raises surface at `next(v)`,
	// so the annotation's E is the only surface that declares them and a `throws` clause is
	// rejected, exactly as on an `async fn`. A written E seeds the sink; otherwise the sink
	// is left to be inferred and lands in the wrapped generator's Throws.
	var gen *genSinks
	if sig.Gen {
		gen = c.resolveGenSinks(declScope, node, sig, lvl)
		if sig.Throws != nil && !sig.Async {
			c.report(&GenThrowsClauseError{Throws: sig.Throws, Fn: node})
		}
		if gen.ann != nil && gen.ann.Raises() {
			declaredThrows = gen.ann.Throws
		} else {
			declaredThrows = nil
		}
	}

	if body == nil {
		// A bodyless signature has no context to open, so its defaults are inferred here.
		c.inferParamDefaults(lvl, defaults)
	}
	var ret soltype.Type = &soltype.UndefinedType{}
	// collected holds each return point's type and retExprs its operand, in source order.
	// inferStmt appends to both at every ReturnStmt, so they have the same length.
	var collected []soltype.Type
	var retExprs []ast.Expr
	// bodyDiverges records that every path through the body left along the exceptional
	// edge, and raised that some exceptional exit can actually raise. Both are read after
	// the walk to warn about a signature the body cannot deliver on.
	bodyDiverges := false
	raised := false
	// yielded records whether a generator body actually yields, read after the walk to
	// warn about a `gen` marker nothing uses.
	yielded := false
	// throws is what a caller sees on the exceptional edge. A bodyless `declare fn` has
	// only its clause. A body-carrying function reads the sink back once the body is
	// walked, which is the declared type when there was a clause and the inferred variable
	// when there was not. Nil means the function raises nothing.
	throws := declaredThrows
	hasBody := body != nil
	// A sync return annotation resolves before the body, so a bound a type reference in it
	// puts on a type parameter, as `-> Box<U>` does for `class Box<T: string>`, is one the
	// body can rely on. A call to the function is checked against that bound too.
	var retAnnT soltype.Type
	retAnnOK := false
	if sig.Return != nil && !sig.Async && !sig.Gen {
		retAnnT, retAnnOK = c.resolveReturnAnn(declScope, sig.Return, lvl, retLts)
	}
	// The body has to work for every instantiation its type parameters' bounds allow, so
	// those parameters are rigid from the walk of the body on. They stay rigid after it,
	// since a constraint the body records through a sibling's binding var reaches a
	// parameter only once the sibling's definition reaches that var. Take this pair:
	//
	//	fn add(a: number, b: number) -> number { if a > 0 { strs("x") } return a + b }
	//	fn strs<A: string>(a: A) { return add(a, a) }
	//
	// `A <: number` is checked when `add`'s signature reaches its var, which can be after
	// the body of `strs` is walked. A non-rigid `A` would take `number` as a bound there
	// instead of being rejected.
	//
	// signatureFloors counts each parameter's lower bounds as the resolved signature left
	// them, so checkTypeParamsProducible reads only what the body adds. A type reference in
	// the signature records a bound live, as `b: Box<T>` records `number` on `T` for
	// `class Box<B> where number: B`, and a declared lower bound is seeded the same way.
	signatureFloors := make(map[*soltype.TypeVarType]int, len(typeParams))
	for _, tp := range typeParams {
		signatureFloors[tp.Var] = len(tp.Var.LowerBounds)
	}
	if hasBody && len(typeParams) > 0 {
		// A type forced into a parameter from below is left to checkTypeParamsProducible,
		// which names the parameter and the type the body forced. A binder with a declared
		// lower bound is rigid from below regardless, so `return 1` against `-> B` with
		// `where number: B` is checked against the bound rather than recorded as a floor.
		c.ctx.markTypeParamsRigid(typeParams, false)
	}
	// A declaration's written signature is what its callers read, so the relations among its
	// lifetimes are recorded before the body can add any. A closure's return type and
	// captures stay inferred, so it is not checked this way.
	var written *writtenLifetimes
	if _, isClosure := node.(*ast.FuncExpr); hasBody && (!isClosure || inClass) {
		writtenRet := retAnnT
		if sig.Async {
			writtenRet = asyncAnnT
		}
		var writtenThrows soltype.Type
		if sig.Throws != nil && !sig.Async {
			writtenThrows = declaredThrows
		}
		written = c.snapshotWrittenLifetimes(sig, recv, selfParam, params, writtenRet, writtenThrows, c.enclosingLifetimeVars())
	}
	if hasBody {
		var closure ast.Func
		switch n := node.(type) {
		case *ast.FuncExpr:
			closure = n
		case *ast.FuncDecl:
			closure = n
		}
		// A function is enclosed when another body is being walked as it is inferred. Two kinds
		// are: a function expression inside a function, and a `fn` declaration at a script's
		// top level, whose enclosing body is the script. An enclosed function captures
		// variables from that body. Any other function, such as a module's `fn` declaration,
		// reads the module-level bindings directly.
		enclosed := c.fn != nil
		// PR3: open a fresh function context so every ReturnStmt encountered while
		// walking the body lands in our own returns list (a nested fn inside this
		// body opens its own context, so its returns never leak out here).
		saved := c.pushFuncCtx(sig.Async, node, lvl)
		c.startFrameLifetimes()
		c.fn.throws = declaredThrows
		if retAnnOK {
			c.fn.returnAnn = retAnnT
		}
		c.fn.returnAnnotated = sig.Return != nil
		switch {
		case gen != nil && gen.ann != nil && gen.ann.Raises():
			c.fn.throwsAnn, c.fn.throwsForm = sig.Return, throwsGenerator
		case sig.Async && asyncIsPromise:
			c.fn.throwsAnn, c.fn.throwsForm = sig.Return, throwsPromise
		case !sig.Async && gen == nil:
			c.fn.throwsAnn = sig.Throws
		}
		if gen != nil {
			c.fn.gen = true
			c.fn.yields = gen.yields
			c.fn.yieldNext = gen.next
			c.fn.nextDeclared = gen.ann != nil
		}
		// A default runs when the function is called, so it is inferred inside this context,
		// where a raise reaches this function's throws sink.
		c.inferParamDefaults(lvl, defaults)
		// Run the liveness pre-pass before walking the body. It renames the body's
		// variable nodes and records each parameter leaf's type onto c.fn.
		// recordParamVarIDs then copies each param's freshly-assigned VarID onto its
		// binding, so a closure capturing the param resolves to it.
		extraVarIDs := c.runLivenessPrePass(fnScope, sig.Params, recv, closure, enclosed, paramTypes, body)
		recordParamVarIDs(c.varIDs, fnScope, sig.Params)
		recordExtraParamVarIDs(fnScope, extraVarIDs)
		c.registerUnsettledParams(sig.Params, params)
		// Walk the body for type-checking and to collect its ReturnStmts; the
		// block's TAIL value is intentionally discarded. Unlike a value-position
		// block, where the last expression IS the block's value, a function body's
		// last expression is NOT an implicit return — only an explicit `return`
		// produces the function's value. This mirrors the old checker's
		// inferFuncBody.
		deferred := deferredBody(sig)
		if deferred != "" {
			c.deferredBodies = append(c.deferredBodies, deferred)
		}
		c.fn.bodyLtMark = c.ctx.lifetimeCounter
		// A function type written with no lifetime in the body gets a fresh one, as an elided
		// `&` does there.
		c.fnElision = elideFresh
		// A closure has no name, so a lifetime of its own that hides a farther one is called
		// the enclosing closure's.
		owner := "the enclosing closure's"
		if fd, ok := node.(*ast.FuncDecl); ok && fd.Name != nil {
			owner = fd.Name.Name + "'s"
		}
		if memberName != "" {
			owner = memberName + "'s"
		}
		restoreScope := c.enterBodyLifetimeScope(sig, lvl, owner, outerScope)
		c.inferBlock(fnScope, lvl, body)
		restoreScope()
		if deferred != "" {
			c.deferredBodies = c.deferredBodies[:len(c.deferredBodies)-1]
		}
		// The first rule of D16 has to settle the borrows' lifetimes before
		// commitOwnedReturns decides which returns are owned.
		c.shareOutlivingBorrowLifetimes()
		c.commitOwnedReturns()
		c.ownReturnedClosures()
		// A body that moves an unannotated parameter takes ownership of the caller's value,
		// so each call moves the argument it passes there. It reads the flows that wait on
		// the parameters, so it runs before settleParams settles them.
		c.markMovedParams(sig.Params, params)
		// D9 decides an unannotated parameter that escapes where the destination's type
		// leaves ownership open. A parameter the body cannot write is a `'static` borrow, so
		// the caller keeps reading its value. A `mut` parameter may be written, so it stays
		// owned. This runs after markMovedParams, since a parameter the body also moves is
		// owned by that move. A function passed as a call argument takes its parameter types
		// from the callee, so the callee decides their ownership, as it does for a read-through
		// parameter.
		if !isArg {
			c.markOpenEscapeParams(sig.Params, params)
		}
		// The parameters' ownership is now settled, so a flow out of or into one of them can
		// become its event.
		c.settleParams(params)
		c.finishOwnershipEvents()
		retExprs = c.fn.returnExprs
		throws = c.fn.throws
		raised = c.fn.raised
		yielded = c.fn.yielded
		if gen != nil {
			gen.delegateNexts = c.fn.delegateNexts
		}
		recvReads := c.fn.inferredRecvReads
		mutations := c.fn.unsettledMutations
		// A closure that moves a local it captures takes the local from the body it is
		// written in. recordClosureCaptures reads these names there.
		if fn, ok := node.(ast.Func); ok && saved != nil {
			if moved := c.movedCaptures(); len(moved) > 0 {
				if c.capturesMovedBy == nil {
					c.capturesMovedBy = map[ast.Func]map[string]ast.Node{}
				}
				c.capturesMovedBy[fn] = moved
			}
		}
		collected = c.popFuncCtx(saved)
		// A read inside this body can still learn its receiver's type from the enclosing body,
		// as a callback's parameter does from the call it is passed to, so the enclosing body
		// decides it. The outermost body decides once everything it encloses is walked.
		c.settleInferredRecvReads(recvReads)
		c.settleUnsettledMutations(mutations)
		// A body with no `return` that always leaves along the exceptional edge reaches
		// no normal exit, so it produces `never`, not the `undefined` a fall-through body
		// produces. Without this `fn f() -> number { throw Error("no") }` would report
		// `undefined <: number`.
		if len(collected) == 0 && blockDiverges(body) {
			ret = &soltype.NeverType{}
			bodyDiverges = true
		} else {
			ret = c.joinReturnPoints(node, lvl, collected)
		}
	}
	// Each return operand is checked against the annotation at its own site. A failure is
	// blamed through its sub type's provenance when the site contains that node, and at
	// the site otherwise. A skolem standing for a rigid parameter has no provenance, so a
	// `return t` that fails against `-> U` is blamed at `t` rather than at the whole
	// declaration. A bare `return` and a body with no return point are checked at the
	// declaration.
	returnPoints := []returnPoint{{site: node, t: ret}}
	// bodyReturns holds the expression each return point returns, nil for a bare `return` or a
	// body with none, for checkCanReturn to read when the return type is written. It stays nil
	// otherwise.
	var bodyReturns []ast.Expr
	if len(collected) > 0 {
		returnPoints = make([]returnPoint, len(collected))
		for i, t := range collected {
			returnPoints[i] = returnPoint{site: node, t: t}
			if retExprs[i] != nil {
				returnPoints[i].site = retExprs[i]
			}
		}
	}
	// A declared `throws T` the body never uses obliges every caller to handle an
	// exception that cannot occur, so warn and point at the clause. `throws _` asks for
	// inference rather than declaring anything, and a bodyless `declare fn` has no body to
	// measure against, so neither reaches here. Nor does an async clause: it already
	// drew an AsyncThrowsClauseError.
	if hasBody && !raised && sig.Throws != nil && !sig.Async && !isWildcardAnn(sig.Throws) {
		c.report(&UnusedThrowsClauseError{Ann: sig.Throws, Declared: throws})
	}
	// A `gen fn` whose body never yields returns a generator that finishes on the first
	// `next()` without producing a value, so the marker buys the caller nothing and costs
	// them a generator to unwrap. A bodyless `declare gen fn` has no body to measure.
	if hasBody && !yielded && sig.Gen {
		c.report(&GeneratorWithoutYieldError{Fn: node, Async: sig.Async})
	}
	// Return-annotation handling diverges by async-ness.
	//
	// Async: the function's EXTERNAL type is always `Promise<T>`, and the return
	// annotation — when present — names that external Promise, NOT the body's value.
	// So it must itself be a `Promise<…>`; the body returns the unwrapped inner,
	// constrained `<: inner`, and the annotation is presented as the external type
	// (no extra wrap). `Promise<_>` is allowed — the `_` resolves to a fresh var the
	// body flows into, inferring the inner. A bare annotation like
	// `async fn () -> number` is rejected, and an unresolved one was already reported
	// by resolveTypeAnn; both recover the way the no-annotation case does, wrapping
	// the inferred body return so the external face stays Promise-shaped and callers
	// don't cascade. That wrap is also what an unannotated async fn gets, preserving
	// M3's no-auto-flatten behavior: a body that already returns a Promise wraps
	// again, so `async fn (p: Promise<T>) { return await p }` is
	// `Promise<Promise<T>>`. Awaited<T> is M9.
	//
	// Non-async: the annotation governs the return directly — the body is
	// constrained `<: annotation` and the function returns the annotation (M2's
	// rule). An unsupported annotation (ok=false) was already reported by
	// resolveTypeAnn; recover by keeping the inferred body type (or unknown when
	// there is no body, since a synthetic `undefined` would falsely signal "returns
	// nothing").
	//
	// A generator takes its own arm ahead of the async one: an `async gen fn` faces
	// callers as an AsyncGenerator, not a Promise, so the async wrap never applies.
	//
	// It also moves the body's raises, the way the async arm moves them into the promise.
	// Obtaining a generator runs no body code, so what the body raises belongs on the
	// generator it returns rather than on the signature, and the function's own Throws
	// stays `never`. Iterating or delegating is what advances it, and those sites read the
	// slot back into their enclosing sink.
	if sig.Gen {
		ret = c.genReturn(node, gen, returnPoints, ret, throws, hasBody)
		throws = nil
	} else if sig.Async {
		// The async arm also moves the body's throws. An `async fn` rejects its promise
		// rather than raising, so the body's throws become the promise's Err and the
		// function's own Throws stays `never`.
		if asyncIsPromise {
			// Only constrain when there IS a body, for the reason the non-async arm
			// below spells out.
			if hasBody {
				for _, rp := range returnPoints {
					c.constrain(rp.site, rp.t, asyncInner) // body <: declared inner
				}
			}
			ret = asyncAnnT
			throws = nil
		} else {
			// A written type that is not a promise recovers as the value the promise
			// resolves to, so `async fn f() -> number` binds as `fn () -> Promise<number>`
			// whether or not the body is walked. The body is not checked against it, since
			// the annotation already drew this one error.
			if sig.Return != nil && asyncAnnOK {
				c.report(&AsyncReturnNotPromiseError{Return: sig.Return, Fn: node})
				ret = asyncAnnT
			}
			ret = c.wrapPromise(node, ret, throws)
			throws = nil
		}
	} else if sig.Return != nil {
		if annT, ok := retAnnT, retAnnOK; ok {
			// Only constrain the body when there IS one; a bodyless (declare/ambient)
			// function simply adopts the annotation (constraining the synthetic `undefined`
			// would raise a spurious `undefined <: T`).
			if hasBody {
				for _, rp := range returnPoints {
					c.constrain(rp.site, rp.t, annT) // body <: declared return
					returned, _ := rp.site.(ast.Expr)
					if rp.site == node {
						returned = nil
					}
					bodyReturns = append(bodyReturns, returned)
				}
				// No caller can observe an annotated return the body never reaches, so warn
				// and point at the annotation. A body that diverges into `never` on purpose
				// writes `-> never`, which is what it delivers and so is not flagged.
				if bodyDiverges && !isNeverType(annT) {
					c.report(&UnreachableReturnAnnotationError{Ann: sig.Return, Declared: annT})
				}
			}
			ret = annT
		} else if !hasBody {
			ret = &soltype.UnknownType{}
		}
	}
	// A bare function value is exact (accept-set [required, len(Params)]): it rejects
	// extra arguments. A trailing `...` in the signature (sig.Inexact) marks it
	// inexact — it tolerates extra args when used as a callback (#677 §4.1), accept
	// [required, ∞). Note exactness governs callback subtyping, not direct calls: an
	// inexact value still rejects extras at a visible call site (the inferCall lint).
	// A signature in a class body binds its own `<'a>` list on itself, so the class renders
	// `peek<'a>(&'a self) -> &'a {x: number}` with the lifetime on the method rather than
	// quantified over the whole value. A top-level function's lifetimes stay free in its
	// scheme, whose quantifier prefix is the function's own.
	var lifetimeParams []*soltype.LifetimeParam
	if inClass && allowTypeParams {
		lifetimeParams = c.signatureLifetimeParams(lvl, sig.LifetimeParams)
	}
	ft := &soltype.FuncType{SelfParam: selfParam, Params: params, Ret: ret, Throws: throws, Inexact: sig.Inexact, TypeParams: typeParams, LifetimeParams: lifetimeParams}
	// Record the function's own type against its node so a function flowing into a
	// non-function requirement blames the function, and FuncArityMismatchError can
	// carry a "defined here" related span. (For a named callee this raw FuncType is
	// re-minted by coalescing at binding time, so the entry is exact for inline
	// callees; M3's FromInstantiation makes named-callee blame precise.)
	c.recordProv(ft, node, FuncInference)
	// Queue the return type for the finite-inhabitant check. A `declare fn` adopts its annotation
	// with no body to recurse through, so only a body-carrying function is queued. The check itself
	// waits until the enclosing group's bound graph is complete, since a mutually-recursive knot is
	// not tied until every body in the group has been walked.
	if hasBody {
		c.queueReturnCheck(node, ft, lvl-1, memberName, bodyReturns)
		// The scope holds every name the signature's positions wrote, including a name a
		// parameter after this one writes.
		for i := range callOnlyParams {
			callOnlyParams[i].scope = c.namedLifetimes
		}
		c.queueCallOnlyChecks(callOnlyParams, ft)
	}
	// A body-carrying function must prove every lifetime bound its signature declares,
	// so its bounds are checked against the inferred relation. A no-body `declare fn` has
	// no body to prove them, so it lowers each declared bound into constrainLt instead.
	// The bound then solves like one a body would infer.
	if hasBody {
		c.checkDeclaredLifetimeBounds(sig.LifetimeParams, ft)
		// The converse also holds: every relation the body imposes between the lifetimes
		// the signature names must be one the signature declares, since callers read only
		// the signature.
		c.checkSignatureImpliesBodyLifetimes(sig, recv, ft, outerScope, outerBounds, outerOwners)
		// The same holds for a lifetime the signature leaves unnamed in a part it writes,
		// which elision fixes from the signature alone.
		c.checkWrittenLifetimes(written)
		// A body-carrying generic function must actually produce every type parameter it
		// declares in an output position. A bodyless `declare fn` asserts its signature
		// with no body to check, so it is not verified here.
		c.checkTypeParamsProducible(node, ft, signatureFloors)
	} else {
		c.lowerLifetimeParamBounds(sig.LifetimeParams, lvl)
	}
	return ft
}

// checkDeclaredLifetimeBounds verifies that the function body establishes every outlives
// relation the signature declares. A declared `<'a: 'b>` asserts 'a outlives 'b, and the
// body must prove it. The inferred outlives relation is read through ltOutlivesRelation,
// the same relation the printer renders, so a bound the signature declares and the
// printer would render are accepted together. A declared bound the inference does not
// prove is reported as a LifetimeBoundNotSatisfiedError blaming its binder.
//
// Declared bounds are NOT lowered into the graph for a body-carrying function. The body
// must prove each relation on its own, so lowering would make every declared bound
// trivially self-satisfying. The names resolve through the function's namedLifetimes
// map, which inferFunc has already populated from the signature's borrows, so a declared
// `'a` and the `&'a` borrow writing it share one variable.
func (c *checker) checkDeclaredLifetimeBounds(params []*ast.LifetimeParam, ft *soltype.FuncType) {
	hasBound := false
	for _, p := range params {
		if len(p.Bounds) > 0 {
			hasBound = true
			break
		}
	}
	if !hasBound {
		return
	}

	a, _, outlives := ltOutlivesRelation(ft, soltype.Positive)

	lookup := func(name string) (*soltype.LifetimeVar, bool) {
		if c.namedLifetimes == nil {
			return nil, false
		}
		v, ok := c.namedLifetimes[name]
		return v, ok
	}
	// sameLt reports whether two named lifetimes are one lifetime. They are one when they
	// are the same variable, or when the solved graph proved them mutually outliving so
	// they share an SCC representative.
	sameLt := func(x, y *soltype.LifetimeVar) bool {
		return a != nil && a.outlivesGraph.repOf(x.ID) == a.outlivesGraph.repOf(y.ID)
	}
	// staticForced reports whether the solved graph forces v to 'static, the escape
	// constraint v <: 'static that records 'static as an upper bound. A lower-bound
	// 'static is trivially true and forces nothing, so forcedToStatic reads the wrong
	// direction for this test. The bound set's static set reads upper bounds only, the
	// same set implies consults.
	staticForced := func(v *soltype.LifetimeVar) bool {
		return a != nil && a.outlivesGraph.static.Contains(a.outlivesGraph.repOf(v.ID))
	}
	// proves reports whether the inferred relation proves 'sub outlives 'super. outlives is
	// already transitive, so no further walk is needed here. implies reads reachability over
	// the whole condensed graph, and componentParams gathers every param in a join's
	// connected component, so a param outlives a join it feeds through any number of hops.
	proves := func(sub, super *soltype.LifetimeVar) bool {
		return sameLt(sub, super) || (outlives != nil && outlives(sub, super))
	}

	for _, p := range params {
		// A 'static left-hand side is not a bindable parameter. The parser rejects it, so
		// no binder named "static" reaches here. This guard is defensive against a
		// hand-built AST.
		if p.Name == "static" {
			continue
		}
		sub, subOk := lookup(p.Name)
		for _, b := range p.Bounds {
			satisfied := false
			switch {
			case !subOk:
				// The bound's left lifetime borrows nothing, so the body proves nothing
				// about it and the bound cannot hold.
				satisfied = false
			case staticForced(sub):
				// A 'static-forced lifetime outlives everything, so every bound on it holds.
				satisfied = true
			case b.Name == "static":
				// Only a 'static-forced left lifetime outlives 'static, and that case is
				// already satisfied above, so any other left lifetime fails the bound.
				satisfied = false
			default:
				super, superOk := lookup(b.Name)
				satisfied = superOk && proves(sub, super)
			}
			if !satisfied {
				c.report(&LifetimeBoundNotSatisfiedError{Sub: p.Name, Super: b.Name, Param: p})
			}
		}
	}
}

// returnPoint is one return operand's type and the node a check of it against the
// function's annotation blames. site is the operand, or the function when there is none.
type returnPoint struct {
	site ast.Node
	t    soltype.Type
}

// joinReturnPoints builds a function's return type from the ReturnStmt types
// collected while walking its body. No returns means the body produces no value,
// so the function returns `undefined`. A return-less body that always diverges via
// `throw` is conceptually `never`. That case is deferred, because throw, do, and
// match are not walked yet, so such a body cannot be recognized as diverging.
// Recovery placeholders use the absorbing ErrorType sentinel rather than a raw
// NeverType. A single return is the return type directly, with no join variable
// and no indirection. Multiple returns flow through a fresh join variable whose
// coalesced positive face is their union, constrained in source order so the
// rendered union reflects source order.
func (c *checker) joinReturnPoints(node ast.Node, lvl int, collected []soltype.Type) soltype.Type {
	switch len(collected) {
	case 0:
		return &soltype.UndefinedType{}
	case 1:
		return collected[0]
	default:
		// M4 D3: several returns of borrowed objects that differ only in lifetime join
		// into one borrow whose lifetime unites theirs. So `if c { return p } else {
		// return q }` over two `&mut` params is `&('a | 'b) mut {…}` rather than the
		// un-joined `&'a mut {…} | &'b mut {…}`. A mixed or non-borrow set falls through to
		// the generic union below.
		if joined, ok := c.joinBorrows(node, lvl, collected); ok {
			return joined
		}
		c.checkUniformOwnership(node, collected)
		return c.joinBranches(node, lvl, ReturnJoin, collected)
	}
}

// joinBranches unites the values several paths of one form produce into a single type. It
// mints a fresh variable, records prov on it under kind, and constrains each branch into it
// in source order, so the rendered union follows the source.
//
// Whether the branches agree on ownership is the caller's check to run, because the types
// that answer for ownership are not always the types being joined. A `val … else` joins the
// plain variable its projection walk lowered each leaf into, and that variable cannot show a
// borrow the fallback's binding mode carries.
//
// A form that hands its join variable to a walk cannot use this at all, because the walk
// needs the variable before the branch types exist. inferIfElse, inferIfVal, inferMatch, and
// inferTryCatch each mint their own and check ownership once the walk returns.
func (c *checker) joinBranches(node ast.Node, lvl int, kind ASTOriginKind, branches []soltype.Type) soltype.Type {
	joinVar := c.freshAt(lvl)
	c.recordProv(joinVar, node, kind)
	for _, b := range branches {
		c.constrain(node, b, joinVar)
	}
	return joinVar
}

// collectBranchOwnership sets sawBorrowed for a borrow and sawOwned for an owned
// object, tuple, or owned-mutable RefType, recursing through union and intersection
// members. Value types and inference variables carry no ownership and set neither.
func collectBranchOwnership(t soltype.Type, sawOwned, sawBorrowed *bool) {
	switch t := t.(type) {
	case *soltype.RefType:
		if t.Lt != nil {
			*sawBorrowed = true
		} else {
			*sawOwned = true
		}
	case *soltype.UnionType:
		for _, m := range t.Types {
			collectBranchOwnership(m, sawOwned, sawBorrowed)
		}
	case *soltype.IntersectionType:
		for _, m := range t.Types {
			collectBranchOwnership(m, sawOwned, sawBorrowed)
		}
	case *soltype.ObjectType, *soltype.TupleType:
		*sawOwned = true
	}
}

// checkUniformOwnership reports a MixedOwnershipError against node when branchesMixOwnership
// holds for the branches a join is about to union.
func (c *checker) checkUniformOwnership(node ast.Node, branches []soltype.Type) {
	if branchesMixOwnership(branches) {
		c.report(&MixedOwnershipError{Node: node})
	}
}

// branchesMixOwnership reports whether some of branches are owned and some borrowed. Each
// branch is coalesced first so an inference variable resolves to the shape that flowed into
// it.
func branchesMixOwnership(branches []soltype.Type) bool {
	sawOwned, sawBorrowed := false, false
	for _, b := range branches {
		collectBranchOwnership(coalesce(b, soltype.Positive), &sawOwned, &sawBorrowed)
	}
	return sawOwned && sawBorrowed
}

// joinBorrows joins several mutable borrows of objects. It applies only when EVERY
// input is a mutable borrow of an object, all sharing the same field-name set with
// each carrying a lifetime, and returns ok=false otherwise so the caller falls back
// to its generic union path. The result depends on whether the shared fields
// reconcile:
//
//   - Reconcilable: one mutable borrow `&('a | 'b) mut {…}` whose lifetime is a fresh
//     join variable bounded below by each input's. The shared fields are pinned
//     invariant, since a mut field is read AND written through the single carrier.
//   - Conflicting: the read-until-narrowed union of the distinct borrows,
//     `&'a mut {x: number} | &'b mut {x: string}`, rather than erroring on the pin.
//
// The pin runs under a probe. A successful pin commits the single carrier. A failed
// pin discards its bounds and error and yields the union instead, so the union path
// leaves no trace.
//
// The union is governed by a read-until-narrowed contract: it is readable everywhere
// but writable at its conflicting fields only after narrowing. A read off the union
// yields the covariant union of the conflicting fields via the union read rule. A
// write to a conflicting field is rejected, which keeps the union sound: it is
// read-only at its conflicting fields, and a rejected write never changes its type.
// To write, narrow to one branch with
// `if val r2: &mut {x: number} = r` and write through the fresh mutable view.
func (c *checker) joinBorrows(node ast.Node, lvl int, types []soltype.Type) (soltype.Type, bool) {
	inners, lts, allMut, ok := soltype.UnwrapRefs(types)
	if !ok || !allMut {
		return nil, false
	}
	objs := make([]*soltype.ObjectType, len(inners))
	for i, inner := range inners {
		obj, isObj := inner.(*soltype.ObjectType)
		if !isObj {
			return nil, false
		}
		if i > 0 && !sameObjectKeys(objs[0], obj) {
			return nil, false
		}
		objs[i] = obj
	}

	// Pin each shared field invariant across the inputs under a probe. A mut object's
	// fields are read AND written through the single carrier, so it is sound only when
	// they agree. Committing on success and discarding on failure lets the union path
	// leave no trace.
	errsBefore := len(c.errs)
	p := c.openProbe()
	for _, e := range objs[0].Elems {
		name := soltype.AsProperty(e).Name
		first, _ := objs[0].Prop(name)
		for _, obj := range objs[1:] {
			other, _ := obj.Prop(name)
			c.constrain(node, first.Type, other.Type)
			c.constrain(node, other.Type, first.Type)
		}
	}
	reconciled := len(c.errs) == errsBefore
	c.closeProbe(p, reconciled)
	if !reconciled {
		// The fields conflict. Discarding the probe rolled back the failed pin and
		// its error, so each borrow keeps its own lifetime. Build the
		// read-until-narrowed union of the original borrows.
		//
		// Pass no Context, so subsumption does not run. Each union member is a
		// distinct borrow the value can take at runtime, with its own lifetime.
		// Subsumption would trial one member <: another and drop the "subtype",
		// but two borrows differing only in lifetime each subtype the other
		// through a lifetime constraint the trial then discards. Dropping either
		// would retype a value that may be the shorter-lived borrow as the
		// longer-lived one, so a later read could outlive the borrowed data. The
		// distinct lifetimes must survive into the union for the borrow check to
		// stay sound.
		return newUnion(nil, types), true
	}
	// Reconcilable fields: unite the input lifetimes under one join lifetime and return the
	// single mutable carrier. Uniting them only here keeps the union path from minting a
	// dead lifetime.
	return &soltype.RefType{Mut: true, Lt: c.ctx.joinLifetimes(lvl, lts), Inner: objs[0]}, true
}

// constrainEscape constrains every borrow lifetime reachable in t to outlive
// 'static (M4 D3). It is the rule for a value flowing into module-level or otherwise
// 'static storage. A borrow that escapes its region must live forever, so each
// lifetime variable v gains the upper bound 'static. coalesceLifetime then resolves
// such a forced lifetime to 'static.
//
// inferAssign calls this on the source of a GLOBAL WRITE, a store into a
// module-level binding. The walk rides the shared soltype visitor through
// escapeVisitor, so it reaches a borrow in any structural position without a
// hand-maintained type switch.
//
// There is one boundary. The visitor treats a TypeVarType as a leaf, so a borrow
// reachable only through a usage-inferred variable is not forced here. That is the
// same place the global-write CarrierOf peel stops, and the deeper handling rides
// M4 G2.
func (c *checker) constrainEscape(t soltype.Type) {
	t.Accept(escapeVisitor{c: c}, soltype.Positive)
}

// escapeVisitor forces every borrow lifetime it reaches to outlive 'static. It
// rewrites nothing. EnterType records the constraint and returns an ordinary descent,
// so the shared rewriting visitor carries it through a RefType inner, object
// property, tuple element, union member, function parameter or return, and promise
// payload alike. The 'static bound is monotonic, so visiting a borrow in any polarity
// is sound.
type escapeVisitor struct{ c *checker }

func (v escapeVisitor) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	if r, ok := t.(*soltype.RefType); ok {
		if lt, ok := r.Lt.(*soltype.LifetimeVar); ok {
			v.c.ctx.constrainLt(lt, soltype.Static)
		}
	}
	return soltype.EnterResult{}
}

func (escapeVisitor) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// readCarrier peels the borrow wrapper for a field-read requirement so the
// borrow-escape guard does not fire on a read, which is always legal. A concrete
// RefType or a union of borrows peels directly. A borrow held in a join variable's
// lower bounds — the shape a `val`-bound or call-result borrow takes — would
// otherwise propagate un-peeled into the requirement and escape-error, so the
// variable case peels its lower bounds, the same look-through resolveFunc uses to
// find a concrete callee behind a binding var. For example, in
//
//	val r = if c { p } else { q }   // p, q are &mut borrows
//	r.x                             // recv is r's variable, lower-bounded by both borrows
//
// the read peels the two borrow lower bounds to `{x: …} | {x: …}` rather than
// constraining the borrows against the field requirement directly.
//
// The peel keys off the receiver variable's lower bounds, not the kind of read. A
// variable with no borrow lower bound is returned unchanged. A parameter read like
// `fn f(p) { p.x }` is one such case: nothing flows into p inside the body, so p's
// variable has no lower bound, only the upper-bound field requirement the read adds,
// and it coalesces to an owned object rather than a borrow.
func readCarrier(recv soltype.Type) soltype.Type {
	v, ok := recv.(*soltype.TypeVarType)
	if !ok {
		return peelBorrows(recv)
	}
	// Peel each lower bound, the same look-through resolveFunc uses to find a concrete
	// callee behind a binding var. Divert to the peeled carriers only when a borrow is
	// actually present, so a non-borrow variable read keeps the variable-direct path.
	members := make([]soltype.Type, 0, len(v.LowerBounds))
	sawBorrow := false
	for _, lb := range v.LowerBounds {
		if lb == soltype.Type(v) {
			// A nested mut write such as `obj.p.x = 5` can leave the receiver
			// variable with a vacuous `v <: v` self-edge among its bounds, the same
			// case withoutSelf drops in coalesce. It constrains nothing, so skip it
			// rather than point the read back at the receiver variable.
			continue
		}
		if hasBorrowShape(lb) {
			sawBorrow = true
		}
		members = append(members, peelBorrows(lb))
	}
	if !sawBorrow {
		return v
	}
	return newUnion(nil, members)
}

// peelBorrows strips the borrow wrapper off a concrete carrier, distributing through
// a union so a union of borrows peels each member. A type variable is left as a leaf,
// since recursing into its bounds could loop on a cyclic bound, and constrain handles
// a bare variable on the sub side anyway.
func peelBorrows(t soltype.Type) soltype.Type {
	switch t := t.(type) {
	case *soltype.RefType:
		return t.Inner
	case *soltype.UnionType:
		members := make([]soltype.Type, len(t.Types))
		for i, m := range t.Types {
			members[i] = peelBorrows(m)
		}
		return newUnion(nil, members)
	}
	return t
}

// hasBorrowShape reports whether t is a borrow or a union with a borrow member. It
// gates readCarrier's look-through so only a variable actually holding a borrow
// diverts to the peeled-bound read path.
func hasBorrowShape(t soltype.Type) bool {
	switch t := t.(type) {
	case *soltype.RefType:
		return true
	case *soltype.UnionType:
		for _, m := range t.Types {
			if hasBorrowShape(m) {
				return true
			}
		}
		return false
	}
	return false
}

// sameObjectKeys reports whether two objects carry exactly the same set of property
// names — the join's precondition, since a mut object's field set is invariant.
func sameObjectKeys(a, b *soltype.ObjectType) bool {
	if len(a.Elems) != len(b.Elems) {
		return false
	}
	// A residual object has no settled key set to compare, so it never satisfies the join's
	// invariant-field precondition.
	if soltype.HasResidualElem(a.Elems) || soltype.HasResidualElem(b.Elems) {
		return false
	}
	for _, e := range a.Elems {
		if _, ok := b.Prop(soltype.AsProperty(e).Name); !ok {
			return false
		}
	}
	return true
}

// wrapPromise mints the external `Promise<inner, errT>` face of an async function and
// records its provenance against the function node. errT is the body's throws sink, nil
// when the body has no exceptional exit, and promiseOf resolves that nil to the `never`
// a promise that cannot reject carries.
func (c *checker) wrapPromise(node ast.Node, inner, errT soltype.Type) soltype.Type {
	wrapped := c.ctx.promiseOf(inner, errT)
	c.recordProv(wrapped, node, PromiseWrap)
	return wrapped
}

// genSinks is the per-body generator state inferFunc seeds before walking a `gen fn`.
// `yields` is the sink each `yield` operand is constrained into, the twin of the throws
// sink. `next` is what a `yield` evaluates to, the value a caller sends back in through
// `next(v)`. `ann` is the return annotation when it is a matching generator, which
// genReturn presents as the external type; it is nil otherwise.
type genSinks struct {
	yields soltype.Type
	next   soltype.Type
	ann    *soltype.GeneratorType
	// delegateNexts is what the body's `yield from` operands accept, copied off the
	// funcCtx before it is popped. wrapGenerator meets them to get the external Next.
	delegateNexts []soltype.Type
	// async records the signature's async-ness so wrapGenerator picks Generator or
	// AsyncGenerator after popFuncCtx has already restored the enclosing context.
	async bool
}

// resolveGenSinks seeds a generator body's sinks from its return annotation, before the
// body is walked so each `yield` is checked at its own site.
//
// The annotation names the EXTERNAL generator, so it must be `Generator<Y, R, N>`, or
// `AsyncGenerator<Y, R, N>` when the function is async. A matching one seeds the yield
// sink from Y and `next` from N. Anything else draws a GenReturnNotGeneratorError and
// falls back to the no-annotation seeding.
//
// Without an annotation the yield sink is a fresh variable the yields flow into, and
// `next` is `unknown`. The Next slot is contravariant, so `unknown` is the neutral
// choice there, accepting every value a caller sends through `next(v)`. Inside the
// body a `yield` then evaluates to `unknown`, which needs narrowing before use.
func (c *checker) resolveGenSinks(scope *Scope, node ast.Node, sig ast.FuncSig, lvl int) *genSinks {
	gs := &genSinks{yields: c.freshAt(lvl), next: &soltype.UnknownType{}, async: sig.Async}
	if sig.Return == nil {
		return gs
	}
	annT, ok := c.resolveTypeAnn(scope, sig.Return, lvl)
	if !ok {
		// Unsupported annotation — already reported by resolveTypeAnn. Keep the
		// no-annotation seeding.
		return gs
	}
	g, isGen := annT.(*soltype.GeneratorType)
	if !isGen || g.Async != sig.Async {
		// A non-Generator annotation, or a Generator whose async-ness contradicts the
		// signature (`gen fn () -> AsyncGenerator<…>` and the reverse). Reject it, then
		// recover with the no-annotation seeding so the external face stays
		// Generator-shaped and callers don't cascade.
		c.report(&GenReturnNotGeneratorError{Return: sig.Return, Fn: node, Async: sig.Async})
		return gs
	}
	gs.yields = g.Yield
	gs.next = g.Next
	gs.ann = g
	return gs
}

// genReturn computes a `gen fn`'s external return type, always a generator, since
// calling one returns a generator object rather than the body's value. A matching
// annotation IS that type, with each return point constrained against its `Ret` slot at
// the point's own site. Otherwise the inferred pieces are wrapped, bodyType in the `Ret`
// slot and what the body raises in the generator's Throws. A bodyless `declare gen fn`
// wraps `unknown` rather than the synthetic `undefined`, which would signal that it
// returns nothing.
func (c *checker) genReturn(node ast.Node, gs *genSinks, returnPoints []returnPoint, bodyType, throws soltype.Type, hasBody bool) soltype.Type {
	if gs.ann != nil {
		if hasBody {
			for _, rp := range returnPoints {
				c.constrain(rp.site, rp.t, gs.ann.Ret) // body <: declared Ret
			}
		}
		return gs.ann
	}
	if !hasBody {
		bodyType = &soltype.UnknownType{}
	}
	return c.wrapGenerator(node, gs, bodyType, throws)
}

// wrapGenerator mints the external generator face of a generator function and records
// its provenance (GeneratorWrap) against the function node. A nil throws leaves the
// Throws slot nil, the shorthand for a generator that cannot raise.
//
// Only an unannotated generator reaches here, so the Next slot is inferred. What the
// body delegates to fixes it, since `yield from` forwards a sent value into the
// delegate and so can only accept what the delegate accepts. A body with no delegation
// puts no requirement on the slot and keeps gs.next, the `unknown` resolveGenSinks
// seeded.
func (c *checker) wrapGenerator(node ast.Node, gs *genSinks, bodyType, throws soltype.Type) soltype.Type {
	next := c.meetNexts(gs.delegateNexts)
	if next == nil {
		next = gs.next
	}
	wrapped := &soltype.GeneratorType{
		Yield: gs.yields, Ret: bodyType, Next: next, Throws: throws, Async: gs.async,
	}
	c.recordProv(wrapped, node, GeneratorWrap)
	return wrapped
}

// paramType resolves a param's type: its annotation when present, else a fresh
// inference variable at the current level (the spike's "fresh var per param").
// An unsupported annotation (ok=false) already reported its own error; the param
// adopts a fresh var rather than the `never` placeholder so the body and any
// call site recover against an unconstrained variable instead of cascading
// `<: never` failures.
func (c *checker) paramType(scope *Scope, p *ast.Param, lvl int) soltype.Type {
	t, _ := c.writtenParamType(scope, p, lvl)
	return t
}

// notMovedInto reports whether t is a parameter type a call does not move its argument into
// although the argument may be reference-shaped: a union, an intersection, or a type
// parameter, read through any alias naming one.
func (c *checker) notMovedInto(t soltype.Type) bool {
	switch c.expandAliasChain(t).(type) {
	case *soltype.UnionType, *soltype.IntersectionType, *soltype.TypeVarType:
		return true
	}
	return false
}

// writtenParamType is paramType, and also reports whether the type is the one p's annotation
// names. It is false for an unannotated parameter and for one whose annotation failed to
// resolve, whose type is then inferred from its uses.
func (c *checker) writtenParamType(scope *Scope, p *ast.Param, lvl int) (soltype.Type, bool) {
	if p.TypeAnn != nil {
		// A parameter's annotation sits one position deeper in the input, which flips the
		// variance. reportSelfInInput reads the depth to judge where a `Self` was written.
		c.inputDepth++
		t, ok := c.resolveTypeAnn(scope, p.TypeAnn, lvl)
		c.inputDepth--
		if ok {
			return t, true
		}
	}
	return c.freshAt(lvl), false
}

// inferBorrow types a borrow expression `&p` or `&mut p`. The result is a
// RefType over the operand's carrier, carrying a fresh inferred lifetime. The
// operand is constrained against the wrapper so the existing RefType<:RefType
// and bare<:RefType rules enforce the rest. An immutable operand fails the
// mutability check against `&mut`, and an owned operand satisfies a borrow destination
// the same way a call-site argument does.
//
// The inner is taken directly from the operand rather than a fresh variable, so
// the borrow renders against the operand's actual shape. With `val mut p = {x: 0}`,
// `&mut p` reads as `&mut {x: number}`, and as `&'a mut {x: number}` when the borrow
// reaches an output.
//
// `&p` and `&mut p` are the explicit borrow form. A binding initializer uses one of
// them to choose "borrow" over "move", as in `val q = &p` and `val q = &mut p`, so
// the borrow leaves the source usable where a bare `val q = p` would consume it.
func (c *checker) inferBorrow(scope *Scope, lvl int, e *ast.BorrowExpr) soltype.Type {
	c.emitBorrow(e)
	// D16's rules read the borrow's lifetime, which is known once its type is recorded.
	defer c.noteFrameBorrow(scope, e)
	// The operand's events are emitted while it is inferred, so a literal operand hands its
	// borrows to e once that is done.
	defer c.holdLiteralBorrows(e)
	// PR 4. An explicit borrow of a field path takes the receiver-bounded
	// lifetime of the implicit read at field granularity. The dispatch covers
	// both `MemberExpr` and the constant-string `IndexExpr` form, so
	// `&mut obj["foo"]` behaves the same as `&mut obj.foo`. A `&mut` of a
	// reference-shaped field has to go through this path. The ordinary borrow
	// path would reject it as a mutability mismatch against the immutable
	// wrap PR 4's `fieldReadBorrow` puts on an implicit read.
	//
	// A path holding an optional link, such as `&a?.b`, may short-circuit to `undefined`,
	// which no field of the receiver holds. Neither the field-path borrow nor the ordinary
	// borrow bounds such a borrow by its receiver, so the borrow is reported as unsupported
	// once the chain is inferred.
	if hasOptionalLink(e.Arg) {
		c.inferExpr(scope, lvl, e.Arg)
		t := c.reportUnsupportedFeature(e, "borrow of an optional chain")
		c.recordType(e, t)
		return t
	}
	switch arg := e.Arg.(type) {
	case *ast.MemberExpr:
		if arg.Prop != nil && arg.Prop.Name != "" {
			return c.inferBorrowOfMember(scope, lvl, e, arg.Object, arg.Prop.Name, arg.Prop, arg)
		}
	case *ast.IndexExpr:
		if name, ok := constStringKey(arg.Index); ok {
			return c.inferBorrowOfMember(scope, lvl, e, arg.Object, name, arg.Index, arg)
		}
	}
	if !e.Mut {
		sub, hadUndefined := c.borrowedElement(lvl, e.Arg, c.inferExpr(scope, lvl, e.Arg))
		return c.orUndefined(e, c.wrapBorrow(e, lvl, sub, false), hadUndefined)
	}
	// A `&mut` borrow mutates what it borrows, so an owned layer of a binding needs a `mut`
	// binding, which ownedMutation checks. The borrow then lends exactly the operand's
	// own shape, so nothing is left to constrain.
	sub, place := c.inferPlace(scope, lvl, e.Arg)
	sub, hadUndefined := c.borrowedElement(lvl, e.Arg, sub)
	return c.orUndefined(e, c.wrapBorrow(e, lvl, sub, c.ownedMutation(e, sub, place)), hadUndefined)
}

// borrowedElement returns what `&arg` or `&mut arg` borrows when `arg` reads an element, where t
// is the type of the read.
//
// A read that may find no element has its `undefined` removed, and hadUndefined is true. The
// caller adds it back beside the borrow.
//
// A lent element typed as a union is returned as one borrow of the whole element. A read of
// `arr[0]` off `arr: &'a Array<{x: number} | string>` yields `&'a {x: number} | string`, and
// this returns `&'a ({x: number} | string)`. The borrow is `&mut` when every borrow in t is.
//
// Any other t is returned as it is.
func (c *checker) borrowedElement(lvl int, arg ast.Expr, t soltype.Type) (elem soltype.Type, hadUndefined bool) {
	index, isIndex := arg.(*ast.IndexExpr)
	if !isIndex {
		return t, false
	}
	read := c.elementReads[index]
	t, hadUndefined = c.stripUndefinedFromElementRead(index, t)
	u, isUnion := t.(*soltype.UnionType)
	if !isUnion || !read.lent {
		return t, hadUndefined
	}
	mut := true
	var lts []soltype.Lifetime
	for _, m := range u.Types {
		if ref, isRef := m.(*soltype.RefType); isRef {
			mut = mut && ref.Mut
			lts = append(lts, ref.Lt)
		}
	}
	inner, ok := peelBorrows(t).(soltype.RefInner)
	if !ok {
		return t, hadUndefined
	}
	return &soltype.RefType{Mut: mut, Lt: c.ctx.joinLifetimes(lvl, lts), Inner: inner}, hadUndefined
}

// stripUndefinedFromElementRead returns t, the type of the read e, without its `undefined` when
// e reads an element the receiver may not hold. hadUndefined is true in that case. Any other t is
// returned as it is, and so is an element that is only ever `undefined`.
func (c *checker) stripUndefinedFromElementRead(e ast.Expr, t soltype.Type) (elem soltype.Type, hadUndefined bool) {
	index, isIndex := e.(*ast.IndexExpr)
	if !isIndex || !c.elementReads[index].mayBeAbsent {
		return t, false
	}
	present, ok := narrowUnionMembers(t, func(m soltype.Type) bool {
		_, isUndefined := m.(*soltype.UndefinedType)
		return !isUndefined
	})
	if !ok {
		return t, false
	}
	return present, true
}

// orUndefined returns `borrow`, the type of the borrow expression e, joined with `undefined` when
// mayBeAbsent is set, and records the result on e.
func (c *checker) orUndefined(e *ast.BorrowExpr, borrow soltype.Type, mayBeAbsent bool) soltype.Type {
	if !mayBeAbsent {
		return borrow
	}
	t := newUnion(nil, []soltype.Type{borrow, &soltype.UndefinedType{}})
	c.recordType(e, t)
	return t
}

// wrapBorrow wraps an already-typed operand in a `&` or `&mut` borrow, the
// shared core of inferBorrow's main path and the namespace fallback in
// inferBorrowOfMember. checked marks an operand whose mutability its binding already
// decided, which skips the operand's own constraint against the borrow. The operand's ErrorType recovery sentinel passes
// through unchanged so a reported diagnostic does not cascade a second one.
// A primitive, function, or promise reports the non-borrowable diagnostic and
// builds the wrapper around a fresh inner var, keeping the surrounding
// expression cascade-safe.
func (c *checker) wrapBorrow(e *ast.BorrowExpr, lvl int, sub soltype.Type, checked bool) soltype.Type {
	if _, ok := sub.(*soltype.ErrorType); ok {
		c.recordType(e, sub)
		return sub
	}
	var inner soltype.RefInner
	constrainable := true
	switch s := sub.(type) {
	case *soltype.RefType:
		inner = s.Inner
	case *soltype.TypeVarType:
		// A read of a `var` binding is a variable whose lower bound is the value it holds,
		// `{x: number}` for `var mut q = {x: 0}`. The borrow wraps that value. Wrapping
		// the variable itself would constrain it against a borrow of itself, so the value's
		// immutable inner would reach the variable and then fail the `&mut` it now sits under.
		// A variable that holds no known owned value, such as an unannotated parameter's, is
		// wrapped as it is.
		if carrier := c.ownedCarrier(s); carrier != nil {
			inner = carrier
		} else {
			inner = s
		}
	case soltype.RefInner:
		// ObjectType or TupleType, both valid borrow inners.
		inner = s
	default:
		// A primitive, function, or promise is not a RefInner and has nothing
		// to borrow. Routing `5 <: &T` through bare<:RefType would raise a
		// second "cannot constrain" diagnostic on top of the single
		// non-borrowable report, so the constrain step is skipped.
		c.reportUnsupportedFeature(e, "borrow of a non-borrowable type")
		inner = c.freshAt(lvl)
		constrainable = false
	}
	lt := c.ctx.freshLifetime(lvl)
	target := c.borrowOf(e, lt, inner)
	c.recordProv(target, e, BorrowExprOrigin)
	// borrowOf has already checked each borrow member of a union.
	if constrainable && !checked && !isBorrowUnion(inner) {
		c.constrain(e, sub, target)
	}
	c.recordType(e, target)
	return target
}

// borrowOf returns the type of the borrow expression e over a value of type inner, at the
// lifetime lt. A union is borrowed member by member, as DistributeRef describes, so
// `&mut p` of `p: {x: number} | string` is `&mut {x: number} | string`.
//
// A union member that is itself a borrow is reborrowed. An immutable reborrow of an immutable
// borrow is a copy, so it keeps that borrow's lifetime. Any other reborrow is taken at lt, and
// the member is constrained against it, which reports a `&mut` over an immutable borrow.
func (c *checker) borrowOf(e *ast.BorrowExpr, lt soltype.Lifetime, inner soltype.RefInner) soltype.Type {
	union, isUnion := inner.(*soltype.UnionType)
	if !isUnion {
		return &soltype.RefType{Mut: e.Mut, Lt: lt, Inner: inner}
	}
	members := make([]soltype.Type, len(union.Types))
	for i, member := range union.Types {
		members[i] = member
		held, isRef := member.(*soltype.RefType)
		if !isRef || (!e.Mut && !held.Mut) {
			continue
		}
		reborrow := &soltype.RefType{Mut: e.Mut, Lt: lt, Inner: held.Inner}
		c.constrain(e, held, reborrow)
		members[i] = reborrow
	}
	return soltype.DistributeRef(&soltype.RefType{Mut: e.Mut, Lt: lt, Inner: &soltype.UnionType{Types: members}})
}

// inferBorrowOfMember types `&obj.f` and `&mut obj.f`, plus the constant-string
// index form `&obj["foo"]` and `&mut obj["foo"]`, applying PR 4 rule 4. It
// reads the field as a borrow bounded by the receiver at the requested
// mutability. An owned receiver mints a fresh lifetime. A borrowed receiver's
// lifetime passes through. A `&mut` borrow requires the receiver to support a
// mutable view of the field, expressed as the same mutable inexact requirement
// inferMemberAssign uses for `obj.f = v`. The receiver is resolved through
// resolvePath rather than inferExpr so a namespace receiver walks through.
//
// A namespace receiver names a namespace value, not a field of a value object.
// `&Foo.bar` for namespace `Foo` is the form that hits this case. There is no
// receiver region to bound the borrow's lifetime. The namespace case resolves
// the member through resolveNamespaceMember and falls through to wrapBorrow on
// the resolved value, matching the pre-PR-4 path.
//
// Path-granular tracking that leaves a disjoint sibling such as `obj.g`
// independently usable is the partial-moves work in PR 7. PR 4 ships only the
// typing rule.
//
// The arguments name the parts of the field access uniformly across the two
// shapes the dispatch in inferBorrow accepts. recvExpr is the receiver
// expression. propName is the field name, taken from a dot identifier or a
// constant-string index key. provNode is the AST node that owns blame for the
// fresh check var's provenance, either the `.prop` identifier or the string
// literal key. accessNode is the whole MemberExpr or IndexExpr, used for the
// Info record on the inner access shape.
func (c *checker) inferBorrowOfMember(scope *Scope, lvl int, e *ast.BorrowExpr, recvExpr ast.Expr, propName string, provNode ast.Node, accessNode ast.Expr) soltype.Type {
	obj := c.resolvePath(scope, lvl, recvExpr, true)
	if obj.err {
		recovery := soltype.Type(&soltype.ErrorType{})
		c.recordType(accessNode, recovery)
		c.recordType(e, recovery)
		return recovery
	}
	if obj.ns != nil && !obj.ns.holdsMember(propName) && obj.ns.AsValue != nil && len(obj.ns.AsValue.Schemes) > 0 {
		// A name the namespace does not hold is a field of the value bound beside it, as
		// `state` is in `&mut counter.state`, so it borrows like a field of any receiver.
		value := c.bindingValue(lvl, *obj.ns.AsValue)
		obj = pathResult{value: value, place: asValuePlace(obj.place, value)}
	}
	if obj.ns != nil {
		// `Foo.bar` for a namespace `Foo` names a namespace value, not a field
		// of a value receiver. resolveNamespaceMember records the resolved
		// value's type on accessNode and reports an unknown name. The wrap
		// then runs on the value with no receiver-bounded lifetime.
		nsResult := c.resolveNamespaceMember(lvl, accessNode, provNode, obj.ns, obj.place, propName)
		sub := c.demandValue(nsResult, accessNode)
		return c.wrapBorrow(e, lvl, sub, false)
	}
	recv := obj.value
	if _, ok := recv.(*soltype.ErrorType); ok {
		c.recordType(accessNode, recv)
		c.recordType(e, recv)
		return recv
	}
	// Borrowing a field reads its place, so `&obj.f` emits a read of `obj.f`. The receiver
	// resolved with objPos set, so it emitted no read of the whole receiver that would
	// collide with a partial move of a sibling.
	c.emitMemberRead(accessNode)
	// A `&mut` borrow of a field mutates the receiver's value. An owned layer of a binding
	// needs a `mut` binding, which ownedMutation checks, and then asks the receiver only to
	// hold the field.
	ownedMut := e.Mut && c.ownedMutation(e, recv, obj.place)
	recvCarrier, _, recvLts := unwrapBorrows(recv)
	var recvLt soltype.Lifetime
	if len(recvLts) > 0 {
		recvLt = c.ctx.joinLifetimes(lvl, recvLts)
	}
	// Read-after-write cache. A usage-inferred receiver may carry a recorded
	// write for this field. Take the cached value as the field's static shape
	// so the explicit borrow uses the same precise type the implicit read
	// would. The cache is keyed on a TypeVar receiver, matching the gate
	// inferMemberAssign uses when it records a write.
	var cachedT soltype.Type
	if c.fn != nil {
		if v, ok := recvCarrier.(*soltype.TypeVarType); ok {
			if t, found := c.fn.written[fieldKey{recvID: v.ID, field: propName}]; found {
				cachedT = t
			}
		}
	}
	// The constraint validates that the receiver supports the requested view
	// of this field. A `&mut` lowers to the mutable inexact requirement
	// inferMemberAssign uses for `obj.f = v`. A `&` lowers to the ordinary
	// immutable inexact read requirement. The requirement's fresh field var
	// is consumed here for the check only. The borrow returned to the caller
	// wires its Inner to the receiver's static property type when one is
	// known, so the wrap survives coalescing.
	//
	// Routing the result through the fresh field var would let the co-occurrence
	// pass widen it into a union node that is not a `RefInner` and peel the borrow
	// wrapper away. The pass widens because the mut-context flag pins the field
	// invariant, so the same var occurs in both polarities.
	fieldVar := c.freshAt(lvl)
	c.recordProv(fieldVar, provNode, MemberAccess)
	propSelection := soltype.ObjectType{
		Elems:   []soltype.ObjTypeElem{&soltype.PropertyElem{Name: propName, Type: fieldVar}},
		Inexact: true,
	}
	if e.Mut && !ownedMut {
		mutPropSelection := &soltype.RefType{
			Mut:   true,
			Lt:    c.ctx.freshLifetime(lvl),
			Inner: &propSelection,
		}
		c.constrain(e, recv, mutPropSelection)
	} else {
		c.constrain(e, recvCarrier, &propSelection)
	}
	// Choose the inner so the borrow wrapper survives. The co-occurrence pass
	// peels any borrow whose inner is the bare field var `fieldVar`, so giving the
	// result a concrete inner is what keeps it rendering as a `RefType`. Pick
	// the most precise shape available: a read-after-write cache hit first,
	// then the property type from the receiver's annotation, and `fieldVar` itself
	// only when neither is known. A field that holds a borrow lends its referent,
	// as the borrow-field rule below sets out, and any other field is re-wrapped at
	// the receiver's lifetime.
	var inner soltype.RefInner = fieldVar
	var fieldT soltype.Type
	if cachedT != nil {
		fieldT = cachedT
	} else if recvObj, ok := recvCarrier.(*soltype.ObjectType); ok {
		if prop, ok := recvObj.Prop(propName); ok {
			fieldT = prop.Type
		}
	}
	fieldBorrow, _ := fieldT.(*soltype.RefType)
	if ri, ok := fieldT.(soltype.RefInner); ok && fieldBorrow == nil {
		inner = ri
	}
	lt := recvLt
	if lt == nil {
		lt = c.ctx.freshLifetime(lvl)
	}
	var target soltype.Type
	if fieldBorrow == nil {
		target = c.borrowOf(e, lt, inner)
	} else {
		// A field that holds a borrow lends its referent, so `&obj.f` with `f: &'a T`
		// borrows T rather than the borrow in `f`.
		lent := &soltype.RefType{Mut: e.Mut, Lt: lt, Inner: fieldBorrow.Inner}
		target = lent
		switch {
		case !e.Mut && !fieldBorrow.Mut:
			// An immutable borrow can be copied, so the result keeps the field's lifetime
			// and outlives the receiver, as `f` itself does.
			lent.Lt = fieldBorrow.Lt
		default:
			// The result borrows through the borrow in `f`, so it cannot outlive that
			// borrow, and a `&mut obj.f` needs `f` to hold a mutable borrow.
			c.constrain(e, fieldBorrow, lent)
		}
	}
	c.recordProv(target, e, BorrowExprOrigin)
	// Record on the access node the shape an implicit read would produce.
	// fieldReadBorrow makes the same wrap decision valueProp uses, so hover
	// on the inner `obj.f` reads the same whether it stands alone or under
	// `&obj.f` or `&mut obj.f`.
	c.recordType(accessNode, c.fieldReadBorrow(fieldVar, recv, propName, lvl))
	// An optional field may be absent, so its borrow is the borrow or `undefined`, the same
	// value fieldReadBorrow gives an unwritten read of the field.
	result := target
	if prop, declared := c.declaredField(recv, propName); declared && prop.Optional {
		result = newUnion(nil, []soltype.Type{target, &soltype.UndefinedType{}})
	}
	c.recordType(e, result)
	return result
}

// inferCall types a function application. It types the callee and each argument,
// allocates a fresh result var, and constrains callee <: fn(args) -> res — the
// production form of the spike's *App case. The result var picks up the callee's
// return type (covariantly) and renders as that once coalesced; an arity or
// argument mismatch surfaces as a constraint error stamped with the call's span.
//
// Error recovery: a call to a known function still yields that function's
// declared return type even when the arguments don't match, so a downstream
// expression sees the real return type rather than a poisoned `never`. constrain
// short-circuits its FuncType arity arm before propagating the return into res,
// so the return is wired through directly here. The callee is concrete either as a
// bare FuncType (an inline callee) OR as a var whose lower bound is a FuncType (a
// named/generalized callee, which inferIdent now resolves through instantiate — see
// resolveFunc). The one exception is a var callee whose quantified bound is not bound in
// place, as applyCallShape describes. The signature resolved here is one instantiation of
// that bound and the constraint below makes another, so wiring this one's return in would
// put a second copy of the binder's lifetimes into the result, and such a callee recovers
// through the constraint alone.
//
// PR4 adds two #677 pieces: an EXACT all-required call callShapeParams, and the extra-arg
// lint that rejects passing more arguments than a concrete callee declares.
func (c *checker) inferCall(scope *Scope, lvl int, e *ast.CallExpr) soltype.Type {
	return c.inferCallWithArgTypes(scope, lvl, e, nil)
}

// inferCallWithArgTypes is inferCall with preset argument types. An argument preset
// holds takes that type rather than being inferred. A nil preset infers every
// argument.
func (c *checker) inferCallWithArgTypes(scope *Scope, lvl int, e *ast.CallExpr, preset map[ast.Expr]soltype.Type) soltype.Type {
	return c.chainValue(lvl, c.resolveCallPath(scope, lvl, e, preset), e)
}

// resolveCallPath types the call e as a link of a member, index, or call chain. The
// result's value is the call's return type. shortCircuits is set when the call's own
// `?(` or an optional link in its callee may short-circuit. preset is the one
// inferCallWithArgTypes takes.
func (c *checker) resolveCallPath(scope *Scope, lvl int, e *ast.CallExpr, preset map[ast.Expr]soltype.Type) pathResult {
	// Every call runs these steps in this order:
	//
	//  1. Read the enclosing statement's CFG point and note the call site.
	//  2. Resolve the callee. A bare name bound to an overload set resolves to the set,
	//     and any other callee is inferred.
	//  3. Emit the receiver's ownership event, which comes before every argument's event.
	//  4. Type the arguments.
	//  5. Apply the arguments, to the arm an overload set picks or to the one signature.
	//  6. Record the argument effects of the signature they were applied to.
	//
	// The CFG point comes first because inferring a child that contains statements, such
	// as an `if` argument, overwrites c.fn.currentStmt. Reading it afterward would find an
	// inner branch instead of this call's statement. The callee comes before the arguments
	// so moves and borrows record in evaluation order. In `obj.m(take(obj))` the receiver
	// read comes before the move.
	_, hasCallRef := c.currentStmtRef()
	eventRef, hasEventRef := c.eventStmtRef()
	ltMark := c.ctx.lifetimeCounter
	if hasEventRef {
		c.noteCallee(e)
	}
	target := c.inferCallTarget(scope, lvl, e)
	if hasEventRef {
		c.emitReceiverFlow(lvl, e, eventRef)
	}
	// The callee is resolved and instantiated, so a closure argument's parameters can take
	// their types from the parameter the closure fills before its body is walked.
	c.setArgClosureContexts(e, target, preset)
	args := c.inferCallArgs(scope, lvl, e, preset)
	var ret soltype.Type
	var fn *soltype.FuncType
	if target.overloads != nil {
		ret, fn = c.resolveOverload(lvl, *target.overloads, args, e)
	} else {
		ret, fn = c.applyCallShape(lvl, e, target.callee, target.fn, target.secondInstance, args)
	}
	c.recordCallArgEffects(e, fn, args, hasCallRef)
	if hasEventRef {
		// Calling a closure runs its body, and a callee handed a closure may call it during
		// the call. Neither depends on the signature, so a callee whose signature is still a
		// variable runs its closures too. A recursive call of a script `fn` inside its own
		// body has such a callee.
		c.emitClosureRuns(e, eventRef)
		if fn != nil {
			// A closure passed to a parameter that keeps it may run during a later call, the
			// same as one stored into a module-level binding.
			c.noteRetainedClosureArgs(e, fn, eventRef)
		}
	}
	recv, self := c.calleeReceiver(e.Callee)
	c.markTiedCallLifetimes(ltMark, fn, recv, self, &soltype.TupleType{Elems: args}, ret)
	if hasEventRef {
		c.emitArgFlows(e, fn, eventRef)
		c.emitCallEnd(e, fn, eventRef)
	}
	// A module-level receiver outlives every local, so an argument its method stores there
	// escapes. A destination typed by an inference variable has no ownership yet, so D9 decides
	// it from the enclosing function's parameter once the body is walked.
	c.noteOpenEscapes(scope, e, fn)
	c.recordType(e, ret)
	return pathResult{value: ret, shortCircuits: target.shortCircuits}
}

// callTarget is what a call applies its arguments to. overloads is non-nil when the
// callee carries several signatures, and the call picks one of them. Otherwise callee is
// the inferred callee, and fn is its single signature, or nil when that is not yet known.
// secondInstance marks an fn that is one instantiation of a variable callee's quantified
// bound, while constraining callee makes another. shortCircuits is the flag pathResult
// documents, read off the callee and the call's own `?(`.
type callTarget struct {
	overloads      *ValueBinding
	callee         soltype.Type
	fn             *soltype.FuncType
	secondInstance bool
	shortCircuits  bool
}

// inferCallTarget resolves e's callee and returns what the call applies its arguments to.
// It infers none of the arguments.
func (c *checker) inferCallTarget(scope *Scope, lvl int, e *ast.CallExpr) callTarget {
	// A direct call to an overloaded name resolves against the overload set through
	// resolveOverload, a phase distinct from constrain, so the disjunction stays out of
	// the lattice. A call through an intermediate binding, as in `g = f; g(x)`, does not
	// match here. It reaches the IntersectionType arm of constrain instead.
	//
	// The callee's display type is recorded for Info through overloadDisplayType, which
	// coalesces the schemes rather than instantiating them. resolveOverload does the only
	// per-arm instantiation the call needs.
	if ident, ok := e.Callee.(*ast.IdentExpr); ok {
		if b, found := c.lookupValueBinding(scope, ident.Name); found && b.IsOverloaded() {
			c.recordType(e.Callee, overloadDisplayType(b))
			// The callee links to the set's first arm. resolveOverload replaces the link with
			// the arm the call matches, so a call no arm accepts still reaches a declaration.
			c.recordDecl(ident, b)
			return callTarget{overloads: &b}
		}
	}
	callee, shortCircuits := c.inferCallee(scope, lvl, e)
	// A member read called on the spot runs against its receiver, so it needs no binding.
	c.markInferredRecvReadCalled(e.Callee)
	target := c.calleeTarget(lvl, e, callee, c.calleeFreshlyInstantiated(scope, e))
	target.shortCircuits = shortCircuits
	return target
}

// inferCallee infers e's callee and returns the value the call applies its arguments to,
// along with the flag pathResult documents as shortCircuits. A member, index, or call
// callee resolves as an inner link of the chain the call continues, so `a?.b()` calls
// the `b` read off a defined `a`. A callee written `f?()` has its `null` and
// `undefined` members removed.
func (c *checker) inferCallee(scope *Scope, lvl int, e *ast.CallExpr) (soltype.Type, bool) {
	var callee soltype.Type
	shortCircuits := false
	switch e.Callee.(type) {
	case *ast.MemberExpr, *ast.IndexExpr, *ast.CallExpr:
		// The callee is the outermost place the call reads, so it resolves with objPos
		// false and records its own use, as inferExpr would. It marks its lifetimes for the
		// same reason.
		c.markLifetimes(e.Callee)
		r := c.resolvePath(scope, lvl, e.Callee, false)
		callee = c.demandValue(r, e.Callee)
		shortCircuits = r.shortCircuits && !r.err && r.ns == nil
	default:
		callee = c.inferExpr(scope, lvl, e.Callee)
	}
	if e.OptChain {
		var nullable bool
		callee, nullable = definedReceiver(callee)
		shortCircuits = shortCircuits || nullable
	}
	return callee, shortCircuits
}

// isFunctionTop reports whether t is `function`, or a type parameter whose declared bound is
// `function`. An inference variable is read as the type its lower bounds settled on, and an
// alias, a `typeof` and a borrow are read through.
func (c *checker) isFunctionTop(t soltype.Type) bool {
	t = soltype.CarrierOf(t)
	// A rigid type parameter keeps its declared bound, which coalescing would not read.
	if v, isVar := t.(*soltype.TypeVarType); isVar && v.Rigid == nil {
		t = groundedCarrier(t)
	}
	t = c.ctx.expandedCarrier(t)
	switch p := t.(type) {
	case *soltype.FunctionTopType:
		return true
	case *soltype.TypeVarType:
		if p.Rigid == nil {
			return false
		}
	case *soltype.SkolemType:
	default:
		return false
	}
	bound, ok := paramUpperBound(t)
	if !ok {
		return false
	}
	_, isTop := c.ctx.expandedCarrier(bound).(*soltype.FunctionTopType)
	return isTop
}

// calleeFreshlyInstantiated reports whether e's callee is a name whose binding generalized,
// so reading it instantiated the binding's scheme for this call alone. Every variable the
// scheme quantifies is then a copy no other expression reads.
func (c *checker) calleeFreshlyInstantiated(scope *Scope, e *ast.CallExpr) bool {
	ident, ok := e.Callee.(*ast.IdentExpr)
	if !ok {
		return false
	}
	b, found := c.lookupValueBinding(scope, ident.Name)
	if !found || len(b.Schemes) != 1 || b.Nominal != nil {
		return false
	}
	_, poly := b.Schemes[0].(*PolyScheme)
	return poly
}

// calleeTarget returns what a call applies its arguments to, given the callee value
// inferCallee returned. fresh is calleeFreshlyInstantiated's answer for e.
func (c *checker) calleeTarget(lvl int, e *ast.CallExpr, callee soltype.Type, fresh bool) callTarget {
	// The value of a `declare` class whose every constructor is private carries no
	// constructor. The call is reported here, by name, and the error sentinel stands in for
	// the callee so nothing else reports the same call.
	if obj, ok := c.classValueCarrier(callee); ok && c.notConstructible(obj) {
		c.report(&NotConstructibleError{Node: e, Class: obj.Class})
		return callTarget{callee: &soltype.ErrorType{}}
	}
	// A `function` says nothing about the parameters it takes, so no argument list can be
	// checked against it. Constraining it against the call shape would report the mismatch
	// as two function types, so the call is reported here instead.
	if c.isFunctionTop(callee) {
		c.report(&CallOfFunctionTopError{Node: e})
		return callTarget{callee: &soltype.ErrorType{}}
	}
	// A member callee whose type is an intersection of function arms is an overloaded
	// method, since memberValue gathers a multi-signature method's arms into an
	// IntersectionType. Resolving one arm here through resolveOverload, the method analogue
	// of the direct overloaded-name call above, keeps the disjunction out of the callee <:
	// callShape constraint and reuses the declaration-order deferral for an unconstrained
	// argument (E1). A `g = f; g(x)` call through an intermediate binding has an ident
	// callee, not a member one, so it stays on the value-position intersection path in
	// constrain.
	if _, isMember := e.Callee.(*ast.MemberExpr); isMember {
		if arms, ok := funcIntersectionArms(callee); ok {
			return armsTarget(arms)
		}
	}
	// A class value whose constructor is overloaded resolves through the arms its
	// ConstructorElem carries, for the reason an overloaded method does. `Array(3)` and
	// `Array(1, 2, 3)` select different arms, so the set is weighed per arm rather than
	// folded into one callee <: callShape constraint.
	if arms, ok := c.ctorOverloadArms(callee); ok {
		return armsTarget(arms)
	}
	// Instantiate a generic callee so each call binds its type parameters and lifetime
	// parameters independently. A rank-2 callback param is an unfreshened MonoScheme, so
	// this keeps its `T` per-call, and a method value keeps its `'a` per-call the same way.
	if ft, ok := callee.(*soltype.FuncType); ok && quantified(ft) {
		callee = c.ctx.instantiateFuncBinder(ft, lvl)
	}
	// Resolve the callee to the positional shapes the argument and arity rules read. This is the
	// same callCandidates the per-arm trial in resolveOverload reads, so a rest slot means the
	// same thing on both paths: a tuple rest expands to plain positions, and a union-of-tuples
	// rest yields one shape per member. It runs after the generic instantiation above so a shape
	// carries the call's own type-parameter bindings rather than the binder's.
	fn, resolved := resolveFunc(callee)
	// A class value's constructor carries the class's parameters as its own binder, and the
	// value reaches here as an object or as a variable bounded by one, so the instantiation
	// above did not reach it. A generic function read through its name reaches here the same
	// way, as a variable whose lower bound is the signature. Each call binds the parameters
	// afresh here. For a class value the instantiated signature also stands in for the callee
	// from now on. Constraining the object itself would instantiate the binder a second time
	// through the object arm, and the result would then carry two instances of the class that
	// no member lookup could pick between. A callee whose binder is bound in place is replaced
	// the same way. Any other callee keeps receiving the call shape itself, so a variable's
	// later lower bound is still checked against it.
	// secondInstance marks a resolved signature that is one instantiation of a var
	// callee's quantified bound while the callee <: callShape constraint in
	// applyCallShape makes another, for the reason inferCall's doc comment gives.
	secondInstance := false
	if resolved && quantified(fn) {
		_, isClassValue := c.classValueCarrier(callee)
		if fresh && (isClassValue || isSoleSignature(callee, fn)) && c.ctx.binderMintedAt(fn, lvl) {
			// Reading the name copied the binder along with the links the declaration's bodies
			// recorded on its type parameters. In `fn f<T>({x :: T}) -> T`, the variable the
			// pattern reads `x` into has `T` as an upper bound, and a class's member bodies
			// link the class's parameters the same way. These copies belong to this call, so
			// the call binds them where they stand. Copying the binder again would leave the
			// links naming the first copy, and the argument for `x` would never reach the `T`
			// the return reads.
			//
			// binderMintedAt confirms the binder holds this read's copies and no lifetime
			// parameter whose bounds would need rewriting. No later lower bound reaches a copy
			// this call alone reads, so the bound signature replaces the callee. A function
			// callee must hold fn as its only signature for that. `val g = if c { id } else
			// { num }` gives `g` two, and a call to `g` is checked against both through `g`.
			fn = c.ctx.bindFuncBinderInPlace(fn)
			callee = fn
		} else {
			fn = c.ctx.instantiateFuncBinder(fn, lvl)
			if isClassValue {
				callee = fn
			} else {
				secondInstance = true
			}
		}
	}
	if resolved {
		cands := c.ctx.callCandidates(fn, newSeenPairs())
		if len(cands) > 1 {
			// The callee admits the call when SOME shape admits it, which is the disjunction an
			// overload set already resolves. `next(...value: [] | [TNext])` accepts both
			// `i.next()` and `i.next(v)`, and rejects a wrong `v` against the element rather
			// than against the slot. Routing here rather than into a single callee <: callShape
			// constraint keeps that choice where choosing belongs.
			return armsTarget(cands)
		}
		fn = cands[0]
	}
	if !resolved {
		fn = nil
	}
	return callTarget{callee: callee, fn: fn, secondInstance: secondInstance}
}

// isSoleSignature reports whether callee is a variable whose only lower bound is fn.
func isSoleSignature(callee soltype.Type, fn *soltype.FuncType) bool {
	v, ok := callee.(*soltype.TypeVarType)
	return ok && len(v.LowerBounds) == 1 && v.LowerBounds[0] == soltype.Type(fn)
}

// armsTarget returns a call target that picks one of arms, each wrapped as a monomorphic
// scheme so resolveOverload trials it the way it trials a named overload set's arms.
func armsTarget(arms []*soltype.FuncType) callTarget {
	schemes := make([]TypeScheme, len(arms))
	for i, arm := range arms {
		schemes[i] = &MonoScheme{Ty: arm}
	}
	return callTarget{overloads: &ValueBinding{Schemes: schemes}}
}

// applyCallShape applies args to callee, whose single signature is fn, or nil when that is
// not yet known. It returns the call's type and fn.
//
// The call's type always receives what constraining callee against the call shape
// produces. secondInstance says whether fn's return also flows into it:
//
//   - secondInstance is false when fn is the only copy of the signature the call makes.
//     In `fn inc(x: number) -> number` the call `inc(1)` has a signature with no binder
//     to instantiate. A class value such as `Box(5)` has its callee replaced by fn. So
//     does a generic function called through its name, as `id(5)` is for
//     `fn id<T>(x: T) -> T`, since calleeTarget binds that read's copy of the binder in
//     place. fn.Ret flows into the call's type, so `inc("a")` still has type `number`
//     after its argument is reported.
//   - secondInstance is true when callee is any other variable whose bound is quantified.
//     With `val o = {f: id}`, the call `o.f(5)` reads a callee whose bound is
//     `fn <T>(x: T) -> T`. inferCallTarget instantiates that bound once to produce fn,
//     and constraining callee against the call shape instantiates it again with a fresh
//     `T`. Only that second copy carries `5` to the call's type, so fn.Ret is left out.
func (c *checker) applyCallShape(lvl int, e *ast.CallExpr, callee soltype.Type, fn *soltype.FuncType, secondInstance bool, args []soltype.Type) (soltype.Type, *soltype.FuncType) {
	resolved := fn != nil
	// These are the CALL SHAPE's parameters, built from the argument types, not the callee's.
	// The constraint below is
	// `callee <: callShape`, and under #677's accept-set reading the callee is the side that
	// demands arguments while the call shape is the side that provides them.
	callShapeParams := make([]*soltype.FuncParam, len(args))
	for i, t := range args {
		callShapeParams[i] = &soltype.FuncParam{Type: t}
	}
	res := c.freshAt(lvl)
	c.recordProv(res, e, Application)

	// Arity lints (#677 §4.2.3): a DIRECT call rejects too-many AND too-few arguments, for exact
	// and inexact callees alike, since supplying extras to a call you can see is a mistake even
	// where the lattice tolerates them. They fire only for a concrete callee. When one fires the
	// parameter list is reshaped into the callee's accept-set so the synth's gate does not also
	// report arity: too-many truncates, too-few pads with fresh vars that constrain nothing.
	switch {
	case resolved && !hasRest(fn) && len(callShapeParams) > len(fn.Params):
		// A rest param survives expansion only when it binds an unbounded number of args,
		// so it absorbs any number of trailing ones and is never "too many". Only a
		// fixed-arity callee trips this lint.
		c.errs = append(c.errs, &TooManyArgsError{Call: e, Fn: fn})
		callShapeParams = callShapeParams[:len(fn.Params)]
	case resolved && len(callShapeParams) < requiredCount(fn):
		c.errs = append(c.errs, &NotEnoughArgsError{Call: e, Fn: fn})
		// Pad to whichever is larger, the declared parameter count or the required count.
		// The expansion above makes them equal for a callee whose rest parameter is an exact
		// tuple, but an INEXACT tuple rest is left unexpanded and can require more arguments
		// than it declares parameters: `fn (a: number, ...args: [string, boolean, ...]) -> R`
		// declares two and requires three. Padding to the parameter count alone would leave
		// the list below the accept-set floor, so the gate would report an arity mismatch on
		// top of the lint that just fired.
		want := max(len(fn.Params), requiredCount(fn))
		padded := make([]*soltype.FuncParam, want)
		for i := copy(padded, callShapeParams); i < want; i++ {
			padded[i] = &soltype.FuncParam{Type: c.freshAt(lvl)}
		}
		callShapeParams = padded
	}

	if resolved {
		// Checking each argument against its parameter here, with the argument as
		// the site, blames a mismatch on the argument. Through the call shape below, the
		// blame would land on the whole call whenever the argument's type was written
		// elsewhere, as `s` in `add(1, s)` after `val s: string = "x"`. Each argument also
		// reports on its own, so `add(a, a)` names both.
		//
		// The arguments are checked here only when fn is the callee's whole signature. A
		// variable callee with several lower bounds is left to the call shape, which checks
		// the arguments against every bound and not only the one fn was read from, as
		// `val f = if c { f1 } else { f2 }` gives. A generic callee is left to it as well. The
		// call shape instantiates its signature again, and checking fn's copy too would
		// report each mismatch twice.
		if !secondInstance && c.isWholeSignature(callee, fn) {
			callShapeParams = c.checkArgsAgainstParams(e.Args, callShapeParams, fn)
		}
	}

	// callShape is built EXACT with all N params required, on purpose. That gives
	// it accept-set [N, N] (N = arg count), so the callee <: callShape constraint
	// reads "the callee must accept exactly N args" — it holds iff
	// required(callee) <= N <= upper(callee). If callShape were INEXACT instead,
	// its accept-set would widen to [N, ∞), demanding upper(callee) = ∞ and thus
	// rejecting every call to a fixed-arity (exact) function.
	// `constrain`'s covariant throws rule records what the callee raises into the shape's
	// `Throws` slot, callThrows. A non-throwing `never` records nothing. callThrows is raised
	// into this body's sink below.
	callThrows := c.freshThrowsSink(lvl)
	// A call only runs the callee, so the shape carries a lifetime of its own. A callee that
	// may hold borrows then fits the shape, as a `fn` parameter accepts it.
	callShape := &soltype.FuncType{Params: callShapeParams, Ret: res, Throws: callThrows, Lt: c.ctx.freshLifetime(lvl)}
	// A resolved callee that declares nothing raises nothing, so it leaves the enclosing
	// clause unused. Any other callee counts as raising, since its throws may still be an
	// unsolved variable at this point. resolveOverload reaches the same rule through the same
	// helper, against the arm it picked.
	if resolved {
		c.markCallRaised(fn)
	} else {
		c.markCallRaised(nil)
	}
	// Record the synthesized call-shape against the CallExpr so a FuncArityMismatchError
	// — now only from a DEFERRED callee's too-few (or a callback-arity failure), since
	// concrete arity faults are owned by the lints above — resolves its blame to the call.
	c.recordProv(callShape, e, CallShape)
	c.constrain(e, callee, callShape)
	// What the callee raises reaches callThrows through the shape. Raising it from here
	// names the callee when the enclosing clause does not admit it.
	c.raiseInto(lvl, e, describeSite("calling", "this call", e.Callee), callThrows)
	if !resolved {
		return res, nil
	}
	if !secondInstance {
		c.constrain(e, fn.Ret, res)
	}
	// An instantiated generic return such as `T0[K0]` is residual over the call's fresh
	// variables, which the arguments have bound by now. `pick({name: "a"}, "name")` for
	// `fn pick<T, K: keyof T>(item: T, key: K) -> T[K]` returns `{name: "a"}["name"]`,
	// which reduces to `"a"`.
	// fn must be the callee's whole signature, since another signature's return also
	// reaches res.
	if !secondInstance && c.isWholeSignature(callee, fn) {
		if reduced, ok := c.reduceOverLowerBounds(fn.Ret); ok {
			return reduced, fn
		}
	}
	return res, fn
}

// calleeReceiver returns the receiver a method call is made through and the `self` parameter
// the method declares, or nil for a plain call. memberValue strips the receiver off the
// signature it hands the call site and records it against the member-access node, so the
// declared receiver is read back from there rather than from the callee's type.
//
// Both spellings of a member access reach a method: `h.put` and the bracket form `h["put"]`,
// which resolveIndexPath routes through the same member lookup for a constant string key.
func (c *checker) calleeReceiver(callee ast.Expr) (ast.Expr, *soltype.FuncParam) {
	var object ast.Expr
	switch callee := callee.(type) {
	case *ast.MemberExpr:
		object = callee.Object
	case *ast.IndexExpr:
		object = callee.Object
	default:
		return nil, nil
	}
	self, ok := c.methodSelfParams[callee]
	if !ok {
		return nil, nil
	}
	return object, self
}

// isWholeSignature reports whether fn is every signature callee carries. That holds when
// callee is fn itself, a type variable whose one lower bound is fn, or a class value with a
// constructor and no call signature, whose constructor fn was read from.
func (c *checker) isWholeSignature(callee soltype.Type, fn *soltype.FuncType) bool {
	if obj, isClassValue := c.classValueCarrier(callee); isClassValue {
		_, hasCtor := obj.Constructor()
		_, hasCall := obj.Callable()
		return hasCtor && !hasCall
	}
	v, isVar := callee.(*soltype.TypeVarType)
	if !isVar {
		return callee == soltype.Type(fn)
	}
	return len(v.LowerBounds) == 1 && v.LowerBounds[0] == soltype.Type(fn)
}

// checkArgsAgainstParams constrains each argument in argExprs against fn's parameter at the
// same position, blaming a failure on the argument. It returns params with each checked
// slot replaced by `never`, which every parameter accepts, so a call shape built from them
// asks nothing more of fn's parameters. The caller passes an fn that is the callee's whole
// signature.
//
// A rest parameter's slot is left alone, and so is one past the end of either list.
func (c *checker) checkArgsAgainstParams(
	argExprs []ast.Expr, params []*soltype.FuncParam, fn *soltype.FuncType,
) []*soltype.FuncParam {
	for i := 0; i < len(argExprs) && i < len(fn.Params) && i < len(params); i++ {
		if fn.Params[i].Rest {
			continue
		}
		c.constrain(argExprs[i], c.implicitMutBorrow(argExprs[i], params[i].Type, fn.Params[i].Type), fn.Params[i].Type)
		params[i] = &soltype.FuncParam{Type: &soltype.NeverType{}}
	}
	return params
}

// implicitMutBorrow returns the type a source expression src of type srcT presents to a
// destination of type dest. An owned layer of a `mut` binding presents a mutable borrow of
// itself to a `&mut` destination, at the destination's own lifetime, since the binding
// lends that access. Every other source presents srcT.
//
// A call argument still needs the borrow written as `&mut arg`, which
// ImplicitBorrowArgError reports. The mutable borrow keeps the parameter check from also
// reporting the argument as immutable.
func (c *checker) implicitMutBorrow(src ast.Expr, srcT, dest soltype.Type) soltype.Type {
	if !c.info.mutPlaces.Contains(src) || holdsBorrow(srcT) {
		return srcT
	}
	borrows := borrowMembers(dest)
	mut := slices.IndexFunc(borrows, func(ref *soltype.RefType) bool { return ref.Mut })
	if mut < 0 {
		return srcT
	}
	inner, ok := srcT.(soltype.RefInner)
	if !ok {
		return srcT
	}
	return soltype.NewRef(true, borrows[mut].Lt, inner)
}

// inferCallArgs types a call's arguments left to right, the ONE place either call path does so.
// The result is index-aligned with e.Args.
//
// The enclosing statement's CFG point must be read BEFORE this runs: inferring an argument that
// contains statements, such as an `if`, overwrites c.fn.currentStmt, so reading the point
// afterward would record an argument move against an inner branch.
//
// An argument preset holds takes that type, and its expression is not inferred.
func (c *checker) inferCallArgs(scope *Scope, lvl int, e *ast.CallExpr, preset map[ast.Expr]soltype.Type) []soltype.Type {
	args := make([]soltype.Type, len(e.Args))
	for i, a := range e.Args {
		c.noteKeeper(a, e)
		if t, ok := preset[a]; ok {
			args[i] = t
			continue
		}
		if fe, ok := a.(*ast.FuncExpr); ok {
			c.argFunc = fe
		}
		args[i] = c.inferExpr(scope, lvl, a)
	}
	return args
}

// recordCallArgEffects checks a call's arguments against the signature it resolved to.
// reportReadonlyArgs checks the readonly fields of every argument. checkExplicitBorrowArgs
// checks that each borrow argument is written, and runs only when hasRef is set. This is the
// ONE place both call paths run these checks, against whichever signature the call resolved
// to. That is the single signature inferCallTarget read off the callee, or the arm
// resolveOverload picked. Keeping them here is what stops one path from forgetting one,
// which is how #1508 came about. hasRef is false when the call's statement has no CFG point.
//
// fn is nil when no arm accepted the call or the callee's signature is still a variable.
// Nothing is checked then, since no signature names the parameters. args holds the argument
// types, index-aligned with e.Args.
func (c *checker) recordCallArgEffects(e *ast.CallExpr, fn *soltype.FuncType, args []soltype.Type, hasRef bool) {
	if fn == nil {
		return
	}
	c.reportReadonlyArgs(e, fn, args)
	if !hasRef {
		return
	}

	// A borrow parameter takes a borrow, so the call has to write one. The receiver of a
	// method call is not an argument and keeps auto-borrowing.
	c.checkExplicitBorrowArgs(e, fn)
}

// reportReadonlyArgs reports ReadonlyFieldSubtypeError for each readonly field of an argument
// in args that fills a writable field of fn's parameter at the same position. args is
// index-aligned with e.Args. A rest parameter's slot is left alone.
func (c *checker) reportReadonlyArgs(e *ast.CallExpr, fn *soltype.FuncType, args []soltype.Type) {
	for i := 0; i < len(e.Args) && i < len(args) && i < len(fn.Params); i++ {
		if fn.Params[i].Rest {
			continue
		}
		// T5 applies whatever the parameter's binding mutability. The signature does not
		// carry that mutability, and a callee that takes `o: {a: number}` can still move `o`
		// into a `val mut` binding and write `a`.
		c.reportReadonlyIntoWritable(e.Args[i], args[i], fn.Params[i].Type)
	}
}

// emitReceiverMove emits the move of the receiver of a member access that reaches a
// consuming `self` or `mut self` member. `c.finish()` on a local `c` leaves `c` unusable
// afterwards, and so does reading `val f = c.finish`, since the bound method holds the
// instance. A receiver that names no place, such as `make().finish()`, emits nothing, and so
// does an access inside a statement with no CFG point of its own.
func (c *checker) emitReceiverMove(access ast.Node) {
	var accessExpr, recv ast.Expr
	switch access := access.(type) {
	case *ast.MemberExpr:
		accessExpr, recv = access, access.Object
	case *ast.IndexExpr:
		accessExpr, recv = access, access.Object
	default:
		return
	}
	if _, ok := c.currentStmtRef(); !ok || c.fn.cfg == nil {
		return
	}
	if _, ok := c.exprPlace(recv); !ok {
		return
	}
	c.emitConsumedReceiver(accessExpr, recv)
}

// ctorOverloadArms returns the signatures of an overloaded constructor when t reads as a class
// value carrying one, and false otherwise. A class declaring a single constructor is not an
// overload set, so it stays on the ordinary callee <: callShape path where resolveFunc reads
// its one signature and the arity lints apply.
func (c *checker) ctorOverloadArms(t soltype.Type) ([]*soltype.FuncType, bool) {
	obj, ok := c.classValueCarrier(t)
	if !ok {
		return nil, false
	}
	sigs := decidingSignatures(obj)
	if len(sigs) < 2 {
		return nil, false
	}
	return sigs, true
}

// funcIntersectionArms reports whether t is an IntersectionType whose members are all
// FuncTypes, returning those arms. memberValue builds exactly this shape for an overloaded
// method, so it identifies a method-overload callee. A non-intersection, an empty
// intersection, or an intersection carrying a non-function member is not a method overload
// set, so it stays on the ordinary callee <: callShape path.
func funcIntersectionArms(t soltype.Type) ([]*soltype.FuncType, bool) {
	inter, ok := t.(*soltype.IntersectionType)
	if !ok || len(inter.Types) == 0 {
		return nil, false
	}
	arms := make([]*soltype.FuncType, len(inter.Types))
	for i, m := range inter.Types {
		// A direct assertion, not resolveFunc: memberValue builds each arm with
		// strippedMethodSig, so an arm is always a concrete FuncType with nothing to look
		// through. resolveFunc's var and constructor-object look-through would only broaden
		// this into a looser "is any intersection callable" test, pulling annotation- or
		// class-value-derived intersections off the ordinary callee <: callShape path.
		ft, ok := m.(*soltype.FuncType)
		if !ok {
			return nil, false
		}
		arms[i] = ft
	}
	return arms, true
}

// resolveFunc resolves a callee to its concrete FuncType, used to recover a
// call's return type. The callee is either a FuncType directly (an inline callee)
// or a var whose first FuncType lower bound is the function (a named/generalized
// callee, since inferIdent returns instantiate(scheme) — a fresh var). Looking
// through the var matters because otherwise an arity-mismatched call to a named
// function would lose return recovery and yield `never`.
//
// ok=false means no concrete func was found (e.g. a deferred callee with no lower
// bound yet) — the caller skips return recovery. PR1 bindings have at most one
// func lower bound; overload sets (PR6) resolve through resolveOverload, not here.
//
// A class value is an object carrying its constructor as a ConstructorElem rather than a
// bare FuncType, so a call `Point(1, 2)` recovers the constructor signature through that
// element. An inline object callee yields it directly.
// A binding var yields it through an object lower bound, the same look-through the
// FuncType arm runs for a named function.
//
// An OVERLOADED constructor yields nothing here, the same as an overloaded method, whose
// value reads as an intersection this never sees a single FuncType in. No one arm is the
// callee, so the arity lints and the argument upgrade have nothing to read. Such a call never
// reaches them anyway: inferCallTarget hands its arms to resolveOverload, which picks an arm
// and owns both checks itself.
func resolveFunc(t soltype.Type) (*soltype.FuncType, bool) {
	switch t := t.(type) {
	case *soltype.FuncType:
		return t, true
	case *soltype.ObjectType:
		return soleCallableSignature(t)
	case *soltype.TypeVarType:
		for _, lb := range t.LowerBounds {
			switch lb := lb.(type) {
			case *soltype.FuncType:
				return lb, true
			case *soltype.ObjectType:
				if sig, ok := soleCallableSignature(lb); ok {
					return sig, true
				}
			}
		}
	}
	return nil, false
}

// soleCallableSignature returns the one signature an object is called through, and false when
// it carries none or carries an overload set.
//
// A constructor decides the call when the object carries one. Escalier writes construction as
// `Point(1, 2)` and has no `new` expression, so a class value's constructor is what `C(…)`
// names and a call signature beside it cannot take that spelling over. `Date` declares both,
// and `Date(…)` constructs. A call signature is reached only when there is no constructor,
// which is the shape `Symbol` and `BigInt` have: the specification forbids constructing them,
// so the call signature is the only way to make one.
//
// Whichever member decides, it decides whether or not it is overloaded. An overloaded one
// yields nothing here, since no single arm is the callee and inferCallTarget hands such a
// call's arms to resolveOverload instead. Falling through to the other member would check
// the call against a signature the caller did not name.
func soleCallableSignature(t *soltype.ObjectType) (*soltype.FuncType, bool) {
	if ctor, ok := t.Constructor(); ok {
		if len(ctor.Signatures) == 1 {
			return ctor.Signatures[0], true
		}
		return nil, false
	}
	if call, ok := t.Callable(); ok && len(call.Signatures) == 1 {
		return call.Signatures[0], true
	}
	return nil, false
}

// inferAssign types a reassignment `target = source` — the only BinaryExpr form the
// M3 walk handles. The source value is typed first (so its own errors surface
// regardless of the target's validity), then the target is resolved and gated:
//
//   - The target must be a place: an IdentExpr resolving to a value binding, or a
//     member or index target, which inferMemberAssign and inferIndexAssign type. A
//     literal, call, or any other non-place target is an InvalidAssignmentTargetError.
//     An ident that resolves to no binding is an UnknownIdentifierError.
//   - The binding must be reassignable: only a `var` (Kind == VarKind) is. A `val`,
//     function, parameter, or prelude binding is a CannotAssignToImmutableError.
//
// On success the source is constrained `<: target` (the binding's coalesced type),
// the new-solver form of the old checker's `Unify(rightType, leftType)`: the value
// being stored must be a subtype of the binding's type. Reassigning an annotated `var a:
// number = 5` with `a = 6` checks; an un-annotated `var a = 5` now widens its
// binding to `number` (M4 B3), so `a = 6` checks there too.
//
// The assignment EXPRESSION evaluates to the value just stored, so its type is the
// target binding's type — `val b = (a = 6)` for `var a: number` yields
// `b: number`. On an error path (invalid / immutable / unknown target) no value is
// stored, so it recovers to `undefined`.
func (c *checker) inferAssign(scope *Scope, lvl int, e *ast.BinaryExpr) soltype.Type {
	c.noteKeeper(e.Right, e)
	undefinedT := soltype.Type(&soltype.UndefinedType{})
	// Guard a malformed assignment node (the real parser substitutes ast.NewError for
	// a missing operand, so this is unreachable from source — but a hand-built AST
	// could have a nil operand). Blame the whole expression rather than dereferencing
	// a nil operand in inferExpr / InvalidAssignmentTargetError later.
	if e.Left == nil || e.Right == nil {
		return c.reportUnsupported(e)
	}
	// Snapshot the enclosing statement BEFORE walking the RHS. The borrow and loan records
	// below need this assignment's statement to find its CFG StmtRef, but
	// walking an RHS that contains statements re-enters inferStmt and overwrites
	// c.fn.currentStmt. A `b = if c { … } else { … }`, a match, or a block expression
	// all do this. Capturing the statement here keeps the reassignment path on the
	// right program point, the way the var-decl path threads its statement explicitly.
	var assignStmt ast.Stmt
	if c.fn != nil {
		assignStmt = c.fn.currentStmt
	}
	// The assignment's ownership events attach to the CFG point it runs at, read before the
	// RHS for the same reason.
	eventRef, hasEventRef := c.eventStmtRef()
	if target, ok := e.Left.(*ast.IdentExpr); ok {
		if b, found := c.lookupValueBinding(scope, target.Name); found {
			if closure, ok := e.Right.(*ast.FuncExpr); ok && !b.ModuleLevel {
				c.noteBoundClosure(closure)
			}
			// A closure stored into a module-level binding runs only when something calls it,
			// so its captures are used at the calls after the store.
			if b.ModuleLevel {
				for _, closure := range closuresIn(e.Right) {
					c.noteBoundClosure(closure)
				}
			}
		}
	}
	// A closure stored into a field or element takes its parameters' types from the type the
	// field or element was declared with.
	if _, isFunc := e.Right.(*ast.FuncExpr); isFunc {
		switch e.Left.(type) {
		case *ast.MemberExpr, *ast.IndexExpr:
			if targetT, ok := c.declaredPlaceType(scope, e.Left); ok {
				c.setClosureContext(e.Right, targetT)
			}
		}
	}
	sourceT := c.inferExpr(scope, lvl, e.Right)
	// The assignment's events read the types its checks record, so they are emitted once
	// every path below has returned.
	if hasEventRef {
		defer c.emitAssignFlow(scope, e, eventRef)
	}
	// Record `undefined` on e up front as the recovery type. Every error path below
	// returns undefinedT without recording a type, so this guarantees the node is typed
	// on failure. The success path overwrites it with the stored value's type; see the
	// end of this function.
	c.recordType(e, undefinedT)

	target, ok := e.Left.(*ast.IdentExpr)
	if !ok {
		// A member target `obj.x = …` is a field write, so the receiver must accept a
		// write to that field. An index target `xs[i] = …` writes a field or an element.
		// Any other target, such as `5 = x` or `f() = x`, is an
		// InvalidAssignmentTargetError.
		switch left := e.Left.(type) {
		case *ast.MemberExpr:
			return c.inferMemberAssign(scope, lvl, e, left, sourceT)
		case *ast.IndexExpr:
			return c.inferIndexAssign(scope, lvl, e, left, sourceT)
		default:
			c.report(&InvalidAssignmentTargetError{Target: e.Left})
		}
		return undefinedT
	}
	b, found := c.lookupValueBinding(scope, target.Name)
	if !found || len(b.Schemes) == 0 {
		// Not a value binding. Mirror inferIdent's value-position behavior: a name that
		// resolves to a namespace reports NamespaceUsedAsValue; otherwise it is an
		// unknown identifier.
		if ns, isNS := scope.GetNamespace(target.Name); isNS {
			c.report(&NamespaceUsedAsValueError{Node: target, NS: ns})
		} else {
			c.report(&UnknownIdentifierError{Ident: target})
		}
		return undefinedT
	}
	// An editor jumps from an assignment's target to the binding it writes. The
	// record comes before the immutability check so a rejected write still links.
	c.recordDecl(target, b)
	if b.Kind != ast.VarKind {
		c.report(&CannotAssignToImmutableError{
			Assign: e,
			Name:   target.Name,
			Decl:   bindingDecl(b),
		})
		return undefinedT
	}
	// The source value must be a subtype of the target binding's type. Use the binding's
	// COALESCED type (schemeType — what Info records and the printer renders), not a
	// fresh instantiation: instantiating a generalized binding yields a var carrying
	// only its LOWER bounds (the read/covariant face), so `a = "x"` for `var a:
	// number` would merely add another lower bound and wrongly succeed. The coalesced
	// type is the concrete binding type — `number` for an annotated var, and (since M4
	// B3) the widened `number` for an un-annotated `var a = 5`, so `a = 6` ⇒
	// `6 <: number` checks.
	//
	// A weak binding is the exception, and its branch below says why.
	//
	// freshenAll copies the coalesced type so constraining the source cannot mutate
	// type-parameter vars the coalesced form still shares with the binding
	// (coalesceScheme retains them by pointer): without the copy, reassigning a
	// polymorphic var would poison it for every later use. A var-free coalesced type
	// (the common annotated/literal case) freshens to itself.
	//
	// A probe can't do this: Discard would also roll back the constraint's real errors
	// and the source's bound, while Commit would keep the binding poisoning — we need to
	// suppress one side effect, not the whole trial. freshenAll isolates just the var.
	//
	// b.Schemes[0]: a reassignable binding is always single-scheme — overload sets
	// come only from FuncDecls, whose Kind is never VarKind, so they are rejected by
	// the `b.Kind != ast.VarKind` gate above before reaching here.
	var targetT soltype.Type
	if b.Weak {
		// A weak binding's variables are shared by every use of it, so a reassignment
		// writes into them the way `seen.set` writes into a weak `Map`. The display type
		// is the wrong target. It was sealed before this write, and its copied variables
		// would take the write instead. It also inlines an unsettled variable to `unknown`
		// at a parameter and `never` at the return, so `var k = fn (x) { return x }`
		// would reject even `k = fn (x) { return x }`.
		targetT = c.weakAssignTarget(b)
	} else {
		targetT = c.freshenAll(schemeType(b.Schemes[0]), lvl)
	}
	c.recordType(target, targetT)
	// A source that fills a borrow binding without a written borrow is reported for that
	// alone. The reassignment records no alias, borrow edge, or move for it, as for one that
	// fails to type-check.
	missing := c.checkWrittenBorrow(e.Right, targetT)
	// The reassignment moves the source into the binding, which can move it on into a
	// `val mut` binding, so a readonly field cannot fill a writable field of the binding.
	c.reportReadonlyIntoWritable(e.Right, sourceT, targetT)
	// M4 G1: track the alias this reassignment creates and check its mutability
	// transition, but only when the constraint below succeeds — an ill-typed
	// reassignment must not seed a false-positive transition error off types that
	// never matched. assignErrsBefore captures the pre-constraint error count.
	assignErrsBefore := len(c.errs)
	if b.ModuleLevel {
		// This is a global write, a store into module-level storage that lives for the
		// program's whole run. Any borrow the value carries must outlive every borrow
		// region, so it escapes to 'static (M4 D3).
		//
		// A binding that holds a borrow checks the whole source, as a local one does. A `&mut`
		// binding then takes a `&mut` source and rejects a `&` one.
		//
		// An owned binding checks the source's CARRIER, not the borrow itself. CarrierOf is
		// the identity on a non-borrow source, so an ordinary global write such as `n = 5`
		// is unaffected. A union source such as `&p | null` is not peeled, so the constraint
		// itself rejects a borrow member that fills an owned binding.
		//
		// Escape runs only when the compatibility check passes, so a rejected store does
		// not leave the source's lifetime forced to 'static.
		errsBefore := len(c.errs)
		_, borrowSlot := c.borrowOfType(targetT)
		storedT := soltype.CarrierOf(sourceT)
		if borrowSlot {
			storedT = c.implicitMutBorrow(e.Right, sourceT, targetT)
		}
		c.constrain(e, storedT, checkTarget(targetT, missing))
		// The peel above lets a top-level borrow pass the constraint against an owned binding,
		// so T6 rejects it here. Reporting it here blames the source. The constraint would
		// blame the source type's provenance, such as a parameter's annotation.
		if !borrowSlot && len(c.errs) == errsBefore && !missing {
			c.reportBorrowIntoOwned(e.Right, sourceT, targetT)
		}
		if len(c.errs) == errsBefore && !missing {
			c.constrainEscape(sourceT)
			// Anything can call a closure in a module-level binding from here on, so each
			// later call may run it.
			if c.fn != nil && hasEventRef {
				// A value whose closures' borrows the slot keeps got its store when the
				// assignment was checked.
				if _, ok := c.fn.stmtToRef[assignStmt]; ok && !c.keepsCaptures(e.Right) {
					c.noteRetainedClosureStore(retainedStore{via: closureVia(target.Name), expr: e.Right, at: eventRef, static: true})
				}
			}
			// KNOWN GAP (#762): this store is accepted even though it is not sound in
			// general. The store escapes the source to 'static, but nothing forces the CALLER to pass a
			// unique 'static borrow, so the caller may retain a live mutable alias to the
			// same value and mutate it after the call, which the immutable global then
			// observes. Closing this needs the call site to enforce the 'static borrow as
			// unique, which is the borrow checker's job. Move/affine semantics (#762),
			// under the sound borrow checker (#618), will eventually reject it.
		}
	} else {
		c.constrain(e, c.implicitMutBorrow(e.Right, sourceT, targetT), checkTarget(targetT, missing))
		// A captured binding belongs to an enclosing body, so what it holds outlives this
		// body's frame. The target's own lifetimes are the anonymous ones of its rendered
		// type, which say nothing about which frame they end with.
		if c.fn != nil && len(c.errs) == assignErrsBefore && !missing && c.fn.captureVarIDs.Contains(c.varIDs.Of(target)) {
			c.markOutlivesFrame(sourceT)
		}
	}
	if c.fn != nil && len(c.errs) == assignErrsBefore && !missing && c.varIDs.Of(target) > 0 {
		// A value that keeps a closure keeps it reachable while the target is live.
		if !b.ModuleLevel {
			c.noteRetainedHolder(c.varIDs.Of(target), e.Right)
		}
	}
	// The assignment evaluates to the value just stored — the SAME read face as
	// reading the target (inferIdent), so `val b = (a = 6)` ⇒ `b: number`. Use
	// instantiate (the read face), NOT the coalesced write-face targetT: targetT is a
	// display type that may be a Union/Intersection node, and re-injecting it into the
	// constraint graph here would later crash the coalescer when this value flows on
	// (e.g. through a `return`). This overwrites the `undefined` recorded for e above,
	// which now serves only as the error-path recovery value.
	valueT := c.instantiate(b.Schemes[0], lvl)
	c.recordType(e, valueT)
	return valueT
}

// inferMemberAssign types a field write `recv.prop = source` (M4 C3). It extends
// inferAssign's member-target branch: the receiver must ACCEPT a write to prop, so
// it is constrained against an inexact one-property requirement. Where the write lands
// decides the requirement's form:
//
//	recv <: {prop: widen(source), ...}           recv is an owned layer of a binding
//	recv <: &'fresh mut {prop: widen(source), ...}   recv is reached through a borrow
//
// The inexact requirement says "must accept a write to this field," not "is exactly
// this shape." Through a borrow, the C3 coalesce fold collapses the `&mut` requirement
// with the receiver's other selections into one `&mut` object. On an owned layer, the
// binding's `mut` decides whether the write is allowed, and ownedMutation reports an
// immutable one. The stored value is WIDENED (5 ⇒ number) because the field is
// writable, so a later write may store any number, mirroring the `var`-binding
// widening (B3).
//
// A receiver that declares prop, as an annotated object or a class instance does, takes
// the requirement at the field's declared type instead. The source is then constrained
// against that type on its own, and an optional field also accepts `undefined`.
//
// The borrow requirement carries a fresh lifetime (D2), so a `&mut` receiver of any
// lifetime is accepted. The fresh variable imposes no obligation.
//
// A write has no result borrow to construct, so it needs no counterpart to the
// read path's fieldReadBorrow. That helper builds the value a read yields: a
// reference-shaped field comes back as a fresh borrow bounded by the receiver.
// Here the requirement constrains the receiver and is then discarded. The
// assignment's own value is the plain stored `w` recorded below.
//
// When the receiver is a variable, the widened type is recorded in `written` so a
// later read of the same field returns it (read-after-write; see valueProp). The
// assignment evaluates to the value just stored, so its type is the widened source.
func (c *checker) inferMemberAssign(scope *Scope, lvl int, e *ast.BinaryExpr, m *ast.MemberExpr, source soltype.Type) soltype.Type {
	undefinedT := soltype.Type(&soltype.UndefinedType{})
	if hasOptionalLink(m) {
		// A target holding an optional link, such as `recv?.prop = …` or `a?.b.c = …`, is not a
		// valid JavaScript assignment target, so the whole target is reported rather than
		// typed.
		c.report(&OptionalChainAssignmentError{Target: e.Left})
		return undefinedT
	}
	if m.Prop == nil || m.Prop.Name == "" {
		// A malformed `recv. = …`: the parser already reported the missing property
		// name, so emit nothing further and recover to `undefined`.
		return undefinedT
	}
	recv, place := c.inferWriteReceiver(scope, lvl, m.Object)
	return c.inferFieldAssign(lvl, e, m.Object, m.Prop.Name, recv, place, source)
}

// fieldWriteMember returns the member a write of the field name through a receiver of type
// recv stores into, preferring the setter half of a getter/setter pair. The member is looked
// up on the receiver's class instance, class body, or class value, or on its known object
// shape. A binding's read is a variable bounded below by the value it holds, so an owned
// value is looked up through that bound. It returns false when the receiver declares no such
// member, as a receiver whose shape is still being inferred does.
func (c *checker) fieldWriteMember(name string, recv soltype.Type) (soltype.ObjTypeElem, bool) {
	carrier := readCarrier(recv)
	if _, isVar := carrier.(*soltype.TypeVarType); isVar {
		if owned := c.ownedCarrier(recv); owned != nil {
			carrier = owned
		}
	}
	return c.writeMember(name, carrier)
}

// inferFieldAssign types a write of field `name` on the receiver object, whose type
// recv the caller has inferred. place is the place recv is an owned layer of, or nil. e is
// the assignment and e.Left is `object.name` or a bracket form naming the same field, such
// as `object["name"]`. The rules are the ones inferMemberAssign documents.
func (c *checker) inferFieldAssign(lvl int, e *ast.BinaryExpr, object ast.Expr, name string, recv soltype.Type, place *ownedPlace, source soltype.Type) soltype.Type {
	// A union receiver has no single member to check the source against. For an owned
	// receiver, the structural requirement below checks only that each member's field type
	// fits the written type. That is the check a read makes. It never checks that the written
	// value fits the field. So `u.kind = "b"` on `val mut u: {kind: "a"} | {kind: "b"}` would
	// pass, since `"a"` fits `string`, and leave a value that matches neither member. Such a
	// write is checked against each member's field here instead.
	//
	// A write through an immutable borrow skips this check, so the requirement reports the
	// immutability. A variable that joins values of different members, as
	// `val mut x = if c { a } else { b }` does, is checked as the union of what it joins.
	if ref, isRef := recv.(*soltype.RefType); !isRef || ref.Mut {
		if uw, ok := c.unionWriteReceiver(name, recv); ok {
			return c.inferUnionFieldWrite(e, object, name, recv, place, uw, source)
		}
	}
	member, _ := c.fieldWriteMember(name, recv)
	// An accessor named prop resolves here rather than through the structural requirement
	// below, whose element is a PropertyElem. constrain's object arm matches the sub side
	// with ObjectType.Prop, so an accessor would read there as a missing property. A getter
	// with no setter is routed here too, since only inferAccessorAssign reports that it has
	// no setter to call.
	switch member.(type) {
	case *soltype.SetterElem, *soltype.GetterElem:
		return c.inferAccessorAssign(lvl, e, name, recv, place, source, member)
	}
	w := widen(source)
	// A write to a declared readonly field is reported here, blamed on the target, so every
	// receiver form gives the same diagnostic. The structural requirement below would
	// otherwise reject it as a subtyping failure. A receiver whose shape is still being
	// inferred, such as an unannotated parameter, declares no field. A caller that passes
	// an object with a readonly field into that shape gets ReadonlyFieldSubtypeError.
	declared, hasDeclared := member.(*soltype.PropertyElem)
	// A constructor may write its class's own readonly field once, to initialize it.
	// checkConstructorInit rejects the write later if it is not the field's first.
	readonlyField := hasDeclared && declared.Readonly
	initWrite := readonlyField && c.ctorInit.deferReadonlyWrite(e, object, name)
	if readonlyField && !initWrite {
		c.report(&ReadonlyFieldError{Field: name, site: e.Left})
		c.recordWritten(recv, name, w)
		c.recordType(e, w)
		return w
	}
	// A source that fills a borrow field without a written borrow is reported for that alone,
	// and the store records no alias or move for it.
	missing := hasDeclared && c.checkWrittenBorrow(e.Right, declared.Type)
	// An owned layer of a binding is writable when the binding is `mut`. An immutable binding
	// is reported here, and the checks below that a known shape would fail are skipped, since
	// each would report the same write again.
	owned, unsettled := c.ownedOrUnsettledMutation(e, recv, place)
	rejected := owned && !unsettled && !place.b.Mut
	reqField := &soltype.PropertyElem{Name: name, Type: w}
	if unsettled {
		// The receiver may turn out to be a borrow, and the requirement reads through one
		// when its field is a variable, so the written type reaches the field through one.
		fieldVar := c.freshAt(lvl)
		c.constrain(e.Right, w, fieldVar)
		reqField = &soltype.PropertyElem{Name: name, Type: fieldVar}
	}
	// A receiver that declares the field takes the write against the declared type. The
	// requirement below pins its field invariant, which suits a receiver whose field type
	// the write is inferring, but against a declared field it would also demand that the
	// field type fit inside the written value. A union field never does, so
	// `d.x = "s"` into `x: number | string` would fail. The source is checked against
	// the declared type instead, and the requirement carries that type, so it asks only
	// that the receiver be mutable and hold the field.
	if hasDeclared {
		if !rejected {
			c.constrain(e.Right, source, checkTarget(writableFieldType(declared), missing))
		}
		// An initializing write keeps the field readonly in the requirement, which asks only
		// that the receiver hold the field. A writable field there would reject `self`.
		reqField = &soltype.PropertyElem{Name: name, Type: declared.Type, Optional: declared.Optional, Readonly: initWrite}
	}
	reqObj := &soltype.ObjectType{
		Elems:   []soltype.ObjTypeElem{reqField},
		Inexact: true, // "must accept a write to this field," not a full shape
	}
	if owned {
		// The receiver need only hold the field. A shape still being inferred learns the
		// field from the write even when the binding was rejected.
		if !rejected || carrierIsVar(recv) {
			c.constrain(e, recv, reqObj)
		}
	} else {
		c.constrain(e, recv, &soltype.RefType{
			Mut: true,
			// A fresh lifetime imposes no obligation on the receiver (D2): constrainLt
			// gives the new variable an upper bound and constrains nothing back, so a
			// mut-borrow receiver of ANY lifetime satisfies the write requirement. A
			// nil lifetime would instead reject a borrow receiver as an escape.
			Lt:    c.ctx.freshLifetime(lvl),
			Inner: reqObj,
		})
	}
	c.recordWritten(recv, name, w)
	// The assignment evaluates to the value just stored. recordType overwrites the
	// `undefined` recovery type inferAssign recorded on e before dispatching here.
	c.recordType(e, w)
	return w
}

// unionFieldWrite is the union a field write lands on. Its fields are:
//
//   - members, the union's members other than `undefined` and `null`;
//   - fields, the type a write to the field may store in each member, in the order of members;
//   - readonly, whether some member declares the field readonly.
type unionFieldWrite struct {
	members  []soltype.Type
	fields   []soltype.Type
	readonly bool
}

// unionWriteReceiver returns the union a write of field name through recv lands on. It reports
// true when recv is a union with at least two members other than `undefined` and `null`, and
// each of those members declares name as a property. It reports false for any other receiver,
// including a union with a member that lacks the field or that is an immutable borrow. A
// mutable borrow is looked through, and an inference variable reads as the type
// writeReceiverCarrier returns.
func (c *checker) unionWriteReceiver(name string, recv soltype.Type) (unionFieldWrite, bool) {
	carrier, found := c.writeReceiverCarrier(recv)
	if !found {
		return unionFieldWrite{}, false
	}
	u, isUnion := c.memberCarrier(carrier).(*soltype.UnionType)
	if !isUnion {
		return unionFieldWrite{}, false
	}
	uw := unionFieldWrite{}
	for _, m := range u.Types {
		switch m.(type) {
		case *soltype.UndefinedType, *soltype.NullType:
			continue
		}
		if ref, isRef := m.(*soltype.RefType); isRef {
			if !ref.Mut {
				return unionFieldWrite{}, false
			}
			m = ref.Inner
		}
		elem, found := c.writeMember(name, m)
		prop, isProp := elem.(*soltype.PropertyElem)
		if !found || !isProp {
			return unionFieldWrite{}, false
		}
		uw.members = append(uw.members, m)
		uw.fields = append(uw.fields, writableFieldType(prop))
		uw.readonly = uw.readonly || prop.Readonly
	}
	if len(uw.members) < 2 {
		return unionFieldWrite{}, false
	}
	return uw, true
}

// writeReceiverCarrier returns the type of the value a field write through recv lands on,
// with any borrow looked through. A type that is not an inference variable is returned as is.
// A variable reads as the union of its lower bounds, each coalesced to a type. A variable
// joining an `A` and a `B` reads as `A | B`. One whose bounds are all `{a: number}` reads as
// `{a: number}`. It returns false for a variable with no lower bound, and for one with an
// immutable borrow among its lower bounds.
func (c *checker) writeReceiverCarrier(recv soltype.Type) (soltype.Type, bool) {
	carrier := soltype.CarrierOf(recv)
	v, isVar := carrier.(*soltype.TypeVarType)
	if !isVar {
		return carrier, true
	}
	var bounds []soltype.Type
	agree := true
	for _, lb := range v.LowerBounds {
		if lb == soltype.Type(v) {
			continue
		}
		if ref, isRef := lb.(*soltype.RefType); isRef && !ref.Mut {
			return nil, false
		}
		agree = agree && (len(bounds) == 0 || equalType(bounds[0], lb))
		bounds = append(bounds, lb)
	}
	if len(bounds) == 0 {
		return nil, false
	}
	// Bounds that are all one type skip coalescing. A write through an ordinary `val mut`
	// binding would otherwise coalesce its receiver on every write.
	if agree {
		return groundedCarrier(bounds[0]), true
	}
	for i, lb := range bounds {
		bounds[i] = groundedCarrier(lb)
	}
	return newUnion(c.ctx, bounds), true
}

// inferUnionFieldWrite types a write of field name through a union receiver and returns the
// written type. The write is accepted when the written value fits the field in every member,
// and the value is then constrained against each member's field. Otherwise it reports
// UnionFieldWriteError, naming the first member whose field rejects the value. Its parameters
// are:
//
//   - e, the assignment;
//   - object, the receiver as written;
//   - name, the written field;
//   - recv, the receiver's type;
//   - place, the place recv is an owned layer of, or nil;
//   - uw, the union recv denotes, from unionWriteReceiver;
//   - source, the written value's type.
//
// A write through an immutable binding reports that binding and nothing else. A field some
// member declares readonly reports ReadonlyFieldError and nothing else.
func (c *checker) inferUnionFieldWrite(e *ast.BinaryExpr, object ast.Expr, name string, recv soltype.Type, place *ownedPlace, uw unionFieldWrite, source soltype.Type) soltype.Type {
	w := widen(source)
	owned, unsettled := c.ownedOrUnsettledMutation(e, recv, place)
	switch {
	case owned && !unsettled && !place.b.Mut:
		// ownedOrUnsettledMutation reported the immutable binding.
	case uw.readonly:
		// Narrowing to the member that declares the field readonly would not make the write
		// legal. So the message names the readonly field rather than suggesting a narrowing.
		c.report(&ReadonlyFieldError{Field: name, site: e.Left})
	default:
		rejected := -1
		for i, field := range uw.fields {
			if hasHardError(c.ctx.trialUnderProbe(source, field)) {
				rejected = i
				break
			}
		}
		if rejected >= 0 {
			c.report(&UnionFieldWriteError{
				Receiver:  object,
				Target:    e.Left,
				Field:     name,
				Source:    coalesce(source, soltype.Positive),
				Member:    uw.members[rejected],
				FieldType: uw.fields[rejected],
			})
			break
		}
		// The trials ran under a probe and left no bounds behind. Constraining for real records
		// what the write tells inference, so `fn f(q: &mut (A | C), v) { q.a = v }` bounds v
		// by each member's field type.
		for _, field := range uw.fields {
			c.constrain(e.Right, source, field)
		}
	}
	c.recordWritten(recv, name, w)
	c.recordType(e, w)
	return w
}

// writableFieldType returns the type a write to prop may store. An optional field may also
// be set to `undefined`, matching the `T | undefined` a read of it yields.
func writableFieldType(prop *soltype.PropertyElem) soltype.Type {
	if !prop.Optional {
		return prop.Type
	}
	return newUnion(nil, []soltype.Type{prop.Type, &soltype.UndefinedType{}})
}

// inferIndexAssign types a write `recv[k] = source`. A key naming one property, which
// indexKeyName decides the same way for a read, writes that field through
// inferFieldAssign, so `self[k] = v` with `val k = "x"` checks as `self.x = v`. Any other
// key writes an element, which inferElementAssign checks.
func (c *checker) inferIndexAssign(scope *Scope, lvl int, e *ast.BinaryExpr, ix *ast.IndexExpr, source soltype.Type) soltype.Type {
	if hasOptionalLink(ix) {
		// A target holding an optional link, such as `recv?[k] = …`, is not a valid JavaScript
		// assignment target, the same as the member form.
		c.report(&OptionalChainAssignmentError{Target: e.Left})
		return &soltype.UndefinedType{}
	}
	// JavaScript evaluates the receiver before the key.
	recv, place := c.inferWriteReceiver(scope, lvl, ix.Object)
	if name, ok := c.indexKeyName(scope, lvl, ix, recv); ok {
		return c.inferFieldAssign(lvl, e, ix.Object, name, recv, place, source)
	}
	return c.inferElementAssign(lvl, e, ix, recv, place, source)
}

// inferElementAssign types a write `recv[k] = source` whose key names no single property,
// once inferIndexAssign has inferred the receiver and the key. The write applies the
// gates a field write does:
//
//   - The receiver must be mutable. An owned layer of a binding needs a `mut` binding, which
//     ownedMutation checks. Any other receiver is constrained against a `mut` borrow of
//     its own type, so a write through an `&Array<number>` is rejected.
//   - The slot must not be `readonly`. A `readonly` index signature, or a `readonly`
//     property the key may name, is reported as a ReadonlyFieldError naming the key's
//     type.
//   - The source must fit each slot elementSlots returns. An array's slot is its
//     element type, and a tuple's slot at a literal position is that element. A
//     `number` key on a tuple may land on any position, so the source must fit every
//     element. An index signature's slot is its value type, without the `undefined` a
//     read of it adds, and each property the key may name is a slot too.
//
// A key the receiver cannot be indexed by reports the error a read at that key reports.
// A receiver or key whose type is not yet known, such as a parameter inferred from its
// uses, reports the write as unsupported.
//
// The assignment evaluates to the value just stored, widened the way a field write
// widens it.
func (c *checker) inferElementAssign(lvl int, e *ast.BinaryExpr, ix *ast.IndexExpr, recv soltype.Type, place *ownedPlace, source soltype.Type) soltype.Type {
	undefinedT := soltype.Type(&soltype.UndefinedType{})
	if _, failed := c.info.TypeOf(ix.Index).(*soltype.ErrorType); failed {
		return undefinedT
	}
	if c.reportNullishReceiver(ix, recv) {
		return undefinedT
	}
	access, ok := c.indexAccess(ix, recv)
	if !ok {
		c.reportUnsupportedFeature(e.Left, "assignment to a member or index")
		return undefinedT
	}
	// The read at the same key reports a key the receiver has no slot for: an index past a
	// tuple's end, or a key no index signature covers.
	if _, reduceErrs, _ := c.ctx.reduceResidual(access, newSeenPairs()); len(reduceErrs) > 0 {
		c.blameConstraintErrors(ix, reduceErrs)
		return undefinedT
	}
	slots, readonly, ok := c.elementSlots(access)
	if !ok {
		c.reportUnsupportedFeature(e.Left, "assignment to a member or index")
		return undefinedT
	}
	w := widen(source)
	if readonly {
		c.report(&ReadonlyFieldError{Field: "[" + soltype.Print(access.Index) + "]", site: e.Left})
		c.recordType(e, w)
		return w
	}
	errsBefore := len(c.errs)
	// An owned layer of a binding is writable when the binding is `mut`, which
	// ownedMutation checks. Any other receiver must lend mutable access.
	if !c.ownedMutation(e, recv, place) {
		c.constrain(e, recv, &soltype.RefType{
			Mut: true,
			// A fresh lifetime imposes no obligation on the receiver, matching the field write.
			Lt:    c.ctx.freshLifetime(lvl),
			Inner: access.Target.(soltype.RefInner),
		})
	}
	if len(c.errs) > errsBefore {
		// A receiver that cannot be written is the one fault, so the source is not checked
		// against a slot the write never reaches.
		c.recordType(e, w)
		return w
	}
	// A source that fills a borrow slot without a written borrow is reported once, however
	// many slots the write may reach, and the store records no alias or move for it.
	missing := slices.ContainsFunc(slots, func(slot soltype.Type) bool {
		return c.checkWrittenBorrow(e.Right, slot)
	})
	for _, slot := range slots {
		c.constrain(e.Right, source, checkTarget(slot, missing))
	}
	c.recordType(e, w)
	return w
}

// elementSlots returns the types a write through `access` must fit, and whether the slot
// is `readonly`. An array instance read at a numeric key has one slot, its element type.
// A tuple read at a literal position has that element, and at `number` every element. An
// object whose index signature covers the key has the signature's value, plus each
// property the key may name. `ok` is false for any other receiver, which has no element
// to write, and for a receiver a borrow cannot wrap.
func (c *checker) elementSlots(access *soltype.IndexType) (slots []soltype.Type, readonly bool, ok bool) {
	if _, isInner := access.Target.(soltype.RefInner); !isInner {
		// The mutability gate wraps the receiver in a `mut` borrow, which only a RefInner fits.
		return nil, false, false
	}
	target := c.memberCarrier(access.Target)
	if elem, isArray := c.ctx.arrayElem(target); isArray && isNumericKey(access.Index) {
		return []soltype.Type{elem}, false, true
	}
	switch t := target.(type) {
	case *soltype.TupleType:
		if lit, isLit := access.Index.(*soltype.LitType); isLit {
			if num, isNum := lit.Lit.(*soltype.NumLit); isNum {
				i := int(num.Value)
				if float64(i) == num.Value && i >= 0 && i < len(t.Elems) {
					return []soltype.Type{t.Elems[i]}, false, true
				}
			}
			return nil, false, false
		}
		if isNumericKey(access.Index) && !t.Inexact {
			return t.Elems, false, true
		}
	case *soltype.ObjectType:
		sig, found := c.ctx.indexSignatureFor(t, access.Index, newSeenPairs())
		if !found {
			return nil, false, false
		}
		slots, readonly = []soltype.Type{sig.Value}, sig.Readonly == soltype.ModAdd
		// The key may also land on a property the object names, so the value has to fit
		// that property too. `o[k] = 1` with `k: string` may write `o.a`.
		for _, elem := range t.Elems {
			prop, isProp := elem.(*soltype.PropertyElem)
			if !isProp || !c.ctx.keyReaches(access.Index, prop.Name) {
				continue
			}
			slots = append(slots, prop.Type)
			readonly = readonly || prop.Readonly
		}
		return slots, readonly, true
	}
	return nil, false, false
}

// keyReaches reports whether a key of type `key` may name the member called `name`. A
// string literal reaches the member it spells, a number literal the member its digits
// spell, and a unique symbol the member keyed off it. A primitive reaches the members
// keySetCovers says it covers, and a union reaches whatever one of its members reaches.
func (c *Context) keyReaches(key soltype.Type, name string) bool {
	switch key := key.(type) {
	case *soltype.UnionType:
		for _, member := range key.Types {
			if c.keyReaches(member, name) {
				return true
			}
		}
		return false
	case *soltype.PrimType:
		return keySetCovers(key, name)
	}
	keyName, ok := c.mappedKeyName(key)
	return ok && keyName == name
}

// inferAccessorAssign types a write `recv.prop = source` that resolved to an accessor. A
// getter-only member is reported, having no setter to call. A setter write is a call, not
// a store: it checks the source against the setter's parameter and the receiver against
// its `self`, and it raises whatever the setter declares. It records nothing in `written`,
// since a setter has no cell a later read could shortcut to.
func (c *checker) inferAccessorAssign(
	lvl int,
	e *ast.BinaryExpr,
	name string,
	recv soltype.Type,
	place *ownedPlace,
	source soltype.Type,
	accessor soltype.ObjTypeElem,
) soltype.Type {
	setter, ok := accessor.(*soltype.SetterElem)
	if !ok {
		out := c.report(&ReadOnlyPropertyError{Name: name, Site: e})
		c.recordType(e, out)
		return out
	}
	// Writing through a setter runs its body, so the write is an exceptional exit of the
	// enclosing body exactly as a getter read is.
	c.raiseAccessorThrows(lvl, e, describeSite("assigning", "this assignment", e.Left), setter.ThrowsOrNever())
	c.checkReceiverMut(e.Left, name, recv, place, setter.SelfParam)
	// A setter an object type declares names no receiver, and running it still writes the
	// object, so an owned receiver needs a `mut` binding.
	if setter.SelfParam == nil {
		c.ownedMutation(e, recv, place)
	}
	missing := c.checkWrittenBorrow(e.Right, setter.Param.Type)
	c.constrain(e.Right, source, checkTarget(setter.Param.Type, missing))
	// The assignment evaluates to the value just written, widened the way a field write
	// widens it, so `val b = (c.x = 5)` reads `number` whether `x` is a field or a setter.
	// recordType overwrites the `undefined` recovery type inferAssign recorded on e before
	// dispatching here.
	w := widen(source)
	c.recordType(e, w)
	return w
}

// inferWriteReceiver infers the receiver of a field write `recv.prop = …`, where site is
// the write, and returns the place the receiver is an owned layer of, or nil when it is not
// one. The write itself checks the place through ownedMutation.
//
// Each member or index step in the chain reads its field for writing. Through an owned layer
// of a binding the field is an owned layer too, and the binding decides whether it may be
// written. Through a borrow, each step imposes a MUTABLE requirement on its own receiver
// rather than the immutable read a plain access would, so a write to a nested field asks the
// whole chain to be writable. A field read through a mutable borrow is itself a mutable
// borrow, so each step's receiver lends the next one mutable access.
//
// Only the direct receiver of an assignment takes this path; a plain read elsewhere in the
// body stays immutable.
func (c *checker) inferWriteReceiver(scope *Scope, lvl int, e ast.Expr) (soltype.Type, *ownedPlace) {
	switch e := e.(type) {
	case *ast.MemberExpr:
		if e.OptChain || e.Prop == nil || e.Prop.Name == "" {
			return c.inferExpr(scope, lvl, e), nil
		}
		recv, place := c.inferWriteReceiver(scope, lvl, e.Object)
		return c.mutFieldRead(lvl, e, e.Prop, e.Prop.Name, recv, place)
	case *ast.IndexExpr:
		// A constant-string index `obj["p"].x = …` reads the same field `obj.p` would,
		// so it propagates mutability the same way. A dynamic key reads an element, which
		// is an owned layer of the receiver like a field is.
		if name, ok := constStringKey(e.Index); ok && !e.OptChain {
			recv, place := c.inferWriteReceiver(scope, lvl, e.Object)
			return c.mutFieldRead(lvl, e, e.Index, name, recv, place)
		}
		return c.inferPlace(scope, lvl, e)
	case *ast.IdentExpr:
		// Every call reaches here through a member or index object, so the identifier is the
		// root of the chain being written. `self.x = v` writes through the structural view.
		r := c.resolveIdentPath(scope, lvl, e, false, true)
		return c.demandValue(r, e), r.place
	default:
		return c.inferExpr(scope, lvl, e), nil
	}
}

// mutFieldRead reads property `name` off `recv` as the receiver of a write chain, and returns
// the field with the place it is an owned layer of. place is the place recv is an owned layer
// of, or nil. blame is the access node a constraint failure points at; provNode is the node
// the fresh field var's provenance records.
//
// Through an owned layer, the read is the ordinary one, since the binding decides whether
// the field may be written. Through a borrow whose shape is still an inference variable, it
// imposes a MUTABLE requirement `&mut {name: fieldVar, ...}` and hands back a mutable borrow
// of the field, the deep-mut read view, so a deeper write relates the field under the
// mut-context invariance. Through a concrete borrow it defers to valueProp's ordinary read:
// the deep-mut machinery already yields a mutable borrow off a `&mut` receiver, and imposing
// a fresh inexact requirement would clash with the annotation's exact shape under the
// write-back.
func (c *checker) mutFieldRead(lvl int, blame ast.Node, provNode ast.Node, name string, recv soltype.Type, place *ownedPlace) (soltype.Type, *ownedPlace) {
	// Read-after-write (M4 C3): a field already written to the same receiver var
	// returns the recorded concrete type, the same shortcut valueProp takes.
	if c.fn != nil {
		if v, ok := soltype.CarrierOf(recv).(*soltype.TypeVarType); ok {
			if t, found := c.fn.written[fieldKey{recvID: v.ID, field: name}]; found {
				c.recordType(blame, t)
				return t, fieldPlace(place, t)
			}
		}
	}
	if place != nil || !carrierIsVar(recv) {
		// An owned layer or a concrete receiver: a plain read composes the chain correctly.
		r := c.valueProp(lvl, blame, provNode, name, recv, place)
		return r.value, fieldPlace(place, r.value)
	}
	fieldVar := c.freshAt(lvl)
	c.recordProv(fieldVar, provNode, MemberAccess)
	c.constrain(blame, recv, &soltype.RefType{
		Mut: true,
		// A fresh lifetime imposes no obligation on the receiver (D2), matching the
		// leaf write requirement in inferMemberAssign.
		Lt: c.ctx.freshLifetime(lvl),
		Inner: &soltype.ObjectType{
			Elems:   []soltype.ObjTypeElem{&soltype.PropertyElem{Name: name, Type: fieldVar}},
			Inexact: true,
		},
	})
	out := soltype.NewRef(true, c.ctx.freshLifetime(lvl), fieldVar)
	c.recordType(blame, out)
	return out, nil
}

// recordWritten remembers that field `name` of receiver `recv` was written with
// type `t`, so a later read in the same function body returns it (read-after-write;
// see valueProp). Only a VARIABLE receiver has a stable ID to key on; a non-variable
// receiver — a literal or another expression — cannot be read back through the same
// binding, so there is nothing to record. The cache is per function body (c.fn): a
// write at module top-level (c.fn == nil) records nothing, which is sound.
func (c *checker) recordWritten(recv soltype.Type, name string, t soltype.Type) {
	if c.fn == nil {
		return
	}
	if v, ok := soltype.CarrierOf(recv).(*soltype.TypeVarType); ok {
		c.fn.written[fieldKey{recvID: v.ID, field: name}] = t
	}
}

// bindingDecl returns the AST node of the binding's introducing declaration — the
// "declared immutable here" related span for CannotAssignToImmutableError — or nil
// when the binding has no source node (a prelude binding, or the synthetic
// placeholder for an unsupported param). It reads the first Source: a plain
// `val`/`var`/`fn` — and now a parameter — has exactly one.
func bindingDecl(b ValueBinding) ast.Node {
	if len(b.Sources) == 0 {
		return nil
	}
	if np, ok := b.Sources[0].(*ast.NodeProvenance); ok {
		return np.Node
	}
	return nil
}

// recordDecl records that the identifier read e resolved to b, keyed to b's first
// source node. A binding with no source node records nothing.
func (c *checker) recordDecl(e *ast.IdentExpr, b ValueBinding) {
	decl := bindingDecl(b)
	if decl == nil {
		return
	}
	snapshotMapEntry(c, c.info.decls, e)
	c.info.setDecl(e, decl)
}

// recordArmDecl records that the identifier read e resolved to the overload arm at
// b.Schemes[idx], keyed to that arm's declaration at b.Sources[idx]. It records nothing
// when the arm has no source node, as for an overload set the prelude seeded.
func (c *checker) recordArmDecl(e *ast.IdentExpr, b ValueBinding, idx int) {
	if idx >= len(b.Sources) {
		return
	}
	np, ok := b.Sources[idx].(*ast.NodeProvenance)
	if !ok {
		return
	}
	snapshotMapEntry(c, c.info.decls, e)
	c.info.setDecl(e, np.Node)
}

// recordNamespaceMember notes that node read b through a namespace, so codegen can
// reach the declaration that bound it. Only a declaration is recorded, because the
// one thing asked of it is whether it carries an `@js("…")` decorator; a binding with
// no source node, such as one the prelude seeded, records nothing.
func (c *checker) recordNamespaceMember(node ast.Node, b ValueBinding) {
	decl, ok := bindingDecl(b).(ast.Decl)
	if !ok {
		return
	}
	snapshotMapEntry(c, c.info.nsMembers, node)
	c.info.setNamespaceMember(node, decl)
}

// inferTuple types a tuple literal as a soltype.TupleType of its element types
// and records it in Info. Elements are typed left-to-right in the current scope.
//
// A spread element ([...xs]) splices the operand's element types into the literal.
// For example, [...pair, 3] over pair: [number, string] builds
// [number, string, number].
//
// A spread of a variadic tuple, or of an iterable that is not a tuple, has no fixed
// length, so the literal is a variadic tuple that variadicLiteral assembles.
// `[0, ...xs]` over `xs: Array<number>` is `[0, ...Array<number>]`, and `[...xs]` is
// `Array<number>`. Without one, fixedLiteral builds the tuple, where an inexact operand
// such as `[number, ...]` may only be spread last.
//
// A spread of a value that is not iterable is a SpreadNotTupleError. A spread whose operand
// already errored is absorbed silently, so the recovery sentinel does not cascade a second
// diagnostic.
func (c *checker) inferTuple(scope *Scope, lvl int, e *ast.TupleExpr) soltype.Type {
	eventRef, hasEventRef := c.eventStmtRef()
	pieces := make([]tuplePiece, 0, len(e.Elems))
	variadic := false
	// spreadSeen records whether a spread came before the current element, after which the
	// element's position in the tuple is not known.
	spreadSeen := false
	for i, el := range e.Elems {
		spread, ok := el.(*ast.ArraySpreadExpr)
		if !ok {
			elemT := c.inferExpr(scope, lvl, el)
			pieces = append(pieces, tuplePiece{fixed: []soltype.Type{elemT}})
			// The element is held at its position, the segment a tuple pattern reads it at. An
			// element after a spread is held by the whole tuple.
			if hasEventRef {
				var path []placeSeg
				if !spreadSeen {
					path = []placeSeg{{kind: namedSeg, name: strconv.Itoa(i)}}
				}
				c.emitTempFlow(el, e, path, &ownedDest{}, eventRef)
			}
			continue
		}
		spreadSeen = true
		spreadT := c.inferExpr(scope, lvl, spread.Value)
		if hasEventRef {
			c.emitSpreadFlow(spread.Value, e, eventRef)
		}
		switch op := spreadT.(type) {
		case *soltype.TupleType:
			piece := tuplePiece{fixed: op.Elems}
			shape, shaped := c.ctx.shapeOf(op)
			switch {
			case op.Inexact:
				// A residual spread fixes no prefix, so the elements stand in for one.
				prefix := op.Elems
				if shaped {
					prefix = shape.prefix
				}
				piece = tuplePiece{inexact: op, inexactPrefix: prefix, spread: spread, last: i == len(e.Elems)-1}
			case shaped && shape.rest != nil:
				piece = tuplePiece{shape: &shape}
				variadic = true
			}
			pieces = append(pieces, piece)
		case *soltype.ErrorType:
			// The operand already reported its own failure; absorb it rather than
			// layering a SpreadNotTupleError on the recovery sentinel.
		default:
			elem, ok := c.syncElemType(op)
			if !ok {
				c.report(&SpreadNotTupleError{Spread: spread, Operand: op})
				continue
			}
			pieces = append(pieces, tuplePiece{shape: &tupleShape{rest: elem}})
			variadic = true
		}
	}
	var t soltype.Type
	if variadic {
		t = c.variadicLiteral(pieces)
	} else {
		t = c.fixedLiteral(pieces)
	}
	c.recordType(e, t)
	c.recordProv(t, e, TupleElem)
	return t
}

// tuplePiece is what one element of an array literal contributes. fixed holds values at
// fixed positions: an element's own type, or every element of a spread tuple of fixed
// length. shape is a spread with a variadic middle, either a variadic tuple or an iterable
// that is not a tuple, which inferTuple reads as all middle. inexact is a spread of an
// inexact tuple, with inexactPrefix the values it holds before its open tail, spread its
// source node, and last whether it is the literal's final element.
type tuplePiece struct {
	fixed         []soltype.Type
	shape         *tupleShape
	inexact       *soltype.TupleType
	inexactPrefix []soltype.Type
	spread        *ast.ArraySpreadExpr
	last          bool
}

// fixedLiteral builds the tuple an array literal holding no variadic spread is. An inexact
// tuple spread as the last element extends the literal with its known prefix and makes the
// literal inexact. One spread anywhere else would put a later element at an unknown
// position, which is an InexactTupleSpreadError.
func (c *checker) fixedLiteral(pieces []tuplePiece) *soltype.TupleType {
	var elems []soltype.Type
	inexact := false
	for _, piece := range pieces {
		switch {
		case piece.inexact == nil:
			elems = append(elems, piece.fixed...)
		case piece.last:
			elems = append(elems, piece.inexact.Elems...)
			inexact = true
		default:
			c.report(&InexactTupleSpreadError{Spread: piece.spread, Operand: piece.inexact})
		}
	}
	return &soltype.TupleType{Elems: elems, Inexact: inexact}
}

// variadicLiteral builds the type of an array literal holding a variadic spread. The values
// before the first variadic spread form the prefix and the values after the last one form
// the suffix. Everything between joins one middle whose element type is the union of
// them, since a second variadic spread leaves no fixed position for what sits between the
// two. An inexact tuple spread is read as its known prefix followed by an `unknown` middle.
//
// `[0, ...xs]` over `xs: Array<number>` is `[0, ...Array<number>]`, which keeps the
// minimum length of one. A literal with no fixed value on either side is the `Array`
// itself, so `[...xs]` is `Array<number>`.
func (c *checker) variadicLiteral(pieces []tuplePiece) soltype.Type {
	var prefix, middle, suffix []soltype.Type
	inMiddle := false
	addVariadic := func(shape tupleShape) {
		if !inMiddle {
			prefix = append(prefix, shape.prefix...)
		} else {
			middle = append(middle, suffix...)
			middle = append(middle, shape.prefix...)
			suffix = nil
		}
		middle = append(middle, shape.rest)
		suffix = append(suffix, shape.suffix...)
		inMiddle = true
	}
	for _, piece := range pieces {
		switch {
		case piece.shape != nil:
			addVariadic(*piece.shape)
		case piece.inexact != nil:
			addVariadic(tupleShape{prefix: piece.inexactPrefix, rest: &soltype.UnknownType{}})
		case inMiddle:
			suffix = append(suffix, piece.fixed...)
		default:
			prefix = append(prefix, piece.fixed...)
		}
	}
	return c.ctx.variadicTuple(prefix, newUnion(c.ctx, middle), suffix)
}

// inferObject types an object literal as an exact soltype.ObjectType. A property
// with a static key folds into the object. A static key is an identifier label, a
// string-literal key, or a numeric key like {0: v}. A spread ({...o}) merges the
// operand object's fields in, following the same left-to-right rule the type-level
// operator applies.
//
// A computed key `{[k]: v}` whose type is one string literal, one number literal, or one
// unique symbol names a property the way a written key does, so `val k = "a"` makes
// `{[k]: 1}` the object `{a: 1}`. Any other key may name more than one property. Such a
// key contributes to an index
// signature over its widened key set instead, so `{[k]: 1}` with `k: string` is
// `{[K: string]?: 1}`. Every such key in one literal feeds one signature, whose key set
// and value are the unions of what each key contributes.
//
// A shorthand property `{x}` reads the binding x into the field x, so it types as
// `{x: x}` does. A method or constructor element reports an UnsupportedNodeError and
// is skipped.
//
// Usage-inference depth builds on this elsewhere, for example inferring an open
// object from how a value is used. Here the closed object the literal spells out is
// built.
//
// Duplicate keys follow JavaScript semantics: the last value wins, keeping the
// property at its first position ({a: 1, b: 2, a: 3} ⇒ {a: 3, b: 2}). This keeps
// property names unique, the invariant ObjectType.Prop / equalType rely on.
func (c *checker) inferObject(scope *Scope, lvl int, e *ast.ObjectExpr) soltype.Type {
	eventRef, hasEventRef := c.eventStmtRef()
	// Each element contributes one field list, folded left to right by mergeSpreadOperands so a
	// later element wins over an earlier key. A property contributes its single field; a spread
	// contributes the operand object's fields, so `{...a, x: 1}` merges a's fields under x.
	operandElems := make([][]soltype.ObjTypeElem, 0, len(e.Elems))
	inexact := false
	var sigKeys, sigValues []soltype.Type
	for _, elem := range e.Elems {
		if spread, ok := elem.(*ast.ObjSpreadExpr); ok {
			op := c.inferExpr(scope, lvl, spread.Value)
			if hasEventRef {
				c.emitSpreadFlow(spread.Value, e, eventRef)
			}
			if _, errored := op.(*soltype.ErrorType); errored {
				// The operand already reported its own failure; absorb it rather than layering a
				// SpreadNotObjectError on the recovery sentinel, the object twin of the array arm.
				continue
			}
			source := op
			// Spreading a borrow copies its fields, so the borrow is looked through when every
			// field is a value type. A reference-shaped field would leave the literal owning a
			// value the borrowed object still owns.
			if ref, isRef := op.(*soltype.RefType); isRef && c.spreadCopiesValues(ref.Inner) {
				source = ref.Inner
			}
			obj, ground := newTypeEvaluator(c.ctx, newSeenPairs()).groundToObject(source)
			if !ground {
				// A spread whose operand has no ground object shape — a type variable, a
				// primitive — cannot merge its fields. Report it and keep the rest of the object.
				c.report(&SpreadNotObjectError{Spread: spread, Operand: op})
				continue
			}
			operandElems = append(operandElems, obj.Elems)
			inexact = inexact || obj.Inexact
			continue
		}
		prop, ok := elem.(*ast.PropertyExpr)
		if !ok {
			// The method and constructor elements CallableExpr and ConstructorExpr arrive with
			// classes in M5.
			c.reportUnsupported(elem)
			continue
		}
		// A shorthand `{x}` reads the binding x through its key, so it infers and moves
		// exactly like `{x: x}`.
		value := prop.ValueExpr()
		name, ok := objKeyName(prop.Name)
		if !ok {
			computed, isComputed := prop.Name.(*ast.ComputedKey)
			if !isComputed || isSymbolMemberKey(computed.Expr) {
				// A string key spelling a reserved symbol member name, or a `Symbol.<name>`
				// key naming no well-known symbol. Blame the key itself, which has its own
				// narrower span, not the whole property.
				c.reportUnsupported(prop.Name)
				continue
			}
			// JavaScript evaluates a computed key before the value it labels.
			keyT := c.inferExpr(scope, lvl, computed.Expr)
			ft := c.inferExpr(scope, lvl, value)
			// A computed key names no field segment, so the value is held by the whole object.
			if hasEventRef {
				c.emitTempFlow(value, e, nil, &ownedDest{}, eventRef)
			}
			keyName, keySet, ok := c.computedObjKey(computed, keyT)
			switch {
			case !ok:
			case keySet == nil:
				operandElems = append(operandElems, []soltype.ObjTypeElem{&soltype.PropertyElem{Name: keyName, Type: ft}})
			default:
				sigKeys = append(sigKeys, keySet)
				sigValues = append(sigValues, ft)
				// The key may land on a property written before it and replace that value, so
				// each such property may hold either. An optional field merged after it reads as
				// that join, so `{a: "x", [s]: 1}` with `s: string` types `a` as `1 | "x"`.
				operandElems = append(operandElems, overwrittenFields(operandElems, keySet, ft))
			}
			continue
		}
		ft := c.inferExpr(scope, lvl, value)
		// A literal property is never optional or readonly.
		operandElems = append(operandElems, []soltype.ObjTypeElem{&soltype.PropertyElem{Name: name, Type: ft}})
		// With no expected type, the element takes its source's type, as F1 states. The flow
		// moves an owned source and copies a borrow.
		if hasEventRef {
			c.emitTempFlow(value, e, []placeSeg{{kind: namedSeg, name: name}}, &ownedDest{}, eventRef)
		}
	}
	elems := mergeSpreadOperands(operandElems)
	if len(sigKeys) > 0 {
		// The signature joins the elements after the merge, since the merge keys every
		// mapped member alike and would keep only the last of two.
		elems = append(elems, &soltype.MappedElem{
			Key:      c.ctx.freshMappedKey("K"),
			Keys:     newUnion(nil, sigKeys),
			Value:    newUnion(nil, sigValues),
			Optional: soltype.ModAdd,
		})
	}
	t := &soltype.ObjectType{Elems: elems, Inexact: inexact}
	c.recordType(e, t)
	c.recordProv(t, e, ObjectField)
	return t
}

// computedObjKey reads what a computed object-literal key `[k]` names, given keyT, the
// type inferred for k. A key whose type is one string literal, one number literal, or
// one unique symbol names the property keyName, and keySet is nil. Any other legal key
// returns keySet, the set of keys an index signature for it covers. That set widens each
// literal to its primitive and a unique symbol to `symbol`, so `"a" | "b"` covers
// `string`.
//
// `ok` is false when the key names nothing. A key that already failed has reported its
// own error. A key of a type that cannot key a property reports InvalidObjectKeyError,
// and a key whose type is not yet known reports the key as unsupported.
func (c *checker) computedObjKey(key *ast.ComputedKey, keyT soltype.Type) (keyName string, keySet soltype.Type, ok bool) {
	if _, failed := keyT.(*soltype.ErrorType); failed {
		return "", nil, false
	}
	ground, known := c.boundValueType(keyT)
	if !known {
		c.reportUnsupported(key)
		return "", nil, false
	}
	if name, isLit := c.ctx.mappedKeyName(ground); isLit {
		return name, nil, true
	}
	keys, legal := propertyKeySet(ground)
	if !legal {
		c.report(&InvalidObjectKeyError{Key: key.Expr, KeyType: ground})
		return "", nil, false
	}
	return "", keys, true
}

// overwrittenFields returns one optional field of type `value` for each property in
// `operands` whose name falls in `keys`. It is the operand a computed key over `keys` adds,
// since that key may land on any of those properties.
func overwrittenFields(operands [][]soltype.ObjTypeElem, keys, value soltype.Type) []soltype.ObjTypeElem {
	names := set.NewSet[string]()
	var out []soltype.ObjTypeElem
	for _, elems := range operands {
		for _, elem := range elems {
			prop, isProp := elem.(*soltype.PropertyElem)
			if !isProp || names.Contains(prop.Name) || !keySetCovers(keys, prop.Name) {
				continue
			}
			name := prop.Name
			names.Add(name)
			out = append(out, &soltype.PropertyElem{Name: name, Type: value, Optional: true})
		}
	}
	return out
}

// keySetCovers reports whether a member named `name` has a key in `keys`, a key set
// propertyKeySet built. A `string` set covers every name but a reserved symbol member
// name. A `number` set covers a name that spells a number the way JavaScript prints it,
// such as "1". A `symbol` set covers a reserved symbol member name, whether a
// well-known symbol or a unique symbol keys the member.
func keySetCovers(keys soltype.Type, name string) bool {
	isSymbol := soltype.IsSymbolMemberName(name)
	switch keys := keys.(type) {
	case *soltype.UnionType:
		for _, member := range keys.Types {
			if keySetCovers(member, name) {
				return true
			}
		}
		return false
	case *soltype.PrimType:
		switch keys.Prim {
		case soltype.StrPrim:
			return !isSymbol
		case soltype.SymPrim:
			return isSymbol
		case soltype.NumPrim:
			n, err := strconv.ParseFloat(name, 64)
			return err == nil && strconv.FormatFloat(n, 'f', -1, 64) == name
		}
	}
	return false
}

// propertyKeySet returns the primitive key set t falls in when t can key a property:
// `string`, `number`, or `symbol`, or a union of them for a union t. A literal widens
// to its primitive, a unique symbol to `symbol` and a regex type to `string`, so a key
// whose type is the union of `"a"` and a unique symbol covers `string | symbol`. `ok` is false when some part of t
// cannot key a property, such as `boolean` or an object.
func propertyKeySet(t soltype.Type) (soltype.Type, bool) {
	switch t := t.(type) {
	case *soltype.PrimType:
		switch t.Prim {
		case soltype.StrPrim, soltype.NumPrim, soltype.SymPrim:
			return t, true
		}
		return nil, false
	case *soltype.LitType:
		switch t.Lit.(type) {
		case *soltype.StrLit, *soltype.NumLit:
			return widen(t), true
		}
		return nil, false
	case *soltype.UniqueSymbolType, *soltype.RegexType:
		return widen(t), true
	case *soltype.UnionType:
		members := make([]soltype.Type, len(t.Types))
		for i, m := range t.Types {
			k, ok := propertyKeySet(m)
			if !ok {
				return nil, false
			}
			members[i] = k
		}
		return newUnion(nil, members), true
	}
	return nil, false
}

// objElemBuilder accumulates object PropertyElems under JavaScript's last-wins,
// first-position dedup: a repeated key updates the value in place at the key's
// original position, so property names stay unique — the invariant ObjectType.Prop
// and equalType rely on ({a: 1, b: 2, a: 3} ⇒ {a: 3, b: 2}). resolveObjectTypeAnn
// collects a residual-free annotation's members through it. An object literal merges
// its own operands in inferObject instead, since a literal's spread is a value.
//
// It is NOT recursive: it accumulates the direct members of ONE object level. Each
// member arrives already built, so a nested object is built by the caller's recursion
// before addElem files it.
type objElemBuilder struct {
	elems []soltype.ObjTypeElem
	pos   map[memberSlot]int // occupied access slot → index in elems
}

// memberSlot is the access a named member occupies: the name plus whether the member answers a
// read or a write. Two members collide only when they answer the same access, so a getter and a
// setter of one name coexist while a second getter replaces the first. A property answers both,
// so it collides with either half of a pair and displaces both.
type memberSlot struct {
	name  string
	write bool
}

// memberSlots returns the accesses elem answers, the keys it occupies in the builder.
func memberSlots(elem soltype.ObjTypeElem) []memberSlot {
	name := soltype.ObjElemName(elem)
	switch elem.(type) {
	case *soltype.PropertyElem:
		return []memberSlot{{name, false}, {name, true}}
	case *soltype.MethodElem, *soltype.GetterElem:
		return []memberSlot{{name, false}}
	case *soltype.SetterElem:
		return []memberSlot{{name, true}}
	}
	return nil
}

func newObjElemBuilder(capacity int) *objElemBuilder {
	return &objElemBuilder{
		elems: make([]soltype.ObjTypeElem, 0, capacity),
		pos:   make(map[memberSlot]int, capacity),
	}
}

// addElem files a named member under every access it answers, replacing whatever held those
// accesses before. The last member of a name wins and the first one's position is kept, which is
// the rule `{a: 1, b: 2, a: 3}` follows to yield `{a: 3, b: 2}` and the unique-key shape
// ObjectType.Prop and equalType rely on.
//
// Two methods of one name are the exception. They are the arms of an overload set rather than a
// redeclaration, so the later signature joins the earlier element instead of replacing it,
// matching what a class body builds through appendMethodSig.
//
// An unnamed member — a construct signature — occupies no slot and is appended as-is.
//
// The result reports whether this member displaced an earlier one, which is a redeclaration
// rather than a first declaration. A caller that treats one as an error reports it and keeps the
// collapsed list as the recovery. Merging two methods into an overload set is not a
// displacement, so it reports false.
func (b *objElemBuilder) addElem(elem soltype.ObjTypeElem) bool {
	slots := memberSlots(elem)
	if len(slots) == 0 {
		b.elems = append(b.elems, elem)
		return false
	}
	// Collect every position this member displaces. A property answers both accesses, so it can
	// displace two elements at once — the getter and the setter of a pair.
	displaced := []int{}
	for _, slot := range slots {
		i, held := b.pos[slot]
		if !held {
			continue
		}
		if incoming, isMethod := elem.(*soltype.MethodElem); isMethod {
			if existing, wasMethod := b.elems[i].(*soltype.MethodElem); wasMethod {
				existing.Signatures = append(existing.Signatures, incoming.Signatures...)
				return false
			}
		}
		if !slices.Contains(displaced, i) {
			displaced = append(displaced, i)
		}
	}
	// The earliest displaced position is the one this member inherits, keeping the first
	// occurrence's place. Any other displaced element is tombstoned, since removing it here
	// would shift every index already recorded in pos.
	at := len(b.elems)
	if len(displaced) > 0 {
		at = slices.Min(displaced)
		for _, i := range displaced {
			// Release the accesses the displaced member held. One it answered and the
			// incoming member does not must fall free rather than point at the replacement,
			// so a getter overriding a property leaves the write open for a later setter.
			for _, s := range memberSlots(b.elems[i]) {
				delete(b.pos, s)
			}
			b.elems[i] = nil
		}
		b.elems[at] = elem
	} else {
		b.elems = append(b.elems, elem)
	}
	for _, slot := range slots {
		b.pos[slot] = at
	}
	return len(displaced) > 0
}

// result returns the members in first-occurrence order, dropping the tombstones addElem leaves
// where a later member displaced an earlier one it did not take the position of.
func (b *objElemBuilder) result() []soltype.ObjTypeElem {
	out := make([]soltype.ObjTypeElem, 0, len(b.elems))
	for _, e := range b.elems {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

// inferMember types a field read (recv.prop) in value position: it resolves the
// member as a path and demands a value, so a property read returns its type while
// a member that resolves to a namespace (A.B used as a value) is rejected. A read
// through an optional link that may short-circuit, as in `recv?.prop`, also yields
// `undefined`.
func (c *checker) inferMember(scope *Scope, lvl int, e *ast.MemberExpr) soltype.Type {
	return c.chainValue(lvl, c.resolveMemberPath(scope, lvl, e, false), e)
}

// inferIndex types `obj[index]` in value position. resolveIndexPath reads a namespace
// member, a property the key names, or an element through the receiver's array, tuple,
// or index-signature type. A read through an optional link that may short-circuit, as
// in `obj?[index]`, also yields `undefined`.
func (c *checker) inferIndex(scope *Scope, lvl int, e *ast.IndexExpr) soltype.Type {
	return c.chainValue(lvl, c.resolveIndexPath(scope, lvl, e, false), e)
}

// resolveLinkObject resolves the object of a member or index link. optional is the
// link's `?.`. The result of an optional link has the object's `null` and `undefined`
// members removed, and sets shortCircuits when the object had any.
func (c *checker) resolveLinkObject(scope *Scope, lvl int, object ast.Expr, optional bool) pathResult {
	obj := c.resolvePath(scope, lvl, object, true)
	if !optional || obj.err || obj.ns != nil {
		return obj
	}
	value, nullable := definedReceiver(obj.value)
	return pathResult{
		value:         value,
		shortCircuits: obj.shortCircuits || nullable,
		// Removing the nullish members leaves the value in the same binding, so
		// `xs[0]?.bump()` mutates what `val mut xs` owns.
		place: fieldPlace(obj.place, value),
	}
}

// resolveMemberPath resolves `obj.prop`. It first resolves the object as a path —
// so a namespace object (Foo.bar, A.B.c) walks through as a non-lexical member
// lookup — and otherwise types the object as an ordinary value receiver and reads
// the property structurally. An optional link `obj?.prop` reads the property off obj's
// defined members, and the result carries the shortCircuits flag pathResult documents.
func (c *checker) resolveMemberPath(scope *Scope, lvl int, e *ast.MemberExpr, objPos bool) pathResult {
	obj := c.resolveLinkObject(scope, lvl, e.Object, e.OptChain)
	if obj.err {
		return pathResult{err: true}
	}
	if e.Prop == nil || e.Prop.Name == "" {
		// A malformed `recv.` with no valid property name: the parser already
		// reported the missing identifier, so constraining recv <: {"": res} here
		// would only layer a spurious "object is missing property: " on top. Yield
		// the ErrorType recovery sentinel (PR8) — NOT a raw never — so that if this
		// read flows into a sink (`if recv. {}`, `await recv.`, `var x = recv.`) the
		// sentinel absorbs in constrain rather than cascading `never <: …`. report
		// already emitted the diagnostic here (via the parser), so no extra error.
		t := soltype.Type(&soltype.ErrorType{})
		c.recordType(e, t)
		return pathResult{value: t}
	}
	if obj.ns != nil {
		return c.resolveNamespaceMember(lvl, e, e.Prop, obj.ns, obj.place, e.Prop.Name)
	}
	// The outermost read of the chain emits a read of the full path `pair.a` rather than
	// the spine's bare root. A spine step has objPos true and emits nothing, since the full
	// place subsumes it.
	if !objPos {
		c.emitMemberRead(e)
	}
	r := c.valueMember(lvl, e, obj.value, obj.place)
	r.shortCircuits = obj.shortCircuits
	r.place = fieldPlace(obj.place, r.value)
	c.noteMutPlace(e, r.place)
	return r
}

// valueMember reads property prop off a value receiver: it allocates a fresh
// result var and constrains recv <: {prop: fieldVar, ...} — the basic form from the
// plan's §3.2 table. The requirement is INEXACT: a member read asks only that the
// receiver has AT LEAST this property, so width tolerance is expressed as
// inexactness rather than as an unconditionally width-tolerant arm.
//
// This inexactness currently flows out to the inferred param type. A param used
// only through member reads coalesces to its upper bound, so `fn (p) { p.foo }`
// infers an inexact param `{foo: number, ...}`. M4 phase B PR B1 ("close
// usage-inferred shapes to exact") will seal that coalesced result to exact via
// the Policy-A close, rendering `{foo: number}`. The per-access requirement minted
// here stays inexact; only the coalesced result is closed.
//
// The ObjectType <: ObjectType arm of constrain lowers fieldVar from the receiver's
// matching property (so fieldVar coalesces to that property's type); a receiver
// missing the property surfaces as a MissingPropertyError stamped with the member's span.
func (c *checker) valueMember(lvl int, e *ast.MemberExpr, recv soltype.Type, place *ownedPlace) pathResult {
	// Record the fresh result var against the .prop IDENTIFIER (not the whole
	// MemberExpr), so a missing-property read blames the property (.foo), not the
	// receiver.
	return c.valueProp(lvl, e, e.Prop, e.Prop.Name, recv, place)
}

// valueProp is the shared core of property access off a value receiver, used by
// both dot access (obj.prop) and constant-string index access (obj["foo-bar"]).
// blame is the node a constraint failure points at — the whole access expression;
// provNode is the node the fresh result var's provenance is recorded against —
// the property identifier for dot access, the string-literal key for index access
// — so a missing-property read blames the property, not the receiver. name is the
// property key being read.
func (c *checker) valueProp(lvl int, blame ast.Node, provNode ast.Node, name string, recv soltype.Type, place *ownedPlace) pathResult {
	// Read-after-write (M4 C3): a read of a field just written to the same receiver
	// var returns the recorded concrete type instead of minting a fresh var, so
	// `obj.x = 5; obj.x` is `number`. The write already constrained the receiver to
	// carry the field, so no additional requirement is needed here.
	//
	// Provenance is deliberately NOT recorded on the returned type. Unlike the fresh
	// `fieldVar` below, the recorded type is SHARED — it also sits in the `written` map, in
	// the write's requirement, and is handed to every read of this field — so it is not
	// the freshly-minted unique pointer recordProv requires (recording it would panic
	// under debugProv and mis-blame the other aliases). A later constraint failure on
	// this value therefore blames its constraint site rather than this `.prop`, the
	// same graceful site fallback a Prov-less type takes everywhere (see
	// TestBlameUndefinedSubjectFallsBackToCallSite).
	if c.fn != nil {
		if v, ok := recv.(*soltype.TypeVarType); ok {
			if t, found := c.fn.written[fieldKey{recvID: v.ID, field: name}]; found {
				c.recordType(blame, t)
				return pathResult{value: t}
			}
		}
	}
	// Strip the borrow wrapper before building the field-read requirement (D2):
	//   - Reading a field through a `mut`/`'a` borrow is always legal and yields
	//     the field's value, not the borrow.
	//   - It keeps the requirement off the RefType, so the RefType<:bare escape
	//     guard fires only when the borrow flows into an owned destination, not on a read.
	//   - A non-borrow receiver is returned unchanged, leaving plain vars untouched.
	//   - A union receiver peels each member's borrow, so a read off a union of
	//     borrows reads each member through the union for-all rule.
	recvCarrier := readCarrier(recv)
	// A primitive has no members of its own. `(1.5).toFixed(2)` reads `toFixed` off
	// the `Number` class, as JavaScript does at runtime. The class comes from the
	// package that declares it, so a module declaring its own `Number` does not change
	// what a number's members are. A union whose members map to different classes, as
	// `number | string` does, is read member by member in constrainUnionFieldRead.
	if wrapper, ok := c.primitiveWrapper(recvCarrier); ok {
		recv, recvCarrier = wrapper, wrapper
	}
	// A variadic tuple is an array at least as long as its fixed elements, so it reads
	// `length` and the methods off `Array` of every element it may hold.
	if array, ok := c.ctx.variadicArray(recvCarrier); ok {
		recv, recvCarrier = array, array
	}
	// A class instance, and any member that is a method or getter rather than a plain
	// field, resolves through the projected class body by direct member lookup rather
	// than the structural field-requirement below — the constraint path reads only
	// PropertyElems and cannot see a method or getter (M5 B1).
	if res, ok := c.projectedMember(lvl, blame, name, recv, recvCarrier, place); ok {
		return res
	}
	// A `self` receiver inside a class body binds to the full instance object, which
	// carries method, getter, and setter members alongside fields. A read of such a
	// member resolves through member lookup here, since the structural field-requirement
	// path below reads only properties and panics on a non-property member (M5 B3).
	if res, ok := c.classBodyMember(lvl, blame, name, recv, recvCarrier, place); ok {
		return res
	}
	// A static read `Point.origin` resolves through member lookup here, since the
	// structural path below reads only properties and misses a static method or accessor.
	if res, ok := c.classValueMember(lvl, blame, name, recvCarrier); ok {
		return res
	}
	// A method, getter, or setter carried by a plain object type resolves here, since the
	// structural path below reads only properties. This is the annotation twin of the class
	// lookups above: an object type annotation is the one source of such an object, an object
	// literal having no syntax for these members.
	if res, ok := c.objectMember(lvl, blame, name, recvCarrier); ok {
		return res
	}
	// A generator receiver resolves through its own member list, which carries the `next`
	// method a caller advances it with. The structural path below cannot serve it. constrain
	// has no rule taking a generator to an object, so the field requirement that path builds
	// would fail on the receiver rather than read a member.
	if res, ok := c.generatorMember(lvl, blame, provNode, name, recvCarrier); ok {
		return res
	}
	fieldVar := c.freshAt(lvl)
	req := &soltype.ObjectType{
		Elems:   []soltype.ObjTypeElem{&soltype.PropertyElem{Name: name, Type: fieldVar}},
		Inexact: true, // "has at least this property" — width tolerance is inexactness
	}
	// A union receiver reaches the structural requirement below, whose result is joined
	// per member inside constrain by constrainUnionFieldRead. A receiver joined from two
	// branches reaches each of its lower bounds through constrain instead. Neither path
	// has access to the enclosing throws sink, so the getters they may read through are
	// raised here, where the sink is in scope, and registered for req so constrain lets
	// them fill it.
	c.raiseUnionAccessorThrows(lvl, blame, name, recvCarrier, req)
	c.recordUnionMethodRead(blame, name, recvCarrier)
	// The member-requirement record {prop: fieldVar} is deliberately NOT recorded —
	// MissingPropertyError blames this inner fieldVar, so the record would be a dead
	// entry (§3.3).
	c.recordProv(fieldVar, provNode, MemberAccess)
	c.constrain(blame, recvCarrier, req)
	c.noteInferredRecvRead(blame, recvCarrier)
	// fieldReadBorrow takes the whole receiver and unwraps mut/lifetime internally,
	// applying PR 4 rule 4 to produce the field-bounded borrow.
	out := c.fieldReadBorrow(fieldVar, recv, name, lvl)
	c.recordType(blame, out)
	return pathResult{value: out}
}

// fieldReadBorrow applies PR 4 rule 4. A member read yields a borrow of the
// field bounded by the receiver when the field is reference-shaped. An owned
// receiver mints a fresh lifetime here. A borrowed receiver's lifetime passes
// through. The wrap reads the field's static shape off a concrete receiver
// carrier. A primitive or function field stays a value, since PrimType and
// FuncType are excluded from RefInner. A field whose static type is itself an
// immutable borrow copies the borrow out flat rather than nesting, setting up
// PR 9's nested-borrow normalization. An optional field reads as that borrow or
// `undefined`.
//
// A receiver whose shape is not statically known returns the existing `fieldVar`
// unchanged. A usage-inferred TypeVar carrier and an index path with no
// concrete property both fall into this branch. The inferred-receiver paths
// keep their pre-PR-4 behaviour, so only annotated reference shapes pick up
// the new borrow. The exception is an immutable borrow whose inner is in
// readThroughVars, which reads as `fieldVar` borrowed at the receiver's lifetime.
//
// A field typed by a rigid type parameter `T` reads off an immutable borrow at
// lifetime `'a` as `&'a T`.
func (c *checker) fieldReadBorrow(fieldVar *soltype.TypeVarType, recv soltype.Type, name string, lvl int) soltype.Type {
	recvInner, recvMut, recvLt := soltype.UnwrapRef(recv)
	prop, ok := c.declaredField(recv, name)
	if !ok {
		// The field's type is not known yet, so the read keeps the receiver's borrow, as a read
		// through a written `&` parameter keeps it for a reference-shaped field. A use that needs
		// a value type copies the field out, which constrain allows for a borrow of a variable.
		if v, isVar := recvInner.(*soltype.TypeVarType); isVar && recvLt != nil && !recvMut && c.readThroughVars.Contains(v) {
			c.addReadThroughVar(fieldVar)
			return soltype.NewRef(false, recvLt, fieldVar)
		}
		return fieldVar
	}
	if !prop.Optional {
		// A rigid type parameter has no shape the body may rely on, the same as a field
		// whose type inference has not settled, so the read keeps the receiver's borrow as
		// the readThroughVars branch above does. `p.x` off `p: &'a {x: T0}` reads as a
		// borrow of fieldVar, whose lower bound is `T0`, so it renders `&'a T0`, the type
		// `fn read(p) { return p.x }` infers for the same read.
		if tp, isRigid := prop.Type.(*soltype.TypeVarType); isRigid && tp.Rigid != nil && recvLt != nil && !recvMut {
			c.ctx.markRigidReadVar(fieldVar)
			return soltype.NewRef(false, recvLt, fieldVar)
		}
		// A `&mut` field read through an immutable borrow of a context-typed parameter lends an
		// immutable borrow at the receiver's lifetime. That is the reading the parameter has
		// when it is a variable bounded by the context, so a closure body cannot write through
		// `x.m` off `x: &C` for `m: &'a mut Box` whichever way `x` got its type.
		if ref, isRef := recv.(*soltype.RefType); isRef && !recvMut && c.contextBorrows.Contains(ref) {
			if field, isRef := prop.Type.(*soltype.RefType); isRef && field.Mut {
				return &soltype.RefType{Mut: false, Lt: recvLt, Inner: field.Inner}
			}
		}
		if borrow, ok := c.fieldBorrow(prop.Type, fieldVar, recvMut, recvLt, lvl); ok {
			// The borrow wraps fieldVar rather than the declared field type. A read off
			// the borrow, as `.y` in `p.x.y`, still reads the declared field type.
			if ref, isRef := borrow.(*soltype.RefType); isRef && ref.Inner == soltype.RefInner(fieldVar) {
				c.addDeclaredReadShape(fieldVar, prop.Type)
			}
			return borrow
		}
		return fieldVar
	}
	// An optional field may be absent, so its read is the field's borrow or `undefined`.
	// fieldVar's lower bound already holds that `undefined`, so an immutable borrow wraps
	// the declared field type instead.
	if borrow, ok := c.fieldBorrow(prop.Type, nil, recvMut, recvLt, lvl); ok {
		return newUnion(nil, []soltype.Type{borrow, &soltype.UndefinedType{}})
	}
	return fieldVar
}

// contextBorrowCopy returns t with its borrow at a fresh lifetime, and adds that borrow to
// contextBorrows. The borrow members of a union share one fresh lifetime for each lifetime
// they have in t, so `&'a A | &'a B` stays a borrow at a single lifetime. Any other t is
// returned as it is.
func (c *checker) contextBorrowCopy(t soltype.Type, lvl int) soltype.Type {
	fresh := map[soltype.Lifetime]soltype.Lifetime{}
	copyBorrow := func(t soltype.Type) soltype.Type {
		ref, isRef := t.(*soltype.RefType)
		if !isRef {
			return t
		}
		lt, ok := fresh[ref.Lt]
		if !ok {
			lt = c.ctx.freshLifetime(lvl)
			fresh[ref.Lt] = lt
		}
		cp := &soltype.RefType{Mut: ref.Mut, Lt: lt, Inner: ref.Inner}
		c.addContextBorrow(cp)
		return cp
	}
	union, isUnion := t.(*soltype.UnionType)
	if !isUnion || !hasBorrowMember(union) {
		return copyBorrow(t)
	}
	members := make([]soltype.Type, len(union.Types))
	for i, member := range union.Types {
		members[i] = copyBorrow(member)
	}
	return &soltype.UnionType{Types: members}
}

// addContextBorrow adds ref to contextBorrows.
func (c *checker) addContextBorrow(ref *soltype.RefType) {
	if c.contextBorrows == nil {
		c.contextBorrows = set.NewSet[*soltype.RefType]()
	}
	c.contextBorrows.Add(ref)
}

// addUnannotatedParamVar adds v to unannotatedParamVars.
func (c *checker) addUnannotatedParamVar(v *soltype.TypeVarType) {
	if c.unannotatedParamVars == nil {
		c.unannotatedParamVars = set.NewSet[*soltype.TypeVarType]()
	}
	c.unannotatedParamVars.Add(v)
}

// addReadThroughVar adds v to readThroughVars.
func (c *checker) addReadThroughVar(v *soltype.TypeVarType) {
	if c.readThroughVars == nil {
		c.readThroughVars = set.NewSet[*soltype.TypeVarType]()
	}
	c.readThroughVars.Add(v)
}

// addDeclaredReadShape records shape as the declared type of the field read whose result
// variable is v.
func (c *checker) addDeclaredReadShape(v *soltype.TypeVarType, shape soltype.Type) {
	if c.declaredReadShapes == nil {
		c.declaredReadShapes = map[*soltype.TypeVarType]soltype.Type{}
	}
	c.declaredReadShapes[v] = shape
}

// declaredField returns the property named name on the field list a receiver of type recv
// carries. It returns false when recv's shape is not statically known or declares no such
// property. A receiver that borrows the result variable of an earlier field read carries
// the field list of that field's declared type.
func (c *checker) declaredField(recv soltype.Type, name string) (*soltype.PropertyElem, bool) {
	// An alias and a class name the same field list an object type writes inline, so each
	// resolves to that list before the read. Without this a receiver annotated `&mut Config`
	// or `&mut Box` would declare no fields and its reads would lose their mutability, while
	// the inline `&mut {…}` spelling of the same type kept it.
	carrier := soltype.CarrierOf(recv)
	if v, isVar := carrier.(*soltype.TypeVarType); isVar {
		if shape, found := c.declaredReadShapes[v]; found {
			carrier = shape
		}
	}
	carrier = c.memberCarrier(carrier)
	if ct, isClass := c.classCarrier(carrier); isClass {
		// Projected at the instance's arguments, so a field typed `T` reads as the
		// argument `Box<number>` supplies rather than as the declared parameter.
		if body, ok := c.ctx.projectClassBody(ct); ok {
			carrier = body
		}
	}
	obj, ok := carrier.(*soltype.ObjectType)
	if !ok {
		return nil, false
	}
	// A receiver written through a mapped type, such as `&mut Readonly<{a: {b: number}}>`,
	// declares `a` only after reduction. Reading the reduced field keeps the receiver's `mut`
	// on the field's borrow, the same as the inline `&mut {readonly a: {b: number}}`.
	obj = c.reducedObject(obj)
	// A member that stays unreduced may declare or override any field, so no field read off
	// the rest of the list is the one the receiver holds.
	if soltype.HasResidualElem(obj.Elems) {
		return nil, false
	}
	return obj.Prop(name)
}

// fieldBorrow returns the value a read of a field typed fieldType yields off a receiver
// with mutability recvMut and lifetime recvLt, and false when the read yields the field
// as a plain value. readVar is the inner an immutable borrow of an object-shaped field
// wraps. A nil readVar wraps fieldType itself.
func (c *checker) fieldBorrow(fieldType soltype.Type, readVar soltype.RefInner, recvMut bool, recvLt soltype.Lifetime, lvl int) (soltype.Type, bool) {
	switch fieldType := fieldType.(type) {
	case *soltype.RefType:
		if !fieldType.Mut {
			// Flat copy-out of an immutable borrow field. Immutable borrows are
			// freely duplicable, so the read hands back the field's borrow at
			// its own lifetime rather than nesting under the receiver's. A
			// `&mut` field falls through to the no-wrap branch. Aliasing a
			// mutable borrow needs the move-engine work in PR 6, and PR 9
			// retires the depth-two `&mut &mut` shape entirely.
			return fieldType, true
		}
		return nil, false
	case *soltype.UnionType:
		// A borrowed receiver lends each member of a union field the way it lends a field of
		// that member's type. `x.inner` off `x: &'a C` with `inner: Box | null` reads as
		// `&'a Box | null`. An owned receiver yields the field's value whole.
		if recvLt == nil {
			return nil, false
		}
		members := make([]soltype.Type, len(fieldType.Types))
		lent := false
		for i, m := range fieldType.Types {
			if borrow, ok := c.fieldBorrow(m, nil, recvMut, recvLt, lvl); ok {
				members[i], lent = borrow, true
				continue
			}
			members[i] = m
		}
		if !lent {
			return nil, false
		}
		return newUnion(nil, members), true
	case *soltype.ObjectType, *soltype.TupleType, *soltype.ClassType, *soltype.AliasType:
		// An alias of a value type, such as `type Id = number`, is copied like the type it
		// names.
		if c.ctx.copiesOutOfBorrow(fieldType) {
			return nil, false
		}
		// A bare object/tuple field a borrowed receiver lends is read as a
		// receiver-bounded borrow whose mutability follows the receiver (PR 14): a
		// mutable borrow yields `&mut`, an immutable one `&`. This is where the lazy
		// deep-mut rule lives — under a `&mut {a: {x}}` receiver, `p.a` reads `&mut {x}`.
		//
		// A class-typed or alias-typed field lends the same way, so a chain keeps carrying
		// mutability when one of its links names a declaration instead of writing an object
		// inline. `config.certificates.push(x)` is that case: `certificates` is typed
		// `Array<T>`, a class, and capping the chain there would leave it unwritable
		// through a `mut` receiver.
		lt := recvLt
		if lt == nil {
			// An owned receiver yields the field's owned value, not a borrow, so a
			// field read can be moved out of it. `pair.a` off an owned `pair` is the
			// owned field `{x}` and flows into an owned binding, argument, return, or
			// store as a move of `pair.a`, whose place is the field's. Whether the field
			// may be mutated is decided by the binding the receiver is an owned layer of.
			return fieldType, true
		}
		if recvMut {
			// Mutable read: keep the concrete field shape as the borrow's inner, the
			// role the eager form's owned-mut cell played, so a chained read `p.a.b.c`
			// sees the nested structure and the borrow survives the co-occurrence pass.
			// Routing it through `fieldVar` would pin the var invariant in both
			// polarities and widen it into a union that peels the borrow.
			return &soltype.RefType{Mut: true, Lt: lt, Inner: fieldType.(soltype.RefInner)}, true
		}
		// Immutable read: route through the fresh field-read var (PR 4).
		inner := readVar
		if inner == nil {
			inner = fieldType.(soltype.RefInner)
		}
		return &soltype.RefType{Mut: false, Lt: lt, Inner: inner}, true
	default:
		return nil, false
	}
}

// resolveIndexPath resolves `obj[index]`. A namespace object is indexed by a
// constant string key, so `Foo["bar"]` is the bracket form of `Foo.bar`, while a dynamic
// key such as `Foo[k]` is rejected. A value object indexed by a key that names one
// property reads that property the way dot access does. `obj["foo-bar"]` is that form,
// and lets the source name a property whose key is not a valid identifier. Every other
// key reads through dynamicIndexRead. An optional link `obj?[index]` reads off obj's
// defined members, the way resolveMemberPath reads `obj?.prop`.
func (c *checker) resolveIndexPath(scope *Scope, lvl int, e *ast.IndexExpr, objPos bool) pathResult {
	obj := c.resolveLinkObject(scope, lvl, e.Object, e.OptChain)
	if obj.err {
		return pathResult{err: true}
	}
	if obj.ns != nil {
		name, ok := constStringKey(e.Index)
		switch {
		case ok:
			return c.resolveNamespaceMember(lvl, e, e.Index, obj.ns, obj.place, name)
		case obj.ns.AsValue != nil && len(obj.ns.AsValue.Schemes) > 0:
			// A dynamic key indexes the value a package's `export = arr` names, as in
			// `arr[i]`.
			value := c.bindingValue(lvl, *obj.ns.AsValue)
			obj = pathResult{value: value, shortCircuits: obj.shortCircuits, place: asValuePlace(obj.place, value)}
		default:
			c.report(&DynamicNamespaceIndexError{Index: e, NS: obj.ns})
			return pathResult{err: true}
		}
	}
	var r pathResult
	if name, ok := c.indexKeyName(scope, lvl, e, obj.value); ok {
		if !objPos {
			c.emitMemberRead(e)
		}
		r = c.valueProp(lvl, e, e.Index, name, obj.value, obj.place)
	} else if _, isNever := obj.value.(*soltype.NeverType); isNever && obj.shortCircuits {
		// definedReceiver returns `never` for a receiver that is always nullish. The link
		// always short-circuits, so there is no element to read.
		c.recordType(e, obj.value)
		r = pathResult{value: obj.value}
	} else {
		r = c.dynamicIndexRead(lvl, e, obj.value, objPos)
	}
	r.shortCircuits = obj.shortCircuits
	// An element is an owned layer of its container, the same as a field, so
	// `val mut xs: Array<{x: number}>` admits `xs[0].x = 1`.
	r.place = fieldPlace(obj.place, r.value)
	c.noteMutPlace(e, r.place)
	return r
}

// indexKeyName returns the property name an index key names on a receiver of type recv,
// and false when the key may name more than one. A string literal, a well-known symbol
// such as `Symbol.iterator`, and an expression whose type is one string literal or one
// unique symbol each name one property. `val k = "a"` makes `obj[k]` read the property
// `a`, and `declare val sym: unique symbol` makes `obj[sym]` read the property keyed
// off `sym`.
//
// A key whose type is one number literal names the property its digits spell, as
// `{0: v}` stores under "0", unless the receiver is read by position. `t[0]` reads a
// tuple's first element, which the structural property read would miss.
//
// It infers e.Index unless the key is a string literal or a well-known symbol, so a
// caller reads the key's type afterwards from `Info` rather than inferring the key a
// second time.
func (c *checker) indexKeyName(scope *Scope, lvl int, e *ast.IndexExpr, recv soltype.Type) (string, bool) {
	if name, ok := constStringKey(e.Index); ok {
		return name, true
	}
	if name, ok := wellKnownSymbolMember(e.Index); ok {
		return name, true
	}
	key, ok := c.boundValueType(c.inferExpr(scope, lvl, e.Index))
	if !ok {
		return "", false
	}
	if name, ok := c.ctx.keyMemberName(key); ok {
		return name, true
	}
	if name, ok := c.ctx.mappedKeyName(key); ok && !c.readsByPosition(recv) {
		return name, true
	}
	return "", false
}

// readsByPosition reports whether a number key indexes recv by position rather than by
// property name. A tuple and an array instance are read by position, and so is a
// receiver boundValueType cannot read, which leaves the access to the evaluator. An
// object or another class instance is read by name.
func (c *checker) readsByPosition(recv soltype.Type) bool {
	t, ok := c.boundValueType(recv)
	if !ok {
		return true
	}
	switch t := c.memberCarrier(peelBorrows(t)).(type) {
	case *soltype.ObjectType:
		return false
	case *soltype.ClassType:
		_, isArray := c.ctx.arrayElem(t)
		return isArray
	}
	return true
}

// reportNullishReceiver reports each of `null` and `undefined` that recv, the receiver of the
// index access e, may be. It returns false when recv is never nullish.
func (c *checker) reportNullishReceiver(e *ast.IndexExpr, recv soltype.Type) bool {
	bound, ok := c.boundValueType(recv)
	if !ok {
		return false
	}
	reported := false
	for _, member := range c.unionMembers(bound) {
		if isNullishAtom(member) {
			c.constrain(e, member, &soltype.ObjectType{Inexact: true})
			reported = true
		}
	}
	return reported
}

// dynamicIndexRead resolves `recv[k]` for a key that names no single property, once
// indexKeyName has inferred the key. It types the read as the indexed access
// `Recv[Kt]` and reduces it with the evaluator a type-level `T[K]` uses, so `d[k]`
// agrees with `D[K]`, except that a read of an array element or an absent key also yields
// `undefined`. The reduction reads an array's element type, a tuple's element
// at a literal position, and an object's index signature, and it reports a key the
// receiver cannot be read at. A receiver that may be `null` or `undefined` is reported too.
//
// The receiver and the key are each read through boundValueType first, since a read of
// a binding is a variable bounded below by the binding's type. An operand it cannot
// read, such as a parameter whose type is inferred from its uses, leaves the read
// unsupported.
//
// The access is reduced with the receiver's borrow peeled, and elementRead puts the borrow
// back on the element. `arr[0]` off `arr: &mut Array<{x: number}>` reads as
// `&mut {x: number}`.
//
// The evaluator cannot reduce an access over type parameters alone, such as `item[key]`
// for `item: T` and `key: K` with `K: keyof T`. Such a read is typed as `T[K]` when the
// key is within `keyof T`, and is unsupported otherwise.
func (c *checker) dynamicIndexRead(lvl int, e *ast.IndexExpr, recv soltype.Type, objPos bool) pathResult {
	if c.reportNullishReceiver(e, recv) {
		return pathResult{err: true}
	}
	lender := recv
	// A literal position of a variadic tuple reads the values that position may hold. Any
	// other index may land anywhere, so it reads off `Array` of every value the tuple holds.
	if key, ok := c.boundValueType(c.info.TypeOf(e.Index)); ok {
		if shape, ok := c.ctx.variadicShape(recv); ok {
			if i, isPos := literalPosition(key); isPos {
				if !objPos {
					c.emitMemberRead(e)
				}
				elem, mayBeAbsent := shape.at(i)
				return pathResult{value: c.recordElementRead(lvl, e, elem, key, lender, mayBeAbsent)}
			}
		}
	}
	if array, ok := c.ctx.variadicArray(recv); ok {
		recv = array
	}
	access, ok := c.indexAccess(e, recv)
	if !ok {
		c.reportUnsupported(e)
		return pathResult{err: true}
	}
	reduced, reduceErrs, ok := c.ctx.reduceResidual(access, newSeenPairs())
	if len(reduceErrs) > 0 {
		c.blameConstraintErrors(e, reduceErrs)
		return pathResult{err: true}
	}
	if !ok {
		if !c.typeParamAccess(access) {
			c.reportUnsupported(e)
			return pathResult{err: true}
		}
		reduced = access
	}
	if !objPos {
		c.emitMemberRead(e)
	}
	mayBeAbsent := c.readsSignature(access) || c.readsArrayElement(access)
	return pathResult{value: c.recordElementRead(lvl, e, reduced, access.Index, lender, mayBeAbsent)}
}

// elementRead returns the value a read of an element typed elem yields off the receiver recv,
// where `key` is the index's type. A borrowed receiver lends the element at the receiver's own
// mutability and lifetime, by the rules fieldBorrow applies to a field. The value is elem
// itself, and `lent` is false, in these cases:
//
//   - The receiver is owned.
//   - The element is a value type, which is copied.
//   - The element is a borrow, which is handed on.
//   - The key names a getter, which returns a value the receiver does not hold.
//
// `mut` reports whether every borrow the read lends is `&mut`. A receiver joined from several
// borrows, as `if c { a } else { b }` is, lends the element of each, and so does each member
// of a union key.
func (c *checker) elementRead(elem, key, recv soltype.Type, lvl int) (value soltype.Type, lent, mut bool) {
	bound, ok := c.boundValueTypeKeepingParams(recv)
	if !ok || !hasBorrowShape(bound) {
		return elem, false, false
	}
	recvs, keys := []soltype.Type{bound}, []soltype.Type{key}
	if u, isUnion := bound.(*soltype.UnionType); isUnion {
		recvs = u.Types
	}
	if u, isUnion := key.(*soltype.UnionType); isUnion {
		keys = u.Types
	}
	if len(recvs) == 1 && len(keys) == 1 {
		ref, isRef := bound.(*soltype.RefType)
		if !isRef || c.namesGetter(ref.Inner, key) {
			return elem, false, false
		}
		borrow, ok := c.fieldBorrow(elem, nil, ref.Mut, ref.Lt, lvl)
		if !ok {
			return elem, false, false
		}
		if _, held := c.borrowOfType(elem); held {
			return borrow, false, false
		}
		return borrow, true, ref.Mut
	}
	// Each receiver and key pair reads its own element, so the element of one joined array is
	// not lent at the lifetime of another.
	mut = true
	var members []soltype.Type
	for _, r := range recvs {
		for _, k := range keys {
			access := &soltype.IndexType{Target: peelBorrows(r), Index: k}
			reduced, errs, ok := c.ctx.reduceResidual(access, newSeenPairs())
			if !ok || len(errs) > 0 {
				return elem, false, false
			}
			member, memberLent, memberMut := c.elementRead(reduced, k, r, lvl)
			members = append(members, member)
			if memberLent {
				lent, mut = true, mut && memberMut
			}
		}
	}
	return newUnion(nil, members), lent, lent && mut
}

// namesGetter reports whether `key` names a getter of a value of type `target`.
func (c *checker) namesGetter(target, key soltype.Type) bool {
	name, ok := c.ctx.keyMemberName(key)
	if !ok {
		return false
	}
	carrier := c.memberCarrier(target)
	if ct, isClass := c.classCarrier(carrier); isClass {
		if body, ok := c.ctx.projectClassBody(ct); ok {
			carrier = body
		}
	}
	obj, isObj := carrier.(*soltype.ObjectType)
	if !isObj {
		return false
	}
	member, _ := obj.ReadMember(name)
	_, isGetter := member.(*soltype.GetterElem)
	return isGetter
}

// readsSignature reports whether `access` reads an object through its index signature, whose
// key may be absent.
func (c *checker) readsSignature(access *soltype.IndexType) bool {
	obj, isObj := c.memberCarrier(access.Target).(*soltype.ObjectType)
	if !isObj {
		return false
	}
	if name, ok := c.ctx.keyMemberName(access.Index); ok {
		if _, declared := obj.Member(name); declared {
			return false
		}
	}
	_, found := c.ctx.indexSignatureFor(obj, access.Index, newSeenPairs())
	return found
}

// readsArrayElement reports whether `access` may read an array at a numeric key, where the array
// may be too short to hold an element. A union target or key reads an array when any of its
// members does, and an intersection target when any of its members is an array.
func (c *checker) readsArrayElement(access *soltype.IndexType) bool {
	return slices.ContainsFunc(c.unionMembers(c.reducedOperand(access.Index)), isNumericKey) &&
		c.mayBeArray(access.Target)
}

// mayBeArray reports whether t is an array, a union with an array member, or an intersection
// with one, looking through borrows and aliases.
func (c *checker) mayBeArray(t soltype.Type) bool {
	switch t := c.memberCarrier(peelBorrows(c.reducedOperand(t))).(type) {
	case *soltype.UnionType:
		return slices.ContainsFunc(t.Types, c.mayBeArray)
	case *soltype.IntersectionType:
		return slices.ContainsFunc(t.Types, c.mayBeArray)
	default:
		_, isArray := c.ctx.arrayElem(t)
		return isArray
	}
}

// reducedOperand returns the type an operand of an indexed access reduces to, as `O["items"]`
// reduces to the type of the field `items`. An operand that does not reduce is returned as it is.
func (c *checker) reducedOperand(t soltype.Type) soltype.Type {
	reduced, errs, ok := c.ctx.reduceResidual(t, newSeenPairs())
	if !ok || len(errs) > 0 {
		return t
	}
	return reduced
}

// elementReadInfo describes one index read of an element.
type elementReadInfo struct {
	// `lent` says the read yields a borrow of an element its receiver owns.
	lent bool
	// `mut` says every borrow a lent read yields is `&mut`.
	mut bool
	// mayBeAbsent says the receiver may hold no element at the key, so the read may yield an
	// `undefined` that no element holds.
	mayBeAbsent bool
}

// recordElementRead types the index read e as elementRead does and records its type and its
// elementReadInfo. A read that may find no element also yields `undefined`.
func (c *checker) recordElementRead(lvl int, e *ast.IndexExpr, elem, key, recv soltype.Type, mayBeAbsent bool) soltype.Type {
	value, lent, mut := c.elementRead(elem, key, recv, lvl)
	if mayBeAbsent {
		value = newUnion(nil, []soltype.Type{value, &soltype.UndefinedType{}})
	}
	if c.elementReads == nil {
		c.elementReads = map[*ast.IndexExpr]elementReadInfo{}
	}
	c.elementReads[e] = elementReadInfo{lent: lent, mut: mut, mayBeAbsent: mayBeAbsent}
	c.recordType(e, value)
	return value
}

// typeParamAccess reports whether access is over type parameters alone and its key is
// within the keys of its target. access must hold at least one variable, every variable
// in it must be a rigid type parameter, and `Index <: keyof Target` must hold. `T[K]` for
// `K: keyof T` passes, and `T[string]` fails.
func (c *checker) typeParamAccess(access *soltype.IndexType) bool {
	vars := typeVarsIn(access)
	if len(vars) == 0 {
		return false
	}
	for _, v := range vars {
		if v.Rigid == nil {
			return false
		}
	}
	return len(c.ctx.trialUnderProbe(access.Index, &soltype.KeyofType{Operand: access.Target})) == 0
}

// indexAccess builds the indexed access `Recv[Kt]` an index expression reads or
// writes, with the receiver's borrow peeled and both operands read through their lower
// bounds. The key's type is the one `Info` recorded for `e.Index`, so the key must already
// be inferred. `ok` is false when boundValueType cannot read either operand.
func (c *checker) indexAccess(e *ast.IndexExpr, recv soltype.Type) (*soltype.IndexType, bool) {
	// An operand typed by a type parameter, as `item[key]` is for `item: T` and `key: K`,
	// has no lower bound. It is kept as the parameter, so the access is `T[K]`.
	target, ok := c.boundValueTypeKeepingParams(recv)
	if !ok {
		return nil, false
	}
	// A pattern leaf bound through a borrow is a borrow of a variable, as `p` is in
	// `if val p = &mut arr[0]`, so the borrowed value is read through its lower bounds too.
	target, ok = c.boundValueTypeKeepingParams(peelBorrows(target))
	if !ok {
		return nil, false
	}
	key, ok := c.boundValueTypeKeepingParams(c.info.TypeOf(e.Index))
	if !ok {
		return nil, false
	}
	return &soltype.IndexType{Target: target, Index: key}, true
}

// boundValueType returns the type t holds as a value. That is t itself when t is not a
// type variable, and otherwise the join of the variable's lower bounds, each resolved
// the same way. A read of a binding is a variable bounded below by the binding's type,
// so a read of `val k = "x"` resolves to `"x"`. A widenable variable, the binding of an
// unannotated `var`, resolves to its widened join, so `var k = x` resolves to `string`.
//
// `ok` is false in three cases:
//   - A variable on the way has no lower bound, so nothing has yet flowed in to say
//     what it holds.
//   - A variable on the way is in openVars, so its lower bounds are not all it can
//     hold. An unannotated parameter is one, since `fn f(k = "a")` may be called as
//     `f("b")`.
//   - The bounds cycle back to a variable already being resolved.
func (c *checker) boundValueType(t soltype.Type) (soltype.Type, bool) {
	return c.boundValueTypeOnPath(t, set.NewSet[*soltype.TypeVarType](), false)
}

// boundValueTypeKeepingParams is boundValueType except that a rigid type parameter on the
// way resolves to itself, so a read of `item: T` resolves to `T`.
func (c *checker) boundValueTypeKeepingParams(t soltype.Type) (soltype.Type, bool) {
	return c.boundValueTypeOnPath(t, set.NewSet[*soltype.TypeVarType](), true)
}

// boundValueTypeOnPath is boundValueType with the variables being resolved on the
// current path, so a cycle among lower bounds ends rather than recursing forever. With
// keepParams set, a rigid type parameter resolves to itself.
func (c *checker) boundValueTypeOnPath(t soltype.Type, onPath set.Set[*soltype.TypeVarType], keepParams bool) (soltype.Type, bool) {
	v, ok := t.(*soltype.TypeVarType)
	if !ok {
		return t, true
	}
	if keepParams && v.Rigid != nil {
		return v, true
	}
	if onPath.Contains(v) || (c.openVars != nil && c.openVars.Contains(v)) {
		return nil, false
	}
	onPath.Add(v)
	defer onPath.Remove(v)
	members := make([]soltype.Type, 0, len(v.LowerBounds))
	for _, lb := range v.LowerBounds {
		if lb == soltype.Type(v) {
			continue
		}
		m, ok := c.boundValueTypeOnPath(lb, onPath, keepParams)
		if !ok {
			return nil, false
		}
		members = append(members, m)
	}
	var joined soltype.Type
	switch len(members) {
	case 0:
		return nil, false
	case 1:
		joined = members[0]
	default:
		joined = newUnion(nil, members)
	}
	// An unannotated `var` initialized through another binding keeps the literal in its
	// lower bounds, though a reassignment may store any value of that literal's primitive.
	// Widening matches the type coalescing displays, so `val x = "a"; var k = x` reads
	// as `string` here rather than `"a"`.
	return widenVar(v, soltype.Positive, joined), true
}

// reduceOverLowerBounds returns the indexed access t reduced with each inference variable
// among its operands replaced by boundValueTypeKeepingParams's reading of it. It returns
// false when t is not an indexed access at its top level, when one of those variables
// cannot be read, or when the reduction stays residual or reports an error.
func (c *checker) reduceOverLowerBounds(t soltype.Type) (soltype.Type, bool) {
	if _, ok := t.(*soltype.IndexType); !ok {
		return nil, false
	}
	sub := &lowerBoundSubst{c: c}
	substituted := t.Accept(sub, soltype.Positive)
	if sub.unread {
		return nil, false
	}
	reduced, errs, ok := c.ctx.reduceResidual(substituted, newSeenPairs())
	if !ok || len(errs) > 0 {
		return nil, false
	}
	return reduced, true
}

// lowerBoundSubst replaces each inference variable it reaches with
// boundValueTypeKeepingParams's reading of it. unread records whether one of them could
// not be read, in which case that variable is left in place.
type lowerBoundSubst struct {
	c      *checker
	unread bool
}

func (s *lowerBoundSubst) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	v, ok := t.(*soltype.TypeVarType)
	if !ok {
		return soltype.EnterResult{}
	}
	bound, ok := s.c.boundValueTypeKeepingParams(v)
	if !ok {
		s.unread = true
		return soltype.EnterResult{SkipChildren: true}
	}
	return soltype.EnterResult{Type: bound, SkipChildren: true}
}

func (s *lowerBoundSubst) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// markOpenVar adds t to openVars when t is a type variable, and does nothing otherwise.
func (c *checker) markOpenVar(t soltype.Type) {
	v, ok := t.(*soltype.TypeVarType)
	if !ok {
		return
	}
	if c.openVars == nil {
		c.openVars = set.NewSet[*soltype.TypeVarType]()
	}
	c.openVars.Add(v)
}

// resolveNamespaceMember looks name up in ns directly and non-lexically — a
// namespace member resolution reads the namespace's OWN maps, never walking a
// parent scope (unlike Scope.GetValue/GetType/GetNamespace). A nested namespace is
// returned as a namespace so a longer chain keeps walking; a value member is
// instantiated and recorded against node. A name ns does not hold is read off
// ns.AsValue when that is set, and is otherwise an UnknownNamespaceMemberError.
// node is the member/index expression, for blame and the Info record. provNode is
// the `.prop` identifier or the index key, which a read off ns.AsValue records its
// provenance against. valuePlace is the pathResult.place the namespace resolved with,
// naming the binding of ns.AsValue, or nil when it names none.
func (c *checker) resolveNamespaceMember(lvl int, node ast.Expr, provNode ast.Node, ns *Namespace, valuePlace *ownedPlace, name string) pathResult {
	if nested, ok := ns.Nested[name]; ok {
		return pathResult{ns: nested}
	}
	if b, ok := ns.Values[name]; ok && len(b.Schemes) > 0 {
		t := c.bindingValue(lvl, b)
		c.recordType(node, t)
		c.recordNamespaceMember(node, b)
		return pathResult{value: t}
	}
	if ns.AsValue != nil && len(ns.AsValue.Schemes) > 0 {
		recv := c.bindingValue(lvl, *ns.AsValue)
		// The value is read through its own binding, so a `val mut` value lends the
		// mutable access a `&mut self` member needs, as `performance.now()` does.
		place := asValuePlace(valuePlace, recv)
		r := c.valueProp(lvl, node, provNode, name, recv, place)
		r.place = fieldPlace(place, r.value)
		c.noteMutPlace(node, r.place)
		return r
	}
	c.report(&UnknownNamespaceMemberError{Node: node, NS: ns, Name: name})
	return pathResult{err: true}
}

// constStringKey reads a statically-constant string index key. Only a string
// literal qualifies — Foo["bar"]; a numeric, identifier, or otherwise dynamic key
// returns false so the caller can reject it.
//
// A string spelling a unique symbol's reserved member name, such as `"@@#0"`, returns
// false, the same rule keyMemberName applies to its type. `o["@@#0"]` therefore never
// reads a member keyed off a unique symbol.
func constStringKey(e ast.Expr) (string, bool) {
	if lit, ok := e.(*ast.LiteralExpr); ok {
		if s, ok := lit.Lit.(*ast.StrLit); ok {
			if _, reserved := soltype.UniqueSymbolOfMemberName(s.Value); reserved {
				return "", false
			}
			return s.Value, true
		}
	}
	return "", false
}

// objKeyName reads the static field name of an object-literal key. Object field
// names are strings, so an identifier label, a string-literal key, or a numeric
// key all map to a field. A numeric key is coerced to its string form the way
// JavaScript does, so {0: v} names the field "0".
//
// A computed key naming a well-known symbol, `[Symbol.iterator]`, reads as the
// reserved member name that symbol is stored under. See internal/soltype/symbol_key.go
// for the spelling and what it stands in for.
//
// A string key spelling a reserved name is declined rather than stored, since two keys
// resolving to one member would let `{"@@iterator": f}` answer an iterator lookup and
// render as `[Symbol.iterator]`. That holds for a unique symbol's reserved name, such as
// `"@@#0"`, as well. Nothing else claims the spellings, so declining them costs no
// program a member it could otherwise declare. A key naming a member under a
// computed expression is not supported, and returns false so the caller can raise a
// structured error.
func objKeyName(k ast.ObjKey) (string, bool) {
	switch k := k.(type) {
	case *ast.IdentExpr:
		return k.Name, true
	case *ast.StrLit:
		if soltype.IsSymbolMemberName(k.Value) {
			return "", false
		}
		return k.Value, true
	case *ast.NumLit:
		return strconv.FormatFloat(k.Value, 'f', -1, 64), true
	case *ast.ComputedKey:
		return wellKnownSymbolMember(k.Expr)
	default:
		return "", false
	}
}

// wellKnownSymbolMember reads the reserved member name a computed key stands for when
// the key is a well-known symbol written as `Symbol.<name>`, and false otherwise.
//
// The match is on the written form rather than on what `Symbol` resolves to. A module
// that binds its own `Symbol` therefore has its `[Symbol.iterator]` read as the
// well-known one, which is the closed-set assumption soltype's symbol_key.go records.
// Resolving the receiver needs the value scope, which a type annotation's member walk
// does not have in reach.
func wellKnownSymbolMember(key ast.Expr) (string, bool) {
	member, ok := symbolMemberKey(key)
	if !ok {
		return "", false
	}
	return soltype.SymbolMemberName(member.Prop.Name)
}

// isSymbolMemberKey reports whether `key` is written `Symbol.<name>`, whether or not the
// name is a well-known symbol. A computed key of that form outside the closed set names
// a symbol soltype has no member name for, so a caller reports it rather than inferring
// the key as an ordinary expression.
func isSymbolMemberKey(key ast.Expr) bool {
	_, ok := symbolMemberKey(key)
	return ok
}

// symbolMemberKey returns `key` as a member access when it is written `Symbol.<name>`.
func symbolMemberKey(key ast.Expr) (*ast.MemberExpr, bool) {
	member, isMember := key.(*ast.MemberExpr)
	if !isMember || member.OptChain || member.Prop == nil {
		return nil, false
	}
	receiver, isIdent := member.Object.(*ast.IdentExpr)
	if !isIdent || receiver.Name != "Symbol" {
		return nil, false
	}
	return member, true
}

// identPatName reads the name of an IdentPat. M2 binds IdentPat-only patterns
// (mirroring M1's IdentPat-only FuncParam); the comma-ok form lets callers raise
// a structured error for the destructuring patterns deferred to M4.
func identPatName(pat ast.Pat) (string, bool) {
	if ip, ok := pat.(*ast.IdentPat); ok {
		return ip.Name, true
	}
	return "", false
}

// inferAwait types `await e`. The argument is constrained `<: Promise<U>` for a
// fresh U, and U is the await's value type — exactly the rule M3's milestone
// pins ("`await e` requires `e <: Promise<U>` for some `U` and produces `U`",
// 01-milestones.md §M3). No auto-flatten: U may itself be a Promise, so
// `await Promise<Promise<T>>` yields `Promise<T>` (Awaited<T> is M9). An await is
// also an exceptional exit: the requirement's rejection slot is the enclosing body's
// throws sink, so what the promise rejects with reaches that body's rejection. `await`
// outside an `async` function is rejected by the WALK (this function), not the
// type rule — the argument is still walked so its own errors surface, and the
// await contributes a `never` placeholder so a downstream consumer doesn't see a
// stray inference variable that would never be solved.
func (c *checker) inferAwait(scope *Scope, lvl int, e *ast.AwaitExpr) soltype.Type {
	if c.fn == nil || !c.fn.async {
		c.inferExpr(scope, lvl, e.Arg) // surface argument-side errors anyway
		// When the await sits in a (non-async) function, point Related() at that
		// function — it is the one to mark `async`. At module top-level there is no
		// enclosing function, so EnclosingFn stays nil and Related() is empty.
		var enclosing ast.Node
		if c.fn != nil {
			enclosing = c.fn.node
		}
		// report returns the ErrorType recovery placeholder (PR8), so the rejected
		// await never cascades a downstream `<unknown> <: T` on top of this error.
		t := c.report(&AwaitOutsideAsyncError{Await: e, EnclosingFn: enclosing})
		c.recordType(e, t)
		return t
	}
	arg := c.inferExpr(scope, lvl, e.Arg)
	res := c.freshAt(lvl)
	c.recordProv(res, e, AwaitResult)
	// Synthesize the Promise<U> requirement at this call site. It isn't given its
	// own provenance — the operand the user sees blame on is the awaited expression
	// (`e.Arg`), already recorded by inferExpr; the synthesized Promise wrapper is
	// internal scaffolding for the constraint, not a user-authored type.
	//
	// The requirement's Err slot is this body's throws sink, so constrain's covariant
	// rejection rule records what the awaited promise rejects with into it. A
	// non-rejecting promise carries `never` and records nothing. No raised flag is
	// tracked here: it feeds the unused-clause warning, which measures a `throws`
	// clause, and the async body an await sits in cannot have one.
	//
	// PR8: a failed argument is the ErrorType recovery placeholder, which absorbs in
	// constrain, so `<unknown> <: Promise<U>` no longer cascades a spurious second
	// diagnostic — res then stays unbound and coalesces to `never`, the right
	// recovery for awaiting something broken. The M2-era isRecoveryPlaceholder guard
	// this site used is gone.
	rejects := c.freshThrowsSink(lvl)
	c.constrain(e, arg, c.ctx.promiseOf(res, rejects))
	c.raiseInto(lvl, e, describeSite("awaiting", "this `await`", e.Arg), rejects)
	c.recordType(e, res)
	return res
}

// inferThrow types `throw e`. The thrown type is constrained into the enclosing body's
// throws sink, the way a `return` reaches the return type. It is `never`, so a `throw`
// sits where a value is expected: `return if ok { v } else { throw Error("no value") }`.
func (c *checker) inferThrow(scope *Scope, lvl int, e *ast.ThrowExpr) soltype.Type {
	arg := c.inferExpr(scope, lvl, e.Arg)
	// The operand is the `site`, so a thrown value that does not fit the sink is reported on
	// that value. A literal carries its own source span, but the type of a call such as
	// `Error("x")` does not. Its error takes the span of the `site` passed here, and passing
	// the whole `throw` would underline the keyword too.
	c.raiseInto(lvl, e.Arg, "this `throw`", arg)
	c.markRaised()
	// Recorded but given no provenance: every `&NeverType{}` shares one address, and Prov
	// is pointer-keyed, so a second throw would trip recordProv's guard. Info is node-keyed.
	t := &soltype.NeverType{}
	c.recordType(e, t)
	return t
}

// inferYield types `yield e` and `yield from g`. A yield outside a generator body is a
// WALK rejection symmetric to AwaitOutsideAsyncError: the operand is still walked so its
// own errors surface, and the enclosing function is related as the one to mark `gen`. A
// closure opens its own funcCtx with `gen` clear, so a `yield` inside one is rejected
// even within a generator, matching JavaScript.
//
// `yield e` constrains its operand into the yield sink and evaluates to the `Next` type,
// the value a caller sends back in through `next(v)`. A bare `yield` yields `undefined`.
//
// `yield from g` forwards the delegate's yields into the sink and evaluates to the
// delegate's return type, what the delegating generator sees once it is exhausted.
func (c *checker) inferYield(scope *Scope, lvl int, e *ast.YieldExpr) soltype.Type {
	if c.fn == nil || !c.fn.gen {
		if e.Value != nil {
			c.inferExpr(scope, lvl, e.Value) // surface operand-side errors anyway
		}
		// When the yield sits in a non-generator function, point Related() at that
		// function — it is the one to mark `gen`. At module top-level there is no
		// enclosing function, so EnclosingFn stays nil and Related() is empty.
		var enclosing ast.Node
		if c.fn != nil {
			enclosing = c.fn.node
		}
		// report returns the ErrorType recovery placeholder, so the rejected yield
		// never cascades a downstream failure on top of this error.
		t := c.report(&YieldOutsideGenError{Yield: e, EnclosingFn: enclosing})
		c.recordType(e, t)
		return t
	}
	// Recorded before the two forms split, so delegating counts as yielding: a body whose
	// only yield is a `yield from` does produce values, and its `gen` marker is used.
	c.fn.yielded = true
	if e.IsDelegate {
		// A `yield from` with no operand is a parse error the parser already reported;
		// recover with the error placeholder rather than walking nothing.
		if e.Value == nil {
			t := &soltype.ErrorType{}
			c.recordType(e, t)
			return t
		}
		arg := c.inferExpr(scope, lvl, e.Value)
		// Delegating advances the delegate, so what it raises reaches this body's sink
		// exactly as iterating it would.
		c.constrainIterationRaise(e.Value, arg, lvl)
		elem, res, delegateNext, ok := c.delegateElemType(arg)
		if !ok {
			// A delegate with no structure is the recursive case: `gen fn f() { yield from
			// f() }` reaches the delegation while f's own return is unsolved. State the
			// requirement instead of reading one, the way inferAwait constrains against
			// `Promise<U>`. Yield is covariant, so the delegate's yields land in this
			// body's sink and Ret is what the delegation produces.
			if c.delegateIsUnsolved(arg) {
				res := c.freshAt(lvl)
				req := &soltype.GeneratorType{Yield: c.fn.yields, Ret: res, Next: c.fn.yieldNext, Async: c.fn.async}
				c.constrain(e, arg, req)
				c.recordType(e, res)
				return res
			}
			// A delegate that already failed to infer is the ErrorType recovery
			// placeholder; it absorbs rather than cascading a second diagnostic, the
			// same rule inferForIn applies to a broken iterable.
			var t soltype.Type = &soltype.ErrorType{}
			if _, brokenDelegate := soltype.CarrierOf(arg).(*soltype.ErrorType); !brokenDelegate {
				t = c.report(&NotIterableError{Iterable: e.Value, Type: arg, Await: false})
			}
			c.recordType(e, t)
			return t
		}
		c.constrain(e, elem, c.fn.yields)
		// Delegating forwards whatever a caller sends into the delegate, so this body
		// can only accept what the delegate accepts. A declared Next is checked against
		// the delegate's here, at the delegation. An inferred one collects the
		// delegate's instead, and inferFunc meets everything collected to get a Next
		// narrow enough for every delegate.
		if delegateNext != nil {
			if c.fn.nextDeclared {
				c.constrain(e, c.fn.yieldNext, delegateNext)
			} else {
				c.fn.delegateNexts = append(c.fn.delegateNexts, delegateNext)
			}
		}
		c.recordType(e, res)
		return res
	}
	var val soltype.Type = &soltype.UndefinedType{}
	if e.Value != nil {
		val = c.inferExpr(scope, lvl, e.Value)
	}
	c.constrain(e, val, c.fn.yields)
	// Recorded but given no provenance: the Next type is one shared value seeded on the
	// funcCtx, and Prov is pointer-keyed, so a second yield would trip recordProv's
	// guard. Info is node-keyed.
	t := c.fn.yieldNext
	c.recordType(e, t)
	return t
}

// delegateIsUnsolved reports whether a `yield from` delegate is an inference variable
// the solve has not shaped, so the delegation must state its requirement rather than
// read one. A failed delegate is the ErrorType placeholder, not a variable, so it is
// excluded and keeps absorbing.
func (c *checker) delegateIsUnsolved(t soltype.Type) bool {
	return carrierIsVar(t)
}

// delegateElemType resolves what a `yield from` delegate hands back:
//
//   - the element type its iteration yields
//   - the value the delegation evaluates to once the delegate is exhausted
//   - the delegate's Next slot, what it accepts from a sent value
//
// A generator forwards its Yield, Ret, and Next slots, and an async one is a legal
// delegate only from an async generator body. Any other operand goes through
// syncElemType, where a tuple carries no return value and so finishes with `undefined`,
// and no Next slot at all, reported as a nil third result.
//
// A union resolves each branch the same way. Yield and Ret are covariant, so those
// results union. Next is contravariant and the delegation forwards into whichever
// branch is live, so the Next results meet instead. Branches with no Next slot put no
// requirement on the delegator and drop out of that meet.
func (c *checker) delegateElemType(t soltype.Type) (soltype.Type, soltype.Type, soltype.Type, bool) {
	carrier := groundedCarrier(t)
	if u, isUnion := carrier.(*soltype.UnionType); isUnion {
		// syncElemType walks a union too, but reports only element types. Recursing here
		// keeps each branch's Ret slot and lets an async branch through under the same
		// async-body rule a lone async delegate gets. A union is a legal delegate only
		// when every branch is. Inexactness carries to both results, since the unlisted
		// branches yield and return something unknown.
		elems := make([]soltype.Type, 0, len(u.Types))
		rets := make([]soltype.Type, 0, len(u.Types))
		nexts := make([]soltype.Type, 0, len(u.Types))
		for _, branch := range u.Types {
			elem, ret, next, ok := c.delegateElemType(branch)
			if !ok {
				return nil, nil, nil, false
			}
			elems = append(elems, elem)
			rets = append(rets, ret)
			if next != nil {
				nexts = append(nexts, next)
			}
		}
		return newUnion(c.ctx, elems), newUnion(c.ctx, rets), c.meetNexts(nexts), true
	}
	if g, isGen := carrier.(*soltype.GeneratorType); isGen {
		if g.Async && (c.fn == nil || !c.fn.async) {
			return nil, nil, nil, false
		}
		return g.Yield, g.Ret, g.Next, true
	}
	// A tuple has no slots to forward, so it finishes with `undefined` and puts no Next
	// requirement on the delegator.
	if _, isTuple := carrier.(*soltype.TupleType); isTuple {
		elem, ok := c.syncElemType(t)
		if !ok {
			return nil, nil, nil, false
		}
		return elem, &soltype.UndefinedType{}, nil, true
	}
	// Everything else states its slots in the iterator its protocol member hands back,
	// `Iterator<T, TReturn, TNext>`. A declaration writing fewer arguments states fewer
	// slots, and the missing ones fall back to what a tuple gives.
	//
	// An async body delegates to an async iterable, so it reads `[Symbol.asyncIterator]`
	// and falls back to the sync member, matching the GeneratorType arm above where an
	// async delegate is legal only from an async body while a sync one is legal from
	// either. A sync body reads the sync member alone.
	typeArgs, viaProtocol := c.delegateSlots(t)
	if !viaProtocol {
		return nil, nil, nil, false
	}
	var ret soltype.Type = &soltype.UndefinedType{}
	if len(typeArgs) > 1 {
		ret = typeArgs[1]
	}
	var next soltype.Type
	if len(typeArgs) > 2 {
		next = typeArgs[2]
	}
	return typeArgs[0], ret, next, true
}

// delegateSlots reads the slots a `yield from` operand states, through the async protocol
// first when the delegating body is async and through the sync one otherwise.
func (c *checker) delegateSlots(t soltype.Type) ([]soltype.Type, bool) {
	if c.fn != nil && c.fn.async {
		if typeArgs, found := c.protocolIterator(t, true); found {
			return typeArgs, true
		}
	}
	return c.protocolIterator(t, false)
}

// meetNexts combines the Next slots a generator must satisfy at once into the single
// type its own Next slot carries. An empty list gives nil, which callers read as "no
// requirement" and answer with their own default.
func (c *checker) meetNexts(nexts []soltype.Type) soltype.Type {
	switch len(nexts) {
	case 0:
		return nil
	case 1:
		return nexts[0]
	default:
		return newIntersection(c.ctx, nexts)
	}
}

// inferDo types `do { … }` as the value its block completes with, in a scope of its
// own. A block that ends in a declaration or a value-free statement is `undefined`,
// and a block that always leaves before its tail is `never`. A `return` inside the
// block is a return point of the enclosing function, the way it is inside an `if`
// branch.
func (c *checker) inferDo(scope *Scope, lvl int, e *ast.DoExpr) soltype.Type {
	t, diverges := c.inferBlock(scope.Child(), lvl, &e.Body)
	if diverges {
		t = &soltype.NeverType{}
	}
	c.recordType(e, t)
	return t
}

// inferIfElse types `if cond { cons } else { alt }`. The condition is
// constrained `<: boolean`; each branch is typed (an empty / missing else
// contributes `undefined`); the result is a fresh join var with each NON-DIVERGING
// branch as a lower bound, so the result coalesces to the union of the branches
// that can actually produce a value.
//
// Diverging branches contribute `never`. A branch that always exits before its tail,
// through a trailing `return` or `throw`, can never be the path that yields the if's
// value, so it drops out of the branch union rather than leaking its operand.
// `val x = if c { return 1 } else { "y" }` is `"y"`, not `1 | "y"`, and when both
// branches diverge the if's value coalesces to `never`. blockDiverges decides which
// branches those are.
//
// Block return-point interaction: any ReturnStmt inside either branch is still
// collected on the enclosing function's funcCtx by inferStmt — independent of the
// if's value contribution — so `fn f(c) { val x = if c { return X } else { Y } }`
// flows X into the function's return type (via joinReturnPoints) AND Y into the
// if's value, which binds x. The two roles are orthogonal: X is a return point,
// but not part of the if-EXPRESSION's value.
func (c *checker) inferIfElse(scope *Scope, lvl int, e *ast.IfElseExpr) soltype.Type {
	cond := c.inferExpr(scope, lvl, e.Cond)
	// The synthesized `boolean` requirement is intentionally NOT recorded in Prov
	// (so a `string <: boolean` failure has no "expected boolean here" related
	// span): it is a language rule, not a user-authored annotation, so there is no
	// source node to anchor it to — recording it against e.Cond would only make
	// Related() echo Span(). This matches inferAwait's synthesized Promise and
	// inferMember's synthesized record requirement, both deliberately unrecorded.
	//
	// PR8: a failed condition is the ErrorType recovery placeholder, which absorbs
	// in constrain, so `<unknown> <: boolean` no longer cascades a spurious second
	// diagnostic — the M2-era isRecoveryPlaceholder guard this site used is gone.
	c.constrain(e.Cond, cond, &soltype.PrimType{Prim: soltype.BoolPrim})
	consT, consDiverges := c.inferBlock(scope.Child(), lvl, &e.Cons)
	var altT soltype.Type = &soltype.UndefinedType{}
	altDiverges := false
	if e.Alt != nil {
		altT, altDiverges = c.inferBlockOrExpr(scope, lvl, e.Alt)
	}
	res := c.freshAt(lvl)
	c.recordProv(res, e, IfElseBranch)
	// A diverging branch contributes `never` to the value — i.e. nothing to the
	// branch union — so skip its lower-bound constraint. inferBlock still walked it
	// above (reporting branch-local errors and collecting its `return` as a function
	// return point); only its block-tail VALUE is dropped here. When both branches
	// diverge, res keeps no lower bounds and coalesces to `never`.
	var branches []soltype.Type
	if !consDiverges {
		c.constrain(e, consT, res)
		branches = append(branches, consT)
	}
	if !altDiverges {
		c.constrain(e, altT, res)
		branches = append(branches, altT)
	}
	c.checkUniformOwnership(e, branches)
	c.recordType(e, res)
	return res
}

// inferIfVal types `if val pat = target { cons }` with an optional `else { alt }` off the
// UCS normalized form. The target is inferred once, then ucs.DesugarIfVal and
// ucs.Normalize lower the form into a split over that one value and condWalk types the
// result.
//
// The pattern binds only when the target holds a value. A `null` or `undefined` target
// takes the alternate whatever the pattern is, so `if val v = o` over a `string | null`
// binds `v` as `string`.
//
// The pattern's names are bound ONLY in the consequent, at the narrowed member type. The
// alternate is the split's fallthrough, which the walk types in the scope the form
// started in, so it reads the scrutinee at its full type and never sees those names. Each
// non-diverging half constrains into one fresh branch-join var, exactly as inferIfElse
// joins its two branches.
func (c *checker) inferIfVal(scope *Scope, lvl int, e *ast.IfValExpr) soltype.Type {
	// The pattern takes its parts from the target on entry to the consequent, once the
	// pattern's bindings are typed.
	siteRef, hasSiteRef := c.eventStmtRef()
	if ref, ok := c.branchEntryRef(e.Target, 0, siteRef, hasSiteRef); ok {
		defer c.emitPatternFlows(e.Pattern, e.Target, ref)
	}
	scrutinee := c.inferExpr(scope, lvl, e.Target)
	res := c.freshAt(lvl)
	c.recordProv(res, e, IfValBranch)
	// The UCS IR names no step for a rest before the last element, so the walk below binds
	// nothing under one and cannot report it.
	c.reportInteriorRests(e.Pattern)
	core := ucs.DesugarIfVal(e)
	// The binder is seeded with the type inferred above, so the walk never re-infers the
	// target and a side-effecting one such as `if val x = f() { … }` runs its call once.
	target := scrutinee
	// Codegen guards the consequent with `!= null` and `!= undefined` checks on the target,
	// so no nullish member reaches a pattern that could not have matched one anyway. A
	// pattern that can match one keeps it, since its test constrains the nullish member
	// into the target. `if val null = o` over a `number | null` would otherwise check
	// `null <: number`.
	if !patternMatchesNullish(e.Pattern) {
		if narrowed, ok := withoutNullish(scrutinee); ok {
			target = narrowed
		}
	}
	binder := c.newPathBinder(lvl, e, core.Scrutinee, target)
	w := c.walkCond(scope, lvl, e, core, binder, res)
	// The two halves join into one value, so they have to agree on ownership, exactly as
	// inferIfElse's do. A diverging half produces no value and is left out of the check.
	c.checkUniformOwnership(e, w.bodies)
	c.recordType(e, res)
	return res
}

// patternMatchesNullish reports whether p, as the whole pattern of a refutable form, can
// match `null` or `undefined`. A `null` or `undefined` literal can, and so can an
// identifier whose annotation might admit one, as `v: null` does.
func patternMatchesNullish(p ast.Pat) bool {
	switch p := p.(type) {
	case *ast.LitPat:
		_, _, isAtom := atomLitOf(p.Lit)
		return isAtom
	case *ast.IdentPat:
		return p.TypeAnn != nil
	default:
		return false
	}
}

// withoutNullish returns t with its `null` and `undefined` members removed, reading an
// inference variable through its solved shape. It returns false when t has no nullish
// member, when nothing else remains, and for a borrow of a whole union, whose members it
// does not reach.
func withoutNullish(t soltype.Type) (soltype.Type, bool) {
	if _, isRef := t.(*soltype.RefType); isRef {
		return nil, false
	}
	shape := t
	if carrierIsVar(t) {
		shape = groundedCarrier(t)
	}
	return narrowUnionMembers(shape, func(member soltype.Type) bool {
		return !isNullishAtom(member)
	})
}

// isNullishAtom reports whether t is `null` or `undefined`, looking through a borrow.
func isNullishAtom(t soltype.Type) bool {
	switch soltype.CarrierOf(t).(type) {
	case *soltype.NullType, *soltype.UndefinedType:
		return true
	default:
		return false
	}
}

// bindRefutable binds a refutable pattern's names against a scrutinee, returning the type
// it bound at. The typing walk calls it for a leaf under an annotation test. It holds the
// parts of a refutable binding the IR does not model: the narrowing rule, the leaf's
// VarID, and the caller's own scope.
//
// ann is the narrowing annotation the surface wrote. A `match` arm and an `if val` write it
// on the pattern, and a `val … else` on the declaration. The IR carries it on the branch's
// test and passes it here, so no caller has to know which node holds it. A bare identifier
// binds at the type the annotation names, through bindNarrowedIdent.
//
// Any other pattern destructures through the shared structural path. Normalization mints
// no annotation test over such a pattern, so that arm recovers from a lowering that pairs
// one with a pattern anyway.
func (c *checker) bindRefutable(
	scope *Scope, lvl int, pat ast.Pat, ann ast.TypeAnn, scrutinee soltype.Type,
) soltype.Type {
	if ip, ok := pat.(*ast.IdentPat); ok && ann != nil {
		return c.bindNarrowedIdent(scope, lvl, ip, ann, scrutinee)
	}
	c.bindPattern(scope, lvl, pat, scrutinee, nil)
	return scrutinee
}

// bindNarrowedIdent binds a single identifier at the type its narrowing annotation `ann`
// names, and returns it. It is the shared core of the refutable identifier-narrowing path.
// All three refutable forms pass the annotation in directly, a `match` arm and an `if val`
// from the pattern and a `val … else` from the decl, so the annotation never moves between
// AST nodes.
//
// The annotation does two jobs and they have different answers. It tests the value, which is
// what decides whether the branch runs, and it declares the binding's type, which is the
// annotation itself. `x: number => x` over a `1 | 2` runs for both members and binds `x` at
// `number`, so an arm returning `x` contributes `number`. That matches the ordinary
// declaration rule, where `val x: number = 5` types `x` as `number` rather than as `5`.
// admitsPartOf answers only the first job, so it gates the constraint below and never the
// type the name takes.
func (c *checker) bindNarrowedIdent(scope *Scope, lvl int, ip *ast.IdentPat, ann ast.TypeAnn, scrutinee soltype.Type) soltype.Type {
	narrowed := c.narrowToAnn(scope, lvl, ip, ann, scrutinee)
	binding := ValueBinding{
		Schemes: []TypeScheme{monoScheme(narrowed)},
		Sources: []provenance.Provenance{&ast.NodeProvenance{Node: ip}},
		Mut:     ip.Mutable,
	}
	// Carry the rename-assigned VarID onto the binding so a later closure capture or
	// alias-set check resolves this name, matching the ordinary body-level decl path.
	if id := c.varIDs.Of(ip); id > 0 {
		binding.VarID = int(id)
	}
	scope.defineValue(ip.Name, binding)
	c.recordType(ip, narrowed)
	return narrowed
}

// narrowToAnn returns the type a value of scrutinee has once it passed the narrowing
// annotation ann, which is the annotation's own type. It reports through node when ann admits
// nothing scrutinee holds, since such a test can never pass. An unsupported annotation is
// reported once and yields scrutinee unchanged.
func (c *checker) narrowToAnn(scope *Scope, lvl int, node ast.Node, ann ast.TypeAnn, scrutinee soltype.Type) soltype.Type {
	narrowed, resolved := c.resolveTypeAnn(scope, ann, lvl)
	switch {
	case !resolved:
		// The annotation was unsupported and already reported. Bind the name to the
		// whole scrutinee so the body still type-checks against a real type rather
		// than cascading a second error off a `never` placeholder.
		narrowed = scrutinee
	case c.admitsPartOf(scrutinee, narrowed),
		// A pattern over a borrow reads the borrowed values, so a borrow annotation such as
		// `r2: &mut {x: number}` over `&mut {x: number} | &mut {x: string}` is tested
		// against the values it borrows. The binding mode carries the borrow itself.
		isBorrowType(narrowed) && c.admitsPartOf(scrutinee, soltype.CarrierOf(narrowed)):
		// Some value of the scrutinee fits the annotation, so the test can pass and nothing
		// needs constraining. The name keeps the annotated type set below, which is what the
		// test proved about every value reaching the body.
	default:
		// The annotation admits nothing the scrutinee holds. It may still name something
		// narrower than a member, the `1` of `if val x: 1 = u` over a `number | string`, so
		// the union-super exists rule decides. A `number` over a `string` fails it and is
		// reported here.
		c.constrain(node, narrowed, scrutinee)
	}
	return narrowed
}

// admitsPartOf reports whether some value of the scrutinee fits the annotation, so the
// branch's test can pass and the binding it introduces is reachable.
//
// A union is answered member by member, since a value of the union is a value of one member.
// `x: number` over a `1 | 2 | string` finds `1`, so the arm can run. A union reached through
// a transparent alias is expanded first, the same unfold constrain performs, so
// `type U = 1 | 2 | string` answers the way the union written inline does.
//
// Two shapes answer false and take the caller's fallback. An annotation naming something
// narrower than every member fits none of them, which is the `1` of `x: 1` over a
// `number | string`, and the union-super exists rule accepts it instead. An unsolved
// scrutinee has no members to test at all, and trialling one would record a bound the probe
// then rolls back.
func (c *checker) admitsPartOf(scrutinee, ann soltype.Type) bool {
	if carrierIsVar(scrutinee) {
		return false
	}
	inner := c.expandAliasChain(soltype.CarrierOf(scrutinee))
	u, isUnion := inner.(*soltype.UnionType)
	if !isUnion {
		return c.typeAdmits(ann, inner)
	}
	// An inexact union's open tail holds values no listed member describes, so finding no
	// member proves nothing about the tail. That is why a false answer only sends the caller
	// to the union-super exists rule, which accepts through the tail, rather than reporting.
	for _, member := range u.Types {
		if c.typeAdmits(ann, member) {
			return true
		}
	}
	return false
}

// typeAdmits reports whether every value of t fits ann, which is the question the runtime
// test of a narrowing annotation answers. The trial runs under its own probe and returns its
// failures rather than reporting them, so a false answer leaves nothing behind.
func (c *checker) typeAdmits(ann, t soltype.Type) bool {
	return !hasHardError(c.ctx.trialUnderProbe(t, ann))
}

// inferValElse types a `val pat = init else { … }` binding off the UCS normalized form.
// The initializer is inferred once, then ucs.DesugarValElse and ucs.Normalize lower the
// declaration into a split whose one branch is the success path and whose fallthrough is
// the `else`, and condWalk types the result.
//
// The success path ends in the binding-escape leaf, which carries no body because the rest
// of the block is its continuation. Its leaves are installed in the block's scope once the
// walk is done. The `else` runs precisely when the pattern bound none of them, so it is
// typed first and never sees them.
//
// A non-diverging `else` supplies the value the declaration binds when the pattern did not
// match. An annotation pins the binding's type, so that value has to fit it. Otherwise
// joinFallbackLeaves takes the value apart with the same pattern and joins each leaf.
func (c *checker) inferValElse(scope *Scope, lvl int, d *ast.VarDecl) {
	// The pattern takes its parts from the initializer where the matched path reaches the
	// rest of the block, once the pattern's bindings are typed. The CFG builder adds the
	// edge to the `else` block first and the edge to that join block second.
	siteRef, hasSiteRef := c.eventStmtRef()
	defer func() {
		if ref, ok := c.branchEntryRef(d.Init, 1, siteRef, hasSiteRef); ok {
			c.emitPatternFlows(d.Pattern, d.Init, ref)
		}
	}()
	// The UCS IR names no step for a rest before the last element, so the walk below binds
	// nothing under one and cannot report it.
	c.reportInteriorRests(d.Pattern)
	core, ok := ucs.DesugarValElse(d)
	if !ok {
		// A declaration the parser left without an initializer. There is no value to bind
		// the pattern against and no failure for the `else` to cover.
		c.reportUnsupported(d)
		return
	}
	initType := c.inferExpr(scope, lvl, d.Init)
	// A `val … else` annotation lives on the declaration. A bare identifier narrows to it
	// through the split's annotation test. A destructuring pattern cannot distribute the
	// annotation across its leaves, as in `val [a, b]: [number, string] = u else { … }`, so
	// the lowering leaves that annotation out of the IR and it is reported here.
	_, identPat := d.Pattern.(*ast.IdentPat)
	if d.TypeAnn != nil && !identPat {
		c.reportUnsupportedFeature(d.Pattern, "narrowing type annotation on a destructuring pattern")
	}

	// The binder is seeded with the type inferred above, so the walk never re-infers the
	// initializer and a side-effecting one such as `val x = f() else { … }` runs its call
	// once. It holds the initializer alone, so each split's tag test narrows it and a leaf
	// reads only the members the pattern matched.
	binder := c.newPathBinder(lvl, d, core.Scrutinee, initType)
	// A `val … else` holds no arm body, so the walk joins nothing and takes no branch-join
	// var.
	w := c.walkCond(scope, lvl, d, core, binder, nil)
	// A diverging `else` produces no fallback value, so the leaves read the narrowed
	// initializer alone.
	if elseT, produces := w.fallback(); produces {
		if w.narrowed != nil {
			// A narrowing annotation fixes the binding's type on its own, so the fallback has
			// to fit that type. Such a declaration narrows a bare identifier, so it holds no
			// leaf below the name to join at.
			c.constrain(d, elseT, w.narrowed)
		} else {
			c.joinFallbackLeaves(scope, lvl, d, w.escaped, elseT)
		}
	}
	installEscaped(scope, w.escaped)
}

// fallbackLeaf is what the `else`'s fallback supplies for one name a `val … else` binds:
// the type projected out of the fallback, and the pattern node that named the leaf.
type fallbackLeaf struct {
	ty   soltype.Type
	node ast.Node
}

// joinFallbackLeaves rebinds each leaf the success path of a `val pat = init else { … }`
// bound, to the join of that leaf with the fallback's. escaped is the innermost scope the
// success path bound into, and fallback the type the `else` produced.
//
// The join sits BELOW the projection, one var per leaf. `val {x} = p else { {x: "s"} }`
// over `p: {x: number} | {y: string}` binds `x` at `number | "s"`. Joining above it would
// leave `{y: string}` in the union the leaf reads, since no tag test admitted the fallback
// and nothing may narrow a union holding it, and `x` would pick up that member's
// `undefined`.
//
// The second walk is a projection rather than a binding, so nothing a leaf carries is
// applied twice. See bindPurpose. It still checks the fallback against the pattern, which
// is what reports the missing `x` of `val {x} = p else { {y: 1} }`.
//
// Its requirements go against a fresh var carrying the fallback rather than against the
// fallback itself. One emitted straight against the fallback is anchored to the pattern
// leaf, and the `5` of `val {x} = p else { 5 }` would then underline the `x`.
func (c *checker) joinFallbackLeaves(scope *Scope, lvl int, d *ast.VarDecl, escaped *Scope, fallback soltype.Type) {
	produced := c.freshAt(lvl)
	leaves := map[string]fallbackLeaf{}
	// The fallback doubles as the shape, since it has not flowed into `produced` yet and a
	// `...rest` leaf reads its leftover members off a shape. It is passed unpeeled, so
	// projectLeaves reads the borrow off it and each leaf of a borrowed fallback is itself a
	// borrow. Peeling here instead would hand projectLeaves an owned carrier and every leaf
	// would bind owned however the `else` was written.
	c.projectLeaves(scope.Child(), lvl, d.Pattern, produced, fallback,
		func(_ *Scope, name string, t soltype.Type, node ast.Node) {
			leaves[name] = fallbackLeaf{ty: t, node: node}
		})
	// The requirements the projection emitted are upper bounds on `produced`. Pushing the
	// fallback in only now is what checks it against them.
	//
	// A borrowed fallback is peeled first, the same way a scrutinee is. The requirements a
	// pattern emits are owned, so pushing the borrow itself in would read as a borrow escaping
	// into an owned destination. The borrow is not lost by the peel: the leaves above already
	// took it off the fallback's binding mode.
	carrier, _ := c.scrutineeBinding(lvl, fallback)
	c.constrain(d, carrier, produced)
	// Every leaf's join blames the whole declaration, so a pattern with two leaves that mix
	// ownership reports d once, at the first of them.
	mixed := false
	for s := escaped; s != nil && s != scope; s = s.parent {
		for name, binding := range s.bindings() {
			if leaf, projected := leaves[name]; projected {
				if c.joinLeaf(s, lvl, d, name, binding, leaf, !mixed) {
					mixed = true
				}
			}
		}
	}
}

// joinLeaf folds what the fallback supplies for one name into what the success path bound
// it to. binding is that success-path binding and leaf the fallback's projection. scope is
// where the name was bound, which is where a rebind lands. Every constraint is anchored to
// d, the whole declaration. It returns whether the two halves mix ownership, and reports
// that only when reportMixed is set.
//
// A leaf whose type is already settled takes no join, and the fallback flows into that type
// instead. leafFixedType decides which leaves those are.
//
// The two halves have to agree on ownership, so a leaf of a borrowed scrutinee joined with
// an owned fallback reports MixedOwnershipError at the declaration. Without that check the
// name binds a union of a borrow and a plain value, and the author meets the mismatch only at
// a later write through it.
//
// The join does not route through joinBorrows the way joinReturnPoints does. joinBorrows
// applies only where every input is a mutable borrow of a grounded object, and the fallback's
// leaf is always the raw variable projectLeaves lowered the field into. That walk projects
// rather than binds, so it never reaches applyBindMode and never wraps a leaf in a borrow.
// Two borrowed leaves therefore stay un-joined, as `&'c {a: number} | &'d {a: number}`.
func (c *checker) joinLeaf(
	scope *Scope, lvl int, d *ast.VarDecl, name string, binding ValueBinding, leaf fallbackLeaf, reportMixed bool,
) bool {
	matched, mono := monoTypeOf(binding)
	if !mono {
		return false
	}
	if fixed, ok := leafFixedType(matched, leaf.node); ok {
		c.constrain(d, leaf.ty, fixed)
		return false
	}
	// The success path widened a `mut` leaf as it bound it, in widenOwnedLeaf. The
	// fallback's projection never reaches that step, so it widens here. Otherwise
	// `val {mut x} = p else { {x: {a: 1}} }` would join `{a: number}` with `{a: 1}`, and a
	// write of `2` to `x.a` would fail the literal half.
	if leafMutable(leaf.node) && !isBorrowType(leaf.ty) {
		leaf.ty = c.mutableSlotOf(lvl, d, leaf.ty)
	}
	// The two sources the name binds from have to agree on ownership.
	mixed := branchesMixOwnership([]soltype.Type{matched, leaf.ty})
	if mixed && reportMixed {
		c.report(&MixedOwnershipError{Node: d})
	}
	join := c.joinBranches(d, lvl, ValElseBranch, []soltype.Type{matched, leaf.ty})
	binding.Schemes = []TypeScheme{monoScheme(join)}
	scope.defineValue(name, binding)
	// The join replaces what the binding walk recorded, the leaf projected off the
	// initializer alone, so an editor reads the type the name really binds at.
	c.recordType(leaf.node, join)
	return mixed
}

// leafFixedType returns the type a leaf's fallback has to fit when the leaf takes no join,
// and false when the leaf joins its two sources instead. matched is what the success path
// bound the leaf to, node the leaf's pattern.
//
// An annotated leaf takes no join. It already has the annotation as its type, so the fallback
// has to fit it. `val {x::number} = p else { {x: "s"} }` reports the `"s"`.
//
// An unannotated leaf of a borrowed scrutinee is neither. It names a place inside the
// initializer, where the fallback's fresh value does not live, so the two join and a write
// through the union is rejected. An annotated leaf of that same scrutinee is no borrow at
// all, since concreteLeaf drops the shape hint applyBindMode needs to wrap one.
func leafFixedType(matched soltype.Type, node ast.Node) (soltype.Type, bool) {
	if leafTypeAnn(node) != nil {
		return matched, true
	}
	return nil, false
}

// leafTypeAnn returns the type annotation a pattern leaf carries, and nil for one carrying
// none. A tuple element and an object key-value's value hang it off the identifier, an
// object shorthand off itself.
func leafTypeAnn(node ast.Node) ast.TypeAnn {
	switch n := node.(type) {
	case *ast.IdentPat:
		return n.TypeAnn
	case *ast.ObjShorthandPat:
		return n.TypeAnn
	default:
		return nil
	}
}

// monoTypeOf returns the one non-generalized type a binding holds. Every leaf a pattern
// binds is such a binding, and an overload set or a generalized scheme returns false.
func monoTypeOf(b ValueBinding) (soltype.Type, bool) {
	if len(b.Schemes) != 1 {
		return nil, false
	}
	mono, ok := b.Schemes[0].(*MonoScheme)
	if !ok {
		return nil, false
	}
	return mono.Ty, true
}

// inferMatch types a `match` expression off the UCS normalized form. The scrutinee is
// inferred once, then the arms are lowered by ucs.DesugarMatch and ucs.Normalize into
// splits over that one value, and condWalk types the result. Each split narrows the
// scrutinee by the tag its branch tests, each leaf of a matched pattern binds against
// the projection the IR names for it, and an optional `if` guard is typed as a boolean
// over those leaves. Every non-diverging arm body is constrained into one fresh
// branch-join var, exactly as inferIfElse joins its two branches. A diverging arm
// contributes `never`, so when every arm diverges the result coalesces to `never`.
//
// Exhaustiveness is checked off the same normalized form by checkCondExhaustive.
func (c *checker) inferMatch(scope *Scope, lvl int, e *ast.MatchExpr) soltype.Type {
	// Each arm's pattern takes its parts from the target on entry to the arm, once the arm's
	// bindings are typed.
	siteRef, hasSiteRef := c.eventStmtRef()
	defer func() {
		for i, arm := range e.Cases {
			if ref, ok := c.branchEntryRef(e.Target, i, siteRef, hasSiteRef); ok {
				c.emitPatternFlows(arm.Pattern, e.Target, ref)
			}
		}
	}()
	scrutinee := c.localScrutinee(lvl, e, c.inferExpr(scope, lvl, e.Target))
	// Snapshot the scrutinee before any arm binds. A literal pattern adds its literal as a
	// lower bound, which would otherwise leak a phantom member into the coalesced union read
	// after the walk. Both the coverage check and the arms below a catch-all read their union
	// structure off this. The borrow stays on the snapshot rather than being peeled the way
	// groundedCarrier peels one, since narrowArmScrutinee rewraps what it narrows and
	// checkCondExhaustive reads its own carrier.
	matchShape := scrutinee
	if carrierIsVar(scrutinee) {
		matchShape = coalesce(scrutinee, soltype.Positive)
	}
	res := c.freshAt(lvl)
	c.recordProv(res, e, MatchBranch)
	// The UCS IR names no step for a rest before the last element, so the walk below binds
	// nothing under one and cannot report it.
	for _, arm := range e.Cases {
		c.reportInteriorRests(arm.Pattern)
	}
	core := ucs.DesugarMatch(e)
	// The binder is seeded with the type inferred above, so the walk never re-infers the
	// target and a side-effecting one such as `match f() { … }` runs its call once.
	binder := c.newPathBinder(lvl, e, core.Scrutinee, scrutinee)
	w := c.walkCond(scope, lvl, e, core, binder, res)
	// An arm below an unguarded catch-all can never run, so normalization leaves it out of
	// the split and the walk never reaches it. Report each one, then type it anyway through
	// the same per-arm path a `try`'s catch clauses take, so a fault inside dead code is
	// found rather than left for whoever deletes the arm above it.
	//
	// Its value is not one the match produces, so it joins neither res nor the ownership
	// check. Both would report against a value no execution reaches, on top of the
	// diagnostic that already names the arm.
	unreachable := c.reportUnreachableArms(e.Cases, w.arms)
	c.inferMatchArms(scope, lvl, e, unreachable, matchShape, scrutinee, c.freshAt(lvl))
	c.checkUniformOwnership(e, w.bodies)
	c.checkCondExhaustive(scope, lvl, w.norm, matchShape)
	// The arms are judged against the same snapshot checkCondExhaustive reads. Covering
	// asks more of the arms above than exhaustiveness does, so an arm below an exhaustive
	// prefix can still go unreported, as the catch-all after `{x}` over a `{x?: number}` does.
	c.reportCoveredArms(scope, lvl, e, w.arms, matchShape)
	c.recordType(e, res)
	return res
}

// reportCoveredArms reports a CoveredMatchArmError for each arm of e the walk reached whose
// values the arms above it already cover. It finds the first arm whose preceding arms are
// shown by condCoverage to cover every value of `shape`, then reports that arm and every walked
// arm below it. `walked` holds the arms the walk typed. An arm it did not reach is below a
// catch-all, which reportUnreachableArms reports instead.
//
// An unguarded arm with a nested sub-pattern that tests its value is left out of every
// prefix. condCoverage reads such a sub-pattern as matching every value, so `{a: {x}}` would
// count as covering `{a: {y: string}}` and the arm naming that member would be reported.
// The arms around it still count, so `{a}` below `{a: {x}}` covers a `{a: {x?: number}}`.
func (c *checker) reportCoveredArms(scope *Scope, lvl int, e *ast.MatchExpr, walked set.Set[ucs.Spanned], shape soltype.Type) {
	for i := 1; i < len(e.Cases); i++ {
		if !walked.Contains(e.Cases[i]) {
			continue
		}
		if !c.prefixCovers(scope, lvl, e, i, shape) {
			continue
		}
		for _, arm := range e.Cases[i:] {
			if walked.Contains(arm) {
				c.report(&CoveredMatchArmError{Arm: arm})
			}
		}
		return
	}
}

// prefixCovers reports whether the first n arms of e, less each unguarded arm with a nested
// sub-pattern that tests its value, are shown by condCoverage to cover every value of `shape`.
func (c *checker) prefixCovers(scope *Scope, lvl int, e *ast.MatchExpr, n int, shape soltype.Type) bool {
	prefix := *e
	prefix.Cases = nil
	for _, arm := range e.Cases[:n] {
		if arm.Guard == nil && hasNestedTest(arm.Pattern) {
			continue
		}
		prefix.Cases = append(prefix.Cases, arm)
	}
	if len(prefix.Cases) == 0 {
		return false
	}
	_, covered := c.condCoverage(scope, lvl, ucs.Normalize(ucs.DesugarMatch(&prefix)), shape)
	return covered
}

// hasNestedTest reports whether p holds a sub-pattern below its top level that tests the
// value it matches, as the `{x}` of `{a: {x}}` or the `1` of `[1, b]` does. The field list
// of an instance pattern is its top level, so `Point{x}` holds none.
func hasNestedTest(p ast.Pat) bool {
	v := &nestedTestFinder{root: p, top: p}
	if inst, ok := p.(*ast.InstancePat); ok {
		v.top = inst.Object
	}
	p.Accept(v)
	return v.found
}

// nestedTestFinder sets `found` on reaching a sub-pattern below `top` that tests its value.
// `root` is the pattern the walk starts from, which is `top` or the instance pattern holding it.
type nestedTestFinder struct {
	ast.DefaultVisitor
	root  ast.Pat
	top   ast.Pat
	found bool
}

// EnterExpr keeps the walk out of a default value, whose patterns test nothing about the
// value the arm matches.
func (v *nestedTestFinder) EnterExpr(ast.Expr) bool { return false }

// EnterTypeAnn keeps the walk out of an annotation for the reason EnterExpr gives.
func (v *nestedTestFinder) EnterTypeAnn(ast.TypeAnn) bool { return false }

func (v *nestedTestFinder) EnterPat(p ast.Pat) bool {
	if obj, ok := p.(*ast.ObjectPat); ok {
		for _, elem := range obj.Elems {
			if sh, isShorthand := elem.(*ast.ObjShorthandPat); isShorthand && sh.TypeAnn != nil {
				v.found = true
			}
		}
	}
	if p != v.top && p != v.root {
		switch p := p.(type) {
		case *ast.ObjectPat, *ast.TuplePat, *ast.LitPat, *ast.InstancePat, *ast.ExtractorPat:
			v.found = true
		case *ast.IdentPat:
			if p.TypeAnn != nil {
				v.found = true
			}
		}
	}
	return !v.found
}

// reportUnreachableArms reports every untyped arm an unguarded catch-all above it covers,
// and returns all the untyped arms in source order so the caller can still type them.
//
// A split ends at the first arm with no tag to test, which is what keeps the arms below it
// out of the form the walk sees. The last arm the walk typed is the one they sit below,
// and the message points at it.
//
// Only a catch-all covers them. A bare `...rest` ends a split too and is already reported
// unsupported, so calling the arms below it unreachable would add advice that does not fit.
func (c *checker) reportUnreachableArms(arms []*ast.MatchCase, walked set.Set[ucs.Spanned]) []*ast.MatchCase {
	var covering *ast.MatchCase
	var unreachable []*ast.MatchCase
	for _, arm := range arms {
		if walked.Contains(arm) {
			covering = arm
			continue
		}
		unreachable = append(unreachable, arm)
		if covering != nil && covering.Guard == nil && ast.IsCatchAllPat(covering.Pattern) {
			c.report(&UnreachableMatchArmError{Arm: arm, Covering: covering})
		}
	}
	return unreachable
}

// inferMatchArms types each arm a `match` or a `catch` clause leaves unreachable,
// constrains every non-diverging body into res, and returns those bodies for the caller's
// ownership check. Each arm binds in a fresh child scope, so a name one arm binds is
// invisible to the next, and node is blamed for each body's join. shape is the coalesced
// scrutinee narrowArmScrutinee reads union members from. scrutinee is what an arm binds
// against when no narrowing applies, so a var's identity and borrow survive there. inferMatch
// and inferTryCatch each pass a snapshot and the original.
//
// The reachable arms of both forms are typed by condWalk instead, off the normalized form.
func (c *checker) inferMatchArms(
	scope *Scope, lvl int, node ast.Node, arms []*ast.MatchCase, shape, scrutinee, res soltype.Type,
) []soltype.Type {
	var bodies []soltype.Type
	for _, arm := range arms {
		armScope := scope.Child()
		armScrut := c.ctx.narrowArmScrutinee(shape, scrutinee, arm.Pattern)
		// A top-level annotation narrows the arm rather than asserting against what it binds,
		// so it goes through bindRefutable, the same helper the walk's live arms use. Binding
		// it as an ordinary pattern would assert the annotation on the whole scrutinee and
		// report `cannot constrain string <: number` for an `x: number` arm over a
		// `number | string`. That is a second diagnostic on an arm already reported dead.
		// Every other pattern form has no such annotation and destructures unchanged.
		c.bindRefutable(armScope, lvl, arm.Pattern, ucs.PatternNarrowingAnn(arm.Pattern), armScrut)
		if arm.Guard != nil {
			// A guard is an ordinary boolean condition over the arm's bindings. As in
			// inferIfElse, the synthesized boolean requirement is left out of Prov. It
			// is a language rule, not a user annotation, so there is no source node to
			// anchor a related span to.
			guard := c.inferExpr(armScope, lvl, arm.Guard)
			c.constrain(arm.Guard, guard, &soltype.PrimType{Prim: soltype.BoolPrim})
		}
		bodyT, diverges := c.inferBlockOrExpr(armScope, lvl, &arm.Body)
		if !diverges {
			c.constrain(node, bodyT, res)
			bodies = append(bodies, bodyT)
		}
	}
	return bodies
}

// inferTryCatch types `try { … } catch { pat => body, … }`. The try block is walked
// against a nested throws sink, a fresh variable installed over the enclosing body's. Every
// `throw` and every call inside the block therefore records into that variable rather than
// into the function's own clause. The catch arms match against what the variable collected,
// the way `match` arms match a scrutinee. rethrowUnhandled then sends whatever the arms
// leave over to the enclosing sink.
//
// The form's value is the join of the try block's tail value and each non-diverging arm
// body, the same branch-join inferMatch builds from its arms.
func (c *checker) inferTryCatch(scope *Scope, lvl int, e *ast.TryCatchExpr) soltype.Type {
	// A `try` with no arms catches nothing, so it is rejected and the block recovers as if
	// written on its own. Its throws reach the enclosing clause unchanged, which keeps the
	// fault to one diagnostic. An omitted `catch` and a written `catch { }` both land here.
	if len(e.Catch) == 0 {
		c.report(&MissingCatchArmError{Try: e})
		t, _ := c.inferBlock(scope.Child(), lvl, &e.Try)
		c.recordType(e, t)
		return t
	}

	res := c.freshAt(lvl)
	c.recordProv(res, e, TryCatchBranch)

	// The enclosing sink is read before the nested one is installed, so the rethrow below
	// reaches the clause of the function this `try` sits in.
	enclosing := c.throwsSink(lvl)
	collected := c.freshThrowsSink(lvl)
	c.recordProv(collected, e, CaughtThrows)

	// branches collects every value the form can produce, so the ownership check below sees
	// the try block's tail alongside the arm bodies. A diverging branch produces no value
	// and is left out of both the join and the check.
	var branches []soltype.Type

	// This call is what fills `collected`. Nothing assigns to it: walkTryBlock installs it as
	// the sink throwsSink returns, so each `throw` and each call inside the block constrains
	// into it and records a lower bound.
	tryT, tryDiverges := c.walkTryBlock(scope, lvl, &e.Try, collected)
	if !tryDiverges {
		c.constrain(e, tryT, res)
		branches = append(branches, tryT)
	}

	// The arms match against the values the block is known to throw, so `throw "error"`
	// gives a caught value of `"error"`. A value outside them can still reach the `catch` at
	// runtime. Codegen rethrows one no arm matches, but an arm that matches every value
	// receives it under the known type.
	//
	// The caught value is a fresh variable the collected throws flow into, rather than a
	// snapshot of them. A callee whose throws are still unsolved here then reaches the arms
	// once it is solved. An arm's literal or class test constrains into a variable this one
	// flows into, so the test widens neither caught nor the collected throws rethrowUnhandled
	// reads.
	caught := c.freshAt(lvl)
	c.constrain(e, collected, caught)

	// The UCS IR names no step for a rest before the last element, so the walk below binds
	// nothing under one and cannot report it.
	for _, arm := range e.Catch {
		c.reportInteriorRests(arm.Pattern)
	}

	// The arms are typed through the same walk as a `match` expression's. No exhaustiveness
	// check follows, since rethrowUnhandled accounts for what the arms leave over.
	core := ucs.DesugarCatch(e)
	binder := c.newPathBinder(lvl, e, core.Scrutinee, caught)
	binder.openRoot = true
	w := c.walkCond(scope, lvl, e, core, binder, res)
	branches = append(branches, w.bodies...)

	// An arm below an unguarded catch-all can never run, so the walk never reaches it. It is
	// typed anyway, so a fault inside it is still reported. Its value is not one the form
	// produces, so it joins neither res nor the ownership check.
	var unwalked []*ast.MatchCase
	for _, arm := range e.Catch {
		if !w.arms.Contains(arm) {
			unwalked = append(unwalked, arm)
		}
	}

	// The unwalked arms bind against a variable caught flows into. A literal or class test in
	// one of them then adds its lower bound there, and the catch-all above it still reads
	// only the known throws.
	unwalkedScrut := c.freshAt(lvl)
	c.constrain(e, caught, unwalkedScrut)
	c.inferMatchArms(scope, lvl, e, unwalked, binder.views[core.Scrutinee].shape, unwalkedScrut, c.freshAt(lvl))
	c.checkUniformOwnership(e, branches)
	c.rethrowUnhandled(scope, lvl, e, collected, enclosing)
	c.recordType(e, res)
	return res
}

// walkTryBlock walks a try block against sink, then restores the sink it replaced, so a
// `try` nested in another sends its own leftovers to the outer arms. installThrowsSink
// picks the field, so a top-level `try` collects into the checker and one in a body into
// that body's funcCtx. funcCtx.raised is cleared alongside, and rethrowUnhandled sets it
// again only when something escapes, so a fully covered `try` leaves a clause unused.
func (c *checker) walkTryBlock(scope *Scope, lvl int, b *ast.Block, sink soltype.Type) (soltype.Type, bool) {
	savedThrows := c.installThrowsSink(sink)
	savedRaised := false
	if c.fn != nil {
		savedRaised, c.fn.raised = c.fn.raised, false
	}
	t, diverges := c.inferBlock(scope.Child(), lvl, b)
	c.installThrowsSink(savedThrows)
	if c.fn != nil {
		c.fn.raised = savedRaised
	}
	return t, diverges
}

// rethrowUnhandled sends the part of the block's known throws no arm covers into the enclosing
// throws sink. A value matching no arm is re-raised at runtime, so uncovered members draw a
// rethrow rather than the non-exhaustiveness error the equivalent `match` would draw. collected is
// what the try block raised, before coalescing.
//
// What escapes is the set difference `known ∩ ~handled`, where handled is the type the arms catch.
// The difference is taken one member at a time, which is exact because meeting a complement
// distributes over a union: `(A | B) ∩ ~H` is `(A ∩ ~H) | (B ∩ ~H)`. A member survives when the
// meet still holds a value, which memberCaught decides.
//
// A guarded arm can fail its guard, so it catches nothing and contributes nothing to handled. An
// unguarded catch-all catches every value and is answered before the difference is taken. Only the
// named throws are weighed: a value outside them can still be thrown and rethrown at runtime, but
// no signature named its type, so recording it would widen the clause to `unknown`.
func (c *checker) rethrowUnhandled(scope *Scope, lvl int, e *ast.TryCatchExpr, collected, enclosing soltype.Type) {
	if ast.HasUnguardedCatchAll(e.Catch) {
		delete(c.info.uncaught, e)
		return
	}
	handled := c.armsCatchType(scope, lvl, e.Catch)
	uncovered := make([]soltype.Type, 0)
	// Each member of the caught union is weighed against the catch arms on its own.
	for _, part := range c.unionMembers(coalesce(collected, soltype.Positive)) {
		if c.memberCaught(part, handled, e.Catch) {
			continue
		}
		uncovered = append(uncovered, part)
	}
	// A member a guarded arm names is still uncovered, since the guard can fail. Whether
	// the guard should cover it is the user's call, so the record leaves that member out. A
	// member named only by an unguarded arm whose sub-pattern can fail, as `A{a: 0}` names
	// `A`, is recorded, since an irrefutable arm after it covers the rest.
	c.recordUncaught(scope, lvl, e, uncovered)
	rethrown := newUnion(c.ctx, uncovered)
	if isNeverType(rethrown) {
		// Every known throw is covered. Codegen still emits a runtime rethrow for a value that
		// matches no arm, but no signature named its type, so recording it would mean widening the
		// clause to `unknown` to state what is already true of every clause.
		return
	}
	// The engine runs directly rather than through c.constrain, so its errors are dropped
	// in favour of one UnhandledRethrowError blamed here. A member's Prov entry is the
	// `throw` that produced it inside the block, and blaming that `throw` would be wrong:
	// the `try` caught it. What fails is the re-raise, which happens at this node.
	if errs := c.ctx.Constrain(rethrown, enclosing); len(errs) > 0 {
		c.report(&UnhandledRethrowError{Try: e, Rethrown: rethrown, Sink: enclosing})
	}
	c.markRaised()
}

// recordUncaught records, for e, each member of uncovered that no guarded catch arm names,
// whatever that arm's sub-patterns test. uncovered is the members of what e's try block
// throws that the arms do not catch. It replaces any earlier record for e, and leaves none
// when no member is left.
func (c *checker) recordUncaught(scope *Scope, lvl int, e *ast.TryCatchExpr, uncovered []soltype.Type) {
	delete(c.info.uncaught, e)
	if len(uncovered) == 0 {
		return
	}
	guarded := make([]*ast.MatchCase, 0, len(e.Catch))
	parts := make([]soltype.Type, 0, len(e.Catch))
	for _, arm := range e.Catch {
		if arm.Guard == nil {
			continue
		}
		guarded = append(guarded, arm)
		if named, ok := c.armNamedType(scope, lvl, arm.Pattern); ok {
			parts = append(parts, named)
		}
	}
	named := newUnion(c.ctx, parts)
	unnamed := make([]soltype.Type, 0, len(uncovered))
	for _, member := range uncovered {
		if c.memberSubtracted(member, named) || c.ctx.memberShapeNamed(member, guarded) {
			continue
		}
		unnamed = append(unnamed, member)
	}
	if len(unnamed) > 0 {
		c.info.uncaught[e] = unnamed
	}
}

// memberShapeNamed reports whether the object or tuple pattern of one of arms fits the shape
// of member, whatever that arm's guard and sub-patterns test.
func (c *Context) memberShapeNamed(member soltype.Type, arms []*ast.MatchCase) bool {
	for _, arm := range arms {
		if c.patternMatchesMemberShape(arm.Pattern, member) {
			return true
		}
	}
	return false
}

// expandAliasChain follows a chain of transparent aliases to the type it stands for, so a
// caller decides against that type rather than against the alias handle. A seen-set of names
// breaks a degenerate cycle such as `type A = A`. A non-alias is returned unchanged.
func (c *checker) expandAliasChain(t soltype.Type) soltype.Type {
	return c.expandAliasChainFrom(t, set.NewSet[string]())
}

// expandAliasChainFrom is expandAliasChain over a seen-set the caller owns. It adds each name
// it expands to seen and stops at a name already there, returning that alias unexpanded.
func (c *checker) expandAliasChainFrom(t soltype.Type, seen set.Set[string]) soltype.Type {
	for {
		at, ok := t.(*soltype.AliasType)
		if !ok || seen.Contains(at.Name) {
			return t
		}
		seen.Add(at.Name)
		t = c.ctx.expandAlias(at)
	}
}

// unionMembers returns the members t stands for. It expands a transparent alias and takes a
// union apart, and repeats through both, since an alias may name a union whose own members
// are aliases. `type Outer = Inner | "c"` over `type Inner = "a" | "b"` yields `"a"`, `"b"`,
// and `"c"`. A member that is neither an alias nor a union is returned as it is.
func (c *checker) unionMembers(t soltype.Type) []soltype.Type {
	return c.appendUnionMembers(nil, t, set.NewSet[string]())
}

// appendUnionMembers is unionMembers' walk, accumulating into out. seen holds the alias
// names already expanded, so a self-referential alias such as `type A = A | "x"` contributes
// `"x"` once and stops rather than expanding forever. The set is shared across the whole walk,
// which is sound because the result is a union: a name reached twice contributes the same
// members both times.
func (c *checker) appendUnionMembers(out []soltype.Type, t soltype.Type, seen set.Set[string]) []soltype.Type {
	switch t := t.(type) {
	case *soltype.AliasType:
		if seen.Contains(t.Name) {
			return out
		}
		seen.Add(t.Name)
		return c.appendUnionMembers(out, c.ctx.expandAlias(t), seen)
	case *soltype.UnionType:
		for _, m := range t.Types {
			out = c.appendUnionMembers(out, m, seen)
		}
		return out
	}
	return append(out, t)
}

// unionParts returns a union's members, or the type itself as a one-element slice. It lets a
// caller iterate members without branching on whether it holds a union.
func unionParts(t soltype.Type) []soltype.Type {
	if u, ok := t.(*soltype.UnionType); ok {
		return u.Types
	}
	return []soltype.Type{t}
}

// memberCaught reports whether the catch arms catch every value of one member of the caught
// type, which keeps that member out of the rethrow. Either of two rules answers it. The set
// difference catches the member when `member ∩ ~handled` holds no value, reading through
// subtyping so a base-class arm catches a subclass member. structuralMemberCovered reads an
// object or tuple pattern's shape, which names no type and so has no entry in handled.
func (c *checker) memberCaught(member, handled soltype.Type, arms []*ast.MatchCase) bool {
	return c.memberSubtracted(member, handled) ||
		c.ctx.structuralMemberCovered(member, arms)
}

// armsCatchType returns the type the unguarded catch arms catch, as one union. It is the
// `handled` side of the difference rethrowUnhandled takes, so a member of the caught type
// escapes rule 1 of memberCaught exactly when this type does not cover it.
//
// A guarded arm is skipped. Its guard can fail, so no value is caught on the strength of the
// arm's pattern alone. A pattern armCatchType cannot name contributes nothing, which makes
// the difference subtract less and the rethrow name more than what actually escapes.
func (c *checker) armsCatchType(scope *Scope, lvl int, arms []*ast.MatchCase) soltype.Type {
	parts := make([]soltype.Type, 0, len(arms))
	for _, arm := range arms {
		if arm.Guard != nil {
			continue
		}
		if caught, ok := c.armCatchType(scope, lvl, arm.Pattern); ok {
			parts = append(parts, caught)
		}
	}
	return newUnion(c.ctx, parts)
}

// armCatchType returns the type one arm's pattern catches, and reports whether the pattern
// names a type at all.
//
//   - A wildcard or identifier binds every value, so it catches `unknown`.
//   - A literal pattern catches that literal's type, and the `null` and `undefined`
//     spellings catch those two atoms.
//   - An instance or extractor pattern catches the class it names, provided its
//     sub-patterns all bind unconditionally. `Color.RGB(r, g, b)` catches `Color.RGB`, but
//     `Color.RGB(0, g, b)` matches only when the first field is 0 and names no type. A
//     generic class is caught at fresh type arguments minted at lvl, so `Failure{payload}`
//     catches a `Failure` of any payload.
//
// An object or tuple pattern reports false. It admits every value of a shape rather than of
// a type, and objectMemberHasKeys and tupleMemberFitsArity are what read that shape against a
// member, including through a borrow. structuralMemberCovered applies them, and the UCS IR's
// own tests apply the same two, so a written pattern and its IR test cannot disagree about
// which members a branch reaches. Rule 2 of memberCaught is where such a pattern is weighed.
func (c *checker) armCatchType(scope *Scope, lvl int, p ast.Pat) (soltype.Type, bool) {
	switch pat := p.(type) {
	case *ast.InstancePat:
		if !irrefutablePat(pat.Object) {
			return nil, false
		}
	case *ast.ExtractorPat:
		if !allIrrefutable(pat.Args) {
			return nil, false
		}
	}
	return c.armNamedType(scope, lvl, p)
}

// armNamedType returns the type one arm's pattern names, and reports whether the pattern
// names a type at all. It reads each pattern the way armCatchType does, except that an
// instance or extractor pattern names its class whatever its sub-patterns test, so
// `Color.RGB(0, g, b)` names `Color.RGB`.
func (c *checker) armNamedType(scope *Scope, lvl int, p ast.Pat) (soltype.Type, bool) {
	switch pat := p.(type) {
	case *ast.WildcardPat, *ast.IdentPat:
		return &soltype.UnknownType{}, true
	case *ast.LitPat:
		if atom, _, isAtom := atomLitOf(pat.Lit); isAtom {
			return atom, true
		}
		if lt, ok := c.litTypeOf(pat.Lit); ok {
			return lt, true
		}
	case *ast.InstancePat:
		if ct, ok := c.instancePatClass(scope, ast.QualIdentToString(pat.ClassName)); ok {
			return c.freshClassInstance(ct, lvl), true
		}
	case *ast.ExtractorPat:
		if ct, ok := c.resolveQualClassType(scope, pat.Name); ok {
			return c.freshClassInstance(ct, lvl), true
		}
	}
	return nil, false
}

// allIrrefutable reports whether every one of pats binds unconditionally, so a pattern built
// from them matches every value of a compatible type.
func allIrrefutable(pats []ast.Pat) bool {
	for _, p := range pats {
		if !irrefutablePat(p) {
			return false
		}
	}
	return true
}

// memberSubtracted reports whether handled leaves nothing of one caught member. The complement
// states that question to the solver, which moves `~handled` to the supertype side and runs the
// trial as `member <: handled`. Only the member's OWN type variables are watched. Binding one
// settles what the member stands for, so the member is kept. Binding the arm's is the arm doing
// its job, and is what lets `catch { Failure{payload} => … }` catch a `Timeout<number>` member.
func (c *checker) memberSubtracted(member, handled soltype.Type) bool {
	// The intersection is built with a nil Context so its subsumption never calls constrain,
	// the same reason capturedBound builds its result that way.
	remainder := newIntersection(nil, []soltype.Type{member, &soltype.NegationType{Inner: handled}})
	empty, bound := c.ctx.trialBindsWatched(remainder, &soltype.NeverType{}, typeVarsIn(member))
	return empty && !bound
}

// typeVarsIn returns every type variable reachable from t, ordered by id so the walk is
// repeatable. A variable reached only through another's bound list counts, since binding it
// constrains what t can stand for just as directly.
func typeVarsIn(t soltype.Type) []*soltype.TypeVarType {
	vars := map[int]*soltype.TypeVarType{}
	t.Accept(&varCollector{out: vars, seen: set.NewSet[*soltype.TypeVarType]()}, soltype.Positive)
	ids := make([]int, 0, len(vars))
	for id := range vars {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]*soltype.TypeVarType, 0, len(ids))
	for _, id := range ids {
		out = append(out, vars[id])
	}
	return out
}

// structuralMemberCovered reports whether some unguarded arm's object or tuple pattern
// irrefutably matches every value of a structural union member. An object pattern covers
// an object member when the member carries every field the pattern names. A tuple pattern
// covers a tuple member when their arities match. In both cases every sub-pattern must be
// irrefutable, so a nested literal such as `{x: 1}` or `[a, 2]` does not cover.
func (c *Context) structuralMemberCovered(member soltype.Type, arms []*ast.MatchCase) bool {
	for _, arm := range arms {
		if arm.Guard != nil {
			continue
		}
		if c.patternMatchesMemberShape(arm.Pattern, member) && irrefutablePat(arm.Pattern) {
			return true
		}
	}
	return false
}

// patternMatchesMemberShape reports whether a structural pattern's shape fits a union
// member, so the pattern can destructure that member. An object pattern fits an object
// member carrying every field the pattern names. A tuple pattern fits a tuple member of
// its fixed arity, or of at least that arity when the pattern ends in `...rest`. This is a
// shape test only. Refutability of the sub-patterns is checked separately by the caller
// that needs it. Every non-structural pattern returns false.
func (c *Context) patternMatchesMemberShape(pat ast.Pat, member soltype.Type) bool {
	switch p := pat.(type) {
	case *ast.ObjectPat:
		return c.objectMemberHasKeys(member, objectPatFieldNames(p))
	case *ast.TuplePat:
		arity, hasRest := tuplePatArity(p)
		return tupleMemberFitsArity(member, arity, hasRest)
	default:
		return false
	}
}

// objectMemberHasKeys reports whether a union member is an object carrying every one of
// names, which is what lets an object shape destructure that member. It is the shape rule
// itself, shared by a written object pattern and the UCS IR's object test so the two cannot
// disagree about which members a branch narrows to.
func (c *Context) objectMemberHasKeys(member soltype.Type, names []string) bool {
	obj, ok := c.memberObjectCarrier(member)
	if !ok {
		return false
	}
	for _, name := range names {
		if !readsAsProperty(obj, name) {
			return false
		}
	}
	return true
}

// objectMemberRequiresKeys reports whether every value of the union member carries each of
// names, so an object test naming them matches the whole member. It is objectMemberHasKeys
// with an optional property left out, since a `{a?: number}` value can lack `a`.
func (c *Context) objectMemberRequiresKeys(member soltype.Type, names []string) bool {
	obj, ok := c.memberObjectCarrier(member)
	if !ok {
		return false
	}
	for _, name := range names {
		if !readsAsProperty(obj, name) {
			return false
		}
		if prop, isProp := obj.Prop(name); isProp && prop.Optional {
			return false
		}
	}
	return true
}

// memberObjectCarrier returns the object type that lists the members of the union member,
// and false when member is not an object or a class instance.
func (c *Context) memberObjectCarrier(member soltype.Type) (*soltype.ObjectType, bool) {
	carrier := soltype.CarrierOf(member)
	// A class instance carries the members its projected body lists, inherited ones
	// included, so `{kind}` destructures an instance of `class Event { kind: string }`.
	if ct, isClass := carrier.(*soltype.ClassType); isClass {
		body, ok := c.projectClassBody(ct)
		if !ok {
			return nil, false
		}
		carrier = body
	}
	obj, ok := carrier.(*soltype.ObjectType)
	return obj, ok
}

// readsAsProperty reports whether obj answers a read of name the way a property does. A
// property does, and so does a getter that getterReadsAsProperty accepts, since constrain lets
// such a getter fill a property requirement.
func readsAsProperty(obj *soltype.ObjectType, name string) bool {
	if _, found := obj.Prop(name); found {
		return true
	}
	member, found := obj.ReadMember(name)
	if !found {
		return false
	}
	g, isGetter := member.(*soltype.GetterElem)
	return isGetter && getterReadsAsProperty(g)
}

// tupleMemberFitsArity reports whether a union member is a tuple a shape of the given fixed
// arity can destructure. A trailing rest matches any tuple at least that long; without one
// the arity must match exactly. It is the tuple twin of objectMemberHasKeys, shared for the
// same reason.
func tupleMemberFitsArity(member soltype.Type, arity int, hasRest bool) bool {
	tup, ok := soltype.CarrierOf(member).(*soltype.TupleType)
	if !ok {
		return false
	}
	if hasRest {
		return len(tup.Elems) >= arity
	}
	return len(tup.Elems) == arity
}

// objectPatFieldNames returns the field names an object pattern binds. A shorthand or
// key-value element names one field. An `...rest` element names none. Every object-pattern key
// is an identifier, so it arrives as Key.Name; the parser also accepts the reserved type-name
// words `number`, `string`, `boolean`, and `bigint` as plain field names.
//
// The parser rejects a string-literal key `{ "foo": pat }`, a number-literal key `{ 42: pat }`,
// and a computed key `{ [expr]: pat }` alike, each with "Expected identifier or '...'".
// TODO: when those land, resolve a string- or number-literal key, and a computed key whose type
// is a string- or number-literal type, to its field name here. A symbol key such as
// `[Symbol.iterator]` needs the symbol-keyed member access M7 adds and has no string field name.
func objectPatFieldNames(p *ast.ObjectPat) []string {
	names := make([]string, 0, len(p.Elems))
	for _, elem := range p.Elems {
		switch e := elem.(type) {
		case *ast.ObjShorthandPat:
			names = append(names, e.Key.Name)
		case *ast.ObjKeyValuePat:
			names = append(names, e.Key.Name)
		}
	}
	return names
}

// tuplePatArity returns a tuple pattern's fixed-element count and whether it ends in a
// `...rest`. A rest element makes the pattern match any tuple at least as long as the
// fixed prefix.
func tuplePatArity(p *ast.TuplePat) (fixed int, hasRest bool) {
	for _, e := range p.Elems {
		if _, ok := e.(*ast.RestPat); ok {
			hasRest = true
			continue
		}
		fixed++
	}
	return fixed, hasRest
}

// narrowArmScrutinee returns the type an arm's pattern binds against. inferMatchArms is its
// only caller. For a structural object or tuple pattern over a union scrutinee, it keeps only
// the members whose shape the pattern matches, so the pattern destructures those members and
// leaves the rest for other arms. Narrowing is sound only in a refutable context such as an
// arm of a `match` or of a `try`'s catch clause. An irrefutable binding must still require
// the pattern's fields on every member. Every other pattern, and every non-union scrutinee,
// binds against the scrutinee unchanged.
//
// shape is the coalesced scrutinee the union structure is read from. scrutinee is what a
// non-narrowing arm binds against, so its var identity and borrow survive when no narrowing
// applies.
//
// The reachable arms of a `match` narrow through condWalk instead, which reads the same rule
// off the IR's tag tests rather than off the source pattern.
//
// A union whose members are borrows needs no peel here. objectMemberHasKeys and
// tupleMemberFitsArity each look through a member's borrow, so narrowing picks the right
// members, and what it returns still names them as borrows. bindPattern peels the result,
// through CarrierOf when narrowing kept one member and through peelBorrowUnion when it kept
// several.
func (c *Context) narrowArmScrutinee(shape, scrutinee soltype.Type, pat ast.Pat) soltype.Type {
	switch pat.(type) {
	case *ast.ObjectPat, *ast.TuplePat:
	default:
		return scrutinee
	}
	inner, mut, lt := soltype.UnwrapRef(shape)
	narrowed, ok := narrowUnionMembers(inner, func(m soltype.Type) bool {
		return c.patternMatchesMemberShape(pat, m)
	})
	if !ok {
		return scrutinee
	}
	// A kept object or tuple member is a RefInner, as is a rebuilt union, so a borrowed
	// scrutinee re-wraps its narrowed carrier under the same borrow. NewRef drops the
	// wrapper when the scrutinee was owned.
	if ri, ok := narrowed.(soltype.RefInner); ok {
		return soltype.NewRef(mut, lt, ri)
	}
	return narrowed
}

// narrowUnionMembers drops the members of a union shape that keep rejects, returning the
// narrowed type. ok=false means narrowing does not apply and the caller keeps the type it
// started from: shape is not a union, keep accepted none of its members, or keep accepted
// all of them, in which case the narrowed union would reproduce the original including an
// inexact one's open tail.
//
// It is the narrowing rule itself, shared by narrowArmScrutinee and the UCS IR's structural
// tests. shape must already be peeled of any borrow. Rewrapping is the caller's job,
// because the IR carries the borrow in its binding mode rather than on the type.
func narrowUnionMembers(shape soltype.Type, keep func(soltype.Type) bool) (soltype.Type, bool) {
	u, isUnion := shape.(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	kept := make([]soltype.Type, 0, len(u.Types))
	for _, m := range u.Types {
		if keep(m) {
			kept = append(kept, m)
		}
	}
	// A union narrows to precisely the members that matched. No member matching, or every one
	// matching, is no narrowing at all.
	if len(kept) == 0 || len(kept) == len(u.Types) {
		return nil, false
	}
	if len(kept) == 1 {
		return kept[0], true
	}
	// Keep the structured union rather than returning `unknown`. It is the bind target for the
	// branch's leaves, and constrainUnionFieldRead needs the listed members to read each field.
	// Binding against bare `unknown` would leave nothing to destructure.
	return &soltype.UnionType{Types: kept}, true
}

// infiniteInhabitants reports whether a carrier admits infinitely many values, so no finite
// set of value patterns ever covers it and only a catch-all arm makes a match over it
// exhaustive. `unknown` is such a carrier, and so is a bare `number`, `string`, `symbol`
// or `bigint`. A program mints a fresh symbol whenever it likes, so no set of `unique
// symbol` arms enumerates them. `boolean`, a literal, `null`, and `undefined` each admit
// finitely many values that finite arms can enumerate, so they are not.
func infiniteInhabitants(t soltype.Type) bool {
	switch t := t.(type) {
	case *soltype.PrimType:
		return t.Prim == soltype.NumPrim || t.Prim == soltype.StrPrim ||
			t.Prim == soltype.SymPrim || t.Prim == soltype.BigIntPrim
	case *soltype.UnknownType:
		return true
	default:
		return false
	}
}

// structuralInexact returns the Inexact flag of an object or tuple type and whether
// the type is one of those structural forms at all. M4's match exhaustiveness reads
// nothing else off the scrutinee.
func structuralInexact(t soltype.Type) (inexact bool, ok bool) {
	switch t := t.(type) {
	case *soltype.ObjectType:
		return t.Inexact, true
	case *soltype.TupleType:
		return t.Inexact, true
	default:
		return false, false
	}
}

// irrefutablePat reports whether a pattern nested in an arm matches every value of a
// compatible type, so it can never fail at runtime. A wildcard binds unconditionally, and so
// does an identifier with no annotation. An annotated identifier or shorthand tests its
// annotation, so `{code: c: number}` fails for a string `code`. An object or tuple pattern is
// irrefutable only when all of its sub-patterns are. A `...rest` element binds whatever the
// pattern's fixed parts leave behind. That leftover exists for every value of a compatible
// type, so a rest is irrefutable exactly when its own sub-pattern is, and an identifier there
// is irrefutable even when annotated. Whether the pattern's fixed arity
// fits the value at all is a separate question, answered by patternMatchesMemberShape.
// A literal pattern can fail, and the constructor patterns deferred to M5 are refutable,
// so both return false.
func irrefutablePat(p ast.Pat) bool {
	switch p := p.(type) {
	case *ast.WildcardPat:
		return true
	case *ast.IdentPat:
		return p.TypeAnn == nil
	case *ast.RestPat:
		return irrefutableRest(p.Pattern)
	case *ast.TuplePat:
		for _, e := range p.Elems {
			if !irrefutablePat(e) {
				return false
			}
		}
		return true
	case *ast.ObjectPat:
		for _, elem := range p.Elems {
			switch e := elem.(type) {
			case *ast.ObjShorthandPat:
				if e.TypeAnn != nil {
					return false
				}
			case *ast.ObjKeyValuePat:
				if !irrefutablePat(e.Value) {
					return false
				}
			case *ast.ObjRestPat:
				if !irrefutableRest(e.Pattern) {
					return false
				}
			default:
				return false
			}
		}
		return true
	default:
		return false
	}
}

// irrefutableRest is irrefutablePat for the sub-pattern of a tuple or object rest. An
// identifier there binds the remainder whatever its annotation says, since a rest tests
// nothing at runtime.
func irrefutableRest(p ast.Pat) bool {
	if _, isIdent := p.(*ast.IdentPat); isIdent {
		return true
	}
	return irrefutablePat(p)
}

// blockDiverges reports whether a block always transfers control out before
// reaching its tail — its last statement diverges — so the block completes no
// value and contributes `never` to any value-position consumer. A diverging
// block's `return` is still a function return point — inferStmt collects it
// independently — this governs only the block's VALUE contribution.
func blockDiverges(b *ast.Block) bool {
	if b == nil || len(b.Stmts) == 0 {
		return false
	}
	return stmtDiverges(b.Stmts[len(b.Stmts)-1])
}

func stmtDiverges(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.ExprStmt:
		return exprDiverges(s.Expr)
	default:
		return false
	}
}

// exprDiverges mirrors the checker's exprAlwaysExits. It is a structural AND-fold
// over specific child positions — an `if`/`else` diverges only if BOTH arms do, a
// `match` only if EVERY arm does, a block only on its LAST statement — not a walk
// that visits every node, so the AST visitor is deliberately not used here: a
// visitor would flatten the tree and lose the which-child/AND structure, and force
// suppressing descent into the parts that must be ignored (the `if` condition, call
// arguments). The recursive switch is the right shape; the visitor is for the dual
// problem of collecting every `return` regardless of position.
//
// MatchExpr is walked by inferMatch in M4 E2, so its arm reflects real source. A
// match diverges when every arm body does. DoExpr is not walked by the solver, which
// reports it unsupported, so that arm is unreachable from real source. It is kept in
// place so the form's divergence is already recognised the moment its inferExpr case
// lands, matching the checker rather than re-discovering divergence later. The checker's
// CallExpr `-> never` arm is deliberately omitted: the solver represents a call's
// result as an unresolved variable mid-walk (bounds lists, not a single prunable
// Instance), so "this call returns never" is a coalescing-time fact — revisit when
// `-> never` calls reach the solver.
func exprDiverges(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.ThrowExpr:
		return true
	case *ast.IfElseExpr:
		// Without an `else`, fall-through is reachable when the condition is false.
		if e.Alt == nil {
			return false
		}
		return blockDiverges(&e.Cons) && blockOrExprDiverges(e.Alt)
	case *ast.MatchExpr:
		// A match diverges only if EVERY arm does. Exhaustiveness is checked
		// elsewhere; a non-exhaustive match conservatively does not diverge (the
		// safe default — a false negative just keeps a value where there is none).
		if len(e.Cases) == 0 {
			return false
		}
		for _, arm := range e.Cases {
			if !blockOrExprDiverges(&arm.Body) {
				return false
			}
		}
		return true
	case *ast.TryCatchExpr:
		// Control falls out unless every way through leaves, so the try block and every arm
		// body must diverge. Same AND-fold as MatchExpr. An arm-less `try` is just its block.
		if !blockDiverges(&e.Try) {
			return false
		}
		for _, arm := range e.Catch {
			if !blockOrExprDiverges(&arm.Body) {
				return false
			}
		}
		return true
	case *ast.DoExpr:
		return blockDiverges(&e.Body)
	default:
		return false
	}
}

func blockOrExprDiverges(b *ast.BlockOrExpr) bool {
	switch {
	case b.Block != nil:
		return blockDiverges(b.Block)
	case b.Expr != nil:
		return exprDiverges(b.Expr)
	default:
		return false
	}
}

// inferBlockOrExpr types an `else` arm: either a block (`else { ... }`) or a
// single expression (`else if ...` chains, which the parser desugars into Alt =
// expr). It returns the arm's value together with whether the arm DIVERGES (so
// inferIfElse drops it from the branch union, exactly as it drops a diverging
// block branch). A nil-block-and-nil-expr alt is treated as a non-diverging `undefined`
// (the only honest recovery for a malformed AST shape that shouldn't arise from
// the real parser).
//
// Scoping: a BLOCK runs in a child scope (it may declare body-local val/var), an
// EXPRESSION runs in the enclosing scope. This is not an asymmetry — it is the
// walk's uniform rule (only blocks introduce a scope; sub-expressions are always
// typed in the current scope, as inferCall/inferTuple/inferMember do, since an
// expression never binds a name). An `else if`'s nested IfElseExpr childs its own
// cons/alt in turn, so each block still gets exactly one scope.
func (c *checker) inferBlockOrExpr(scope *Scope, lvl int, b *ast.BlockOrExpr) (soltype.Type, bool) {
	switch {
	case b.Block != nil:
		return c.inferBlock(scope.Child(), lvl, b.Block)
	case b.Expr != nil:
		return c.inferExpr(scope, lvl, b.Expr), exprDiverges(b.Expr)
	default:
		return &soltype.UndefinedType{}, false
	}
}

// paramDefaultSite is one parameter default waiting to be inferred. `scope` holds only the
// bindings made before the parameter, and `param` is the parameter's type.
type paramDefaultSite struct {
	def   ast.Expr
	param soltype.Type
	scope *Scope
	// widens marks a default whose literals widen before it fills the parameter.
	widens bool
}

// inferParamDefaults infers each default in its own scope and constrains it against its
// parameter's type, since the default fills the parameter when a caller omits it.
func (c *checker) inferParamDefaults(lvl int, defaults []paramDefaultSite) {
	for _, d := range defaults {
		defT := c.inferExpr(d.scope, lvl, d.def)
		if d.widens {
			defT = c.mutableSlotOf(lvl, d.def, defT)
		}
		c.constrain(d.def, defT, d.param)
	}
}

// snapshotScope returns a child of `parent` holding a copy of fnScope's own value bindings
// as they stand now. A binding fnScope gains later is not visible through it.
func snapshotScope(parent, fnScope *Scope) *Scope {
	snap := parent.Child()
	for name, b := range fnScope.bindings() {
		snap.defineValue(name, b)
	}
	return snap
}
