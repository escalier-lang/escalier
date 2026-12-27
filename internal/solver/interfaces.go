package solver

import (
	"iter"
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/provenance"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// interfaces.go binds an `interface` declaration to the object type its body
// describes.
//
// An interface is structural and transparent, so it binds to an AliasType over
// that object rather than to a nominal identity of its own. `interface Point {x:
// number}` and `type Point = {x: number}` give an annotation the same type, and
// a matching object literal satisfies either.
//
// One name may be declared several times. dep_graph groups every `interface
// Point` in a module under one type key, so a shell carries the whole group and
// the bound type is their merged member list.

// interfaceShell is one interface name's pre-bound identity, completed by
// inferInterfaceBody once every sibling identity in the component is bound.
type interfaceShell struct {
	// decls are every declaration of this name, in source order. The merge reads
	// them in that order, so a later member of the same name wins.
	decls []*ast.InterfaceDecl
	lvl   int
	// qname is the dep_graph-qualified name the AliasDef registers under and the
	// Name every AliasType handle pointing at it carries.
	qname string
	// declScope is scope, or a child holding a generic interface's type
	// parameters, so the body reads each `T` as the var the parameter binder
	// minted.
	declScope *Scope
	// namedLts is the interface's own named-lifetime scope. Its `<'a>` parameters and a type
	// parameter's bound resolved in it, and the body does too, so all three share one variable
	// per name.
	namedLts map[string]*soltype.LifetimeVar
	// declLt is the lifetime bindDeclLifetimes gave the interface, or nil for none.
	declLt soltype.Lifetime
	// ns is the interface's dep_graph namespace. The body resolves a bare
	// reference against it first, so a namespaced interface reaches a sibling.
	ns string
	// def is the registered AliasDef with a nil Body. inferInterfaceBody fills it.
	def *AliasDef
	// symbolOwner is the path of the value that names the unique symbols the interface
	// declares, such as `i` for `declare val i: I`, and empty when no value does. See
	// symbolOwners.
	symbolOwner string
}

// preBindInterface resolves the group's type and lifetime parameters, registers an AliasDef
// whose Body is still nil, and binds the name to an AliasType handle. Registering
// the name before any body resolves is what lets a sibling interface, or this one,
// name it while its own body is still being walked.
//
// Both parameter lists come from the first declaration, and every later one must
// write the same lists. A declaration that disagrees reports
// InterfaceTypeParamMismatchError and contributes no members, since its body reads
// parameter names the shared lists do not bind.
func (c *checker) preBindInterface(scope *Scope, lvl int, decls []*ast.InterfaceDecl, ns string) *interfaceShell {
	first := decls[0]

	// Reported against the first declaration of the name. Interface declarations of one name
	// merge into a single binding, so reporting per declaration would repeat one problem.
	c.reportSelfTypeName(InterfaceDeclKind, first.Name)

	prevNS := c.classNamespace
	c.classNamespace = ns
	defer func() { c.classNamespace = prevNS }()

	qname := c.qualifyDecl(ns, first.Name.Name)

	savedNamedLts := c.namedLifetimes
	c.namedLifetimes = nil
	declScope := scope
	var typeParams []*soltype.TypeParam
	if len(first.TypeParams) > 0 {
		declScope = scope.Child()
		// An argument carries its own lifetimes, so a bound accepts one that holds a borrow.
		restore := c.elideFuncsAs(elideFresh)
		typeParams = c.resolveTypeParams(declScope, lvl, first.TypeParams)
		restore()
	}
	c.reportDuplicateLifetimeParams(first.LifetimeParams)
	lifetimeParams := c.resolveLifetimeParams(lvl, first.LifetimeParams)
	namedLts := c.namedLifetimes
	c.namedLifetimes = savedNamedLts

	// Every declaration's body resolves against the one parameter list above, so a
	// declaration writing different parameter names would read them as unbound, and
	// a bound or default it writes would be ignored. Drop it here rather than let
	// its body report a missing type for each use, or merge under a bound the source
	// never agreed on.
	merged := decls[:1]
	for _, d := range decls[1:] {
		if reason, mismatch := typeParamMismatch(first.TypeParams, d.TypeParams); mismatch {
			c.report(&InterfaceTypeParamMismatchError{
				Name:   first.Name.Name,
				Reason: reason,
				span:   d.Span(),
			})
			continue
		}
		if reason, mismatch := lifetimeParamMismatch(first.LifetimeParams, d.LifetimeParams); mismatch {
			c.report(&InterfaceTypeParamMismatchError{
				Name:     first.Name.Name,
				Lifetime: true,
				Reason:   reason,
				span:     d.Span(),
			})
			continue
		}
		merged = append(merged, d)
	}
	decls = merged

	def := &AliasDef{TypeParams: typeParams, LifetimeParams: lifetimeParams, Level: lvl - 1, Interface: true}
	c.ctx.registerAlias(qname, def)

	t := &soltype.AliasType{Name: qname}
	sources := make([]provenance.Provenance, 0, len(decls))
	for _, d := range decls {
		sources = append(sources, &ast.NodeProvenance{Node: d})
	}
	c.declTarget(scope).defineType(declScopeKey(ns, first.Name.Name), TypeBinding{Type: t, Sources: sources})
	c.recordType(first.Name, t)

	return &interfaceShell{
		decls:       decls,
		lvl:         lvl,
		qname:       qname,
		declScope:   declScope,
		namedLts:    namedLts,
		ns:          ns,
		def:         def,
		symbolOwner: c.symbolOwners[declScopeKey(ns, first.Name.Name)],
	}
}

// inferInterfaceBody resolves each declaration's members and stores their merge on
// the shell's AliasDef. It runs after every identity in the recursive group is
// pre-bound, so a member naming a sibling resolves.
//
// An `extends` clause contributes its target's members ahead of the body's own, so
// `interface Sq extends Rect {s: number}` binds the flattened surface rather than a
// subtyping relation. A member the body declares under a name `extends` also
// supplied replaces it.
func (c *checker) inferInterfaceBody(sh *interfaceShell) {
	defer markDeclOwnedLifetimes(sh.def)

	// Each place that names the interface picks the interface's lifetime, so a lifetime the
	// body leaves out is that one.
	defer c.elideDeclAs(sh.declLt)()
	defer c.enterElisionDecl(sh.decls[0].Name, sh.decls[0].LifetimeParams)()
	prevNS := c.classNamespace
	c.classNamespace = sh.ns
	defer func() { c.classNamespace = prevNS }()

	savedNamedLts := c.namedLifetimes
	c.namedLifetimes = sh.namedLts
	defer func() { c.namedLifetimes = savedNamedLts }()
	// A member's signature starts a lifetime scope of its own, so it reads the interface's
	// parameters from here.
	defer c.enterDeclLifetimeScope(declaredLifetimeScope(sh.decls[0].LifetimeParams, sh.def.LifetimeParams))()

	// The shared object-member builder decides what a later declaration does to an
	// earlier one of the same name. It appends a method's signatures rather than
	// replacing it, so overloads split across declarations accumulate, and it
	// tracks the read and write accesses separately, so a getter in one
	// declaration and a setter in another form a pair rather than one dropping
	// the other.
	b := newObjElemBuilder(0)
	var parents []soltype.Type

	// Bind `Self` to the interface's own handle for the member bodies, so a member such as
	// `clone(&self) -> Self` resolves. The binding sits in a child scope that the `extends`
	// references below do not see, since `Self` there would name the interface being built.
	selfAlias := &soltype.AliasType{
		Name:         sh.qname,
		TypeArgs:     typeParamVars(sh.def.TypeParams),
		Defaults:     paramDefaults(sh.def.TypeParams),
		LifetimeArgs: lifetimeParamVars(sh.def.LifetimeParams),
	}
	bodyScope := sh.declScope.Child()
	bodyScope.defineType(selfTypeName, TypeBinding{Type: selfAlias})
	savedSelfAlias := c.selfAlias
	c.selfAlias = selfAlias
	defer func() { c.selfAlias = savedSelfAlias }()
	for _, decl := range sh.decls {
		c.checkDeclLifetimes("interface declaration", decl.LifetimeParams, decl.TypeParams, interfaceAnns(decl))

		for _, ext := range decl.Extends {
			if parent, ok := c.resolveTypeAnn(sh.declScope, ext, sh.lvl); ok {
				parents = append(parents, parent)
			}
		}
		// A nil TypeAnn is parser error recovery for a body that failed to parse,
		// already reported. The declaration then contributes no members.
		if decl.TypeAnn == nil {
			continue
		}
		recordInterfaceReceivers(sh.def, decl.TypeAnn)
		resolved, ok := c.resolveOwnedObjectTypeAnn(bodyScope, decl.TypeAnn, sh.lvl, sh.symbolOwner)
		if !ok {
			continue
		}
		obj, isObj := resolved.(*soltype.ObjectType)
		if !isObj {
			continue
		}
		for _, elem := range obj.Elems {
			b.addElem(elem)
		}
	}

	// An interface is inexact. It describes the members a value has to carry, not
	// the members it may carry, so a value with more than the interface names still
	// satisfies it.
	own := &soltype.ObjectType{Elems: b.result(), Inexact: true}
	if len(parents) == 0 {
		sh.def.Body = own
		return
	}
	// An `extends` clause meets the parents with the body rather than copying their
	// members in. Both halves are inexact, so the meet requires every member either
	// side names and admits the rest, which is what member inheritance means here.
	//
	// The parents stay as the references they resolved to, so a parent still being
	// built is named rather than read. That is what lets `interface A {b: B}` and
	// `interface B extends A {x}` resolve each other.
	sh.def.Body = extendedInterfaceBody(parents, own)
}

// extendedInterfaceBody returns the body of an interface with an `extends` clause: the meet
// of parents and own, with own as the last arm. armsByPrecedence reads the arms back in the
// order this builds them.
func extendedInterfaceBody(parents []soltype.Type, own *soltype.ObjectType) *soltype.IntersectionType {
	return &soltype.IntersectionType{Types: append(parents, soltype.Type(own))}
}

// armsByPrecedence yields the arms of `it`, most specific first. For a body
// extendedInterfaceBody built, that is the interface's own members, then each parent from
// the last listed to the first. A lookup that stops at the first arm declaring a member
// therefore reads the declaration the interface itself wrote over one a parent supplies.
func armsByPrecedence(it *soltype.IntersectionType) iter.Seq2[int, soltype.Type] {
	return slices.Backward(it.Types)
}

// recordInterfaceReceivers stores on def the receiver each method, getter, and setter in body
// writes. A later declaration of a name replaces an earlier one's entry.
func recordInterfaceReceivers(def *AliasDef, body *ast.ObjectTypeAnn) {
	for _, elem := range body.Elems {
		var key ast.ObjKey
		var recv *ast.MethodReceiver
		setter := false
		switch elem := elem.(type) {
		case *ast.MethodTypeAnn:
			key, recv = elem.Name, elem.Receiver
		case *ast.GetterTypeAnn:
			key, recv = elem.Name, elem.Receiver
		case *ast.SetterTypeAnn:
			// A receiver no setter may declare is already reported where the body is
			// lowered. Leaving it unrecorded keeps `implements` from comparing against it and
			// reporting the same mistake again on each implementing class.
			if invalidSetterReceiver(elem.Receiver) {
				continue
			}
			key, recv, setter = elem.Name, elem.Receiver, true
		default:
			continue
		}
		name, ok := objKeyName(key)
		if !ok {
			continue
		}
		if def.Receivers == nil {
			def.Receivers = map[memberBlameKey]*ast.MethodReceiver{}
		}
		def.Receivers[memberBlameKey{name: name, setter: setter}] = recv
	}
}

// typeParamMismatch reports whether a later declaration's type parameters can
// merge under the first declaration's list, and why not when they cannot.
//
// The first declaration's list is the one every body resolves against, so a later
// declaration writing a bound or a default is writing something nothing reads.
// Rejecting that is what stops `Box<T: string>` and `Box<T: number>` merging under
// whichever came first.
func typeParamMismatch(first, later []*ast.TypeParam) (string, bool) {
	if len(first) != len(later) {
		return "they differ in how many it writes", true
	}
	for i := range later {
		if first[i].Name != later[i].Name {
			return "they differ in the names they write", true
		}
		if later[i].Variance != first[i].Variance {
			return "they differ in variance", true
		}
		if later[i].UpperBound != nil || later[i].LowerBound != nil {
			return "only the first declaration may write a bound", true
		}
		if later[i].Default != nil {
			return "only the first declaration may write a default", true
		}
	}
	return "", false
}

// lifetimeParamMismatch is typeParamMismatch for lifetime parameters.
func lifetimeParamMismatch(first, later []*ast.LifetimeParam) (string, bool) {
	if len(first) != len(later) {
		return "they differ in how many it writes", true
	}
	for i := range later {
		if first[i].Name != later[i].Name {
			return "they differ in the names they write", true
		}
		if len(later[i].Bounds) > 0 {
			return "only the first declaration may write a bound", true
		}
	}
	return "", false
}

// InterfaceTypeParamMismatchError reports a declaration whose type-parameter or
// lifetime-parameter list differs from the first declaration of the same interface. One
// name binds one list of each, so the declarations have to agree on them.
type InterfaceTypeParamMismatchError struct {
	// Name is the interface every declaration in the group declares.
	Name string
	// Lifetime is true when the lifetime-parameter lists differ.
	Lifetime bool
	// Reason says how this declaration's list differs from the first's.
	Reason string
	span   ast.Span
}

func (e *InterfaceTypeParamMismatchError) Message() string {
	params := "type parameters"
	if e.Lifetime {
		params = "lifetime parameters"
	}
	return "declarations of interface " + e.Name + " must agree on their " + params + ": " + e.Reason
}
func (e *InterfaceTypeParamMismatchError) Span() ast.Span      { return e.span }
func (e *InterfaceTypeParamMismatchError) Related() []ast.Span { return nil }
func (e *InterfaceTypeParamMismatchError) isSolverError()      {}
