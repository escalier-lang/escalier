package solver

import (
	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// typeShell is the pre-bound state of one interface or type alias, as bindDeclLifetimes reads
// it.
type typeShell struct {
	name  *ast.Ident
	qname string
	ns    string
	lvl   int
	scope *Scope
	def   *AliasDef
	// written holds the annotations of the declaration's body and `extends` clause.
	written []ast.TypeAnn
	// lt is where the declaration's lifetime is stored for its body to read.
	lt *soltype.Lifetime
}

// typeShells returns the typeShell of each alias and interface.
func typeShells(aliases []*aliasShell, interfaces []*interfaceShell) []typeShell {
	out := make([]typeShell, 0, len(aliases)+len(interfaces))
	for _, sh := range aliases {
		ts := typeShell{name: sh.decl.Name, qname: sh.qname, ns: sh.ns, lvl: sh.lvl, scope: sh.declScope, def: sh.def, lt: &sh.declLt}
		if sh.decl.TypeAnn != nil {
			ts.written = []ast.TypeAnn{sh.decl.TypeAnn}
		}
		out = append(out, ts)
	}
	for _, sh := range interfaces {
		ts := typeShell{name: sh.decls[0].Name, qname: sh.qname, ns: sh.ns, lvl: sh.lvl, scope: sh.declScope, def: sh.def, lt: &sh.declLt}
		for _, d := range sh.decls {
			ts.written = append(ts.written, interfaceAnns(d)...)
		}
		out = append(out, ts)
	}
	return out
}

// interfaceAnns returns the annotations decl's `extends` clause and body write.
func interfaceAnns(decl *ast.InterfaceDecl) []ast.TypeAnn {
	out := make([]ast.TypeAnn, 0, len(decl.Extends)+1)
	for _, ext := range decl.Extends {
		out = append(out, ext)
	}
	if decl.TypeAnn != nil {
		out = append(out, decl.TypeAnn)
	}
	return out
}

// bindDeclLifetimes sets the lifetime of each declaration in shells, which bounds every borrow a
// value of the declared type holds and which the body gives to each lifetime it leaves out. It
// is one of these:
//
//   - The declared one, when the declaration writes exactly one.
//   - An implied one, when the declaration writes none and its body leaves one out, as the
//     method of `interface I { m(&self) -> number }` does. It is added to the AliasDef's
//     LifetimeParams, so `I<'static>` can name it.
//   - None, when no body position leaves a lifetime out, when the declaration writes several
//     and so does not say which bounds the value, and for a standard library declaration.
//
// Every shell's name must be bound and every body in shells still unresolved.
func (c *checker) bindDeclLifetimes(shells []typeShell) {
	pending := map[string]typeShell{}
	for _, sh := range shells {
		switch {
		case inStdlib(sh.name):
		case len(sh.def.LifetimeParams) == 1:
			*sh.lt = sh.def.LifetimeParams[0].Var
		case len(sh.def.LifetimeParams) == 0:
			pending[sh.qname] = sh
		}
	}
	// A declaration that names another leaves a lifetime out when the other one has a lifetime,
	// so each round can add to what the next one finds.
	for changed := true; changed; {
		changed = false
		for _, sh := range shells {
			if _, ok := pending[sh.qname]; !ok || !c.omitsLifetime(sh) {
				continue
			}
			delete(pending, sh.qname)
			lt := c.ctx.freshLifetime(sh.lvl)
			sh.def.LifetimeParams = []*soltype.LifetimeParam{{Name: "'a", Var: lt}}
			*sh.lt = lt
			changed = true
		}
	}
}

// inStdlib reports whether node was parsed from the standard library or a `.d.ts` file.
func inStdlib(node ast.Node) bool {
	return node.Span().SourceID >= stdlibSourceIDBase
}

// omitsLifetime reports whether a position in sh's body that a value of the type holds leaves
// out a lifetime.
func (c *checker) omitsLifetime(sh typeShell) bool {
	prevNS := c.classNamespace
	c.classNamespace = sh.ns
	defer func() { c.classNamespace = prevNS }()
	v := &omittedLifetimeFinder{c: c, scope: sh.scope}
	for _, ann := range sh.written {
		ann.Accept(v)
	}
	return v.found
}

// omittedLifetimeFinder sets found when an annotation leaves out the lifetime of a borrow, of a
// function type, or of a reference to an interface or a type alias that has one.
type omittedLifetimeFinder struct {
	ast.DefaultVisitor
	c     *checker
	scope *Scope
	found bool
}

func (v *omittedLifetimeFinder) EnterTypeAnn(t ast.TypeAnn) bool {
	if v.found {
		return false
	}
	switch t := t.(type) {
	case *ast.RefTypeAnn:
		v.found = t.Lifetime == nil
	case *ast.ObjectTypeAnn:
		// A getter, a setter and a `new` signature have no lifetime to leave out.
		for _, elem := range t.Elems {
			switch elem := elem.(type) {
			case *ast.GetterTypeAnn, *ast.SetterTypeAnn, *ast.ConstructorTypeAnn, *ast.CallableTypeAnn:
			default:
				elem.Accept(v)
			}
		}
		return false
	case *ast.FuncTypeAnn:
		v.found = t.Lifetime == nil
		// The parameters and the return belong to the signature, which elides its own.
		return false
	case *ast.CondTypeAnn:
		// The pattern of a conditional type describes what to match, not what a value holds.
		t.Check.Accept(v)
		t.Then.Accept(v)
		t.Else.Accept(v)
		return false
	case *ast.TypeRefTypeAnn:
		if len(t.LifetimeArgs) > 0 {
			return true
		}
		if b, ok := v.c.lookupClassBinding(v.scope, ast.QualIdentToString(t.Name)); ok {
			if at, isAlias := b.Type.(*soltype.AliasType); isAlias {
				if def, ok := v.c.ctx.aliasDef(at.Name); ok && len(def.LifetimeParams) > 0 {
					v.found = true
				}
			}
		}
	}
	return !v.found
}

// elideDeclAs makes lt the lifetime that a declaration's body gives each position it leaves
// out, and returns a function that restores the elision in force before the call. A nil lt
// makes the elision elideStatic.
func (c *checker) elideDeclAs(lt soltype.Lifetime) (restore func()) {
	saved := c.declLt
	c.declLt = lt
	mode := elideStatic
	if lt != nil {
		mode = elideDecl
	}
	restoreMode := c.elideFuncsAs(mode)
	return func() {
		restoreMode()
		c.declLt = saved
	}
}

// elidedAliasLifetime returns the lifetime argument of a reference to an interface or a type
// alias that writes none. It is the one a function type written with no lifetime takes at the
// same position, with 'static written out.
func (c *checker) elidedAliasLifetime(lvl int) soltype.Lifetime {
	lt := c.elidedFuncLifetime(lvl)
	if lt == nil {
		return soltype.Static
	}
	if c.retLts != nil {
		c.tieToInputs(lt)
	}
	if v, ok := lt.(*soltype.LifetimeVar); ok && c.fnElision == elideFresh {
		if c.impliedLts == nil {
			c.impliedLts = set.NewSet[soltype.Lifetime]()
		}
		c.impliedLts.Add(v)
	}
	return lt
}
