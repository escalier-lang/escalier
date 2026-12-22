package solver

import (
	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/printer"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// pendingParamType is one unannotated closure parameter waiting for checkParamTypes. v is the
// variable inferFunc minted for the parameter's type.
type pendingParamType struct {
	closure *ast.FuncExpr
	param   *ast.Param
	pat     ast.Pat
	v       *soltype.TypeVarType
}

// queueParamTypeCheck queues one unannotated parameter of the closure fe for checkParamTypes.
// A queued entry is rolled back with the probe that recorded it, as queueReturnCheck's is.
func (c *checker) queueParamTypeCheck(fe *ast.FuncExpr, p *ast.Param, pat ast.Pat, v *soltype.TypeVarType) {
	if probe := c.ctx.probe; probe != nil {
		queueLen := len(c.pendingParamTypes)
		probe.onRollback(func() { c.pendingParamTypes = c.pendingParamTypes[:queueLen] })
	}
	c.pendingParamTypes = append(c.pendingParamTypes, pendingParamType{closure: fe, param: p, pat: pat, v: v})
}

// checkParamTypes reports each queued closure parameter that no context gave a type, and clears
// the queue so a later group starts empty. It runs once every constraint of the component has
// run. lvl is the level the component's bindings generalize at.
//
// A context types a parameter through the constraint that checks the closure against the
// function type it flows into. Parameters are contravariant, so that constraint makes the
// context's parameter type a lower bound of the parameter's variable. The body's uses of the
// parameter only add upper bounds, so a variable with no lower bound got its type from nowhere
// but the body, unless the check ran under a probe that rolled its bounds back.
func (c *checker) checkParamTypes(lvl int) {
	pending := c.pendingParamTypes
	c.pendingParamTypes = nil
	// A closure is checked against its context in the component that infers it, so the
	// record of those checks is read here and then dropped.
	checked := c.ctx.checkedFuncs
	c.ctx.checkedFuncs = nil
	for _, p := range pending {
		if len(p.v.LowerBounds) > 0 {
			continue
		}
		// A check against a generic function type runs under a probe, which rolls the bound
		// it gave the parameter back, so the closure's own function type records the check.
		if ft, ok := c.info.TypeOf(p.closure).(*soltype.FuncType); ok && checked.Contains(ft) {
			continue
		}
		name := writtenParamName(p.pat)
		err := &MissingParamTypeError{Param: p.param, Name: name}
		if shown := c.info.TypeOf(p.pat); shown != nil {
			if inferred := coalesce(shown, soltype.Negative); writable(inferred) {
				err.Suggestion = name + ": " + soltype.PrintAsScheme(inferred)
			}
		}
		c.report(err)
		// A variable above lvl becomes a type parameter when the binding generalizes, and each
		// use instantiates a fresh copy, so no later component can decide it. In
		// `val got = fn (mut o) { o.f = fn (k) { return k } }`, `k` stays the type parameter
		// of `got`'s scheme.
		if p.v.Level > lvl {
			continue
		}
		// A variable at lvl or below is shared by every use, as one minted for a module-level
		// `var` is. It recovers as `unknown`, so a later component that uses the closure, such
		// as a function that assigns the `var`, checks against `unknown` rather than deciding
		// the parameter's type. What pinning raises in the closure's own body is a consequence
		// of the error reported above, so it is dropped.
		c.ctx.constrain(&soltype.UnknownType{}, p.v, newSeenPairs(), false)
	}
}

// writable reports whether t is a type to suggest writing as a parameter's annotation. A type
// variable has no written form. `unknown` is what a variable the body left unconstrained
// coalesces to, and writing it would give up the type a caller passes, so it is not suggested.
func writable(t soltype.Type) bool {
	finder := &unwritableFinder{}
	t.Accept(finder, soltype.Positive)
	return !finder.found
}

// unwritableFinder records whether a type holds a type variable or `unknown`.
type unwritableFinder struct {
	found bool
}

func (v *unwritableFinder) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	switch t.(type) {
	case *soltype.TypeVarType, *soltype.UnknownType:
		v.found = true
	}
	return soltype.EnterResult{}
}

func (v *unwritableFinder) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// MissingParamTypeError reports a parameter with no annotation and no type to take in its place:
// a closure parameter that nothing the closure flows into gives a type, or, when Declared is set,
// a parameter of a function declaration or class member. Param is the parameter, which the error blames. Name is its pattern as
// the source writes it. Suggestion is the annotation to write, or empty when the checker has no
// type it can write.
type MissingParamTypeError struct {
	Param      *ast.Param
	Name       string
	Suggestion string
	// Declared reports that the parameter belongs to a function declaration or class member,
	// which no context types.
	Declared bool
}

func (*MissingParamTypeError) isSolverError()        {}
func (e *MissingParamTypeError) Span() ast.Span      { return e.Param.Span() }
func (e *MissingParamTypeError) Related() []ast.Span { return nil }
func (e *MissingParamTypeError) Message() string {
	if e.Declared {
		return "parameter '" + e.Name + "' has no type; write its type"
	}
	msg := "parameter '" + e.Name + "' has no type, and nothing the closure flows into supplies one"
	if e.Suggestion == "" {
		return msg + "; write its type"
	}
	return msg + "; write `" + e.Suggestion + "`"
}

// writtenParamName returns pat as the source writes it, without its default.
func writtenParamName(pat ast.Pat) string {
	if ip, ok := pat.(*ast.IdentPat); ok && ip.Default != nil {
		bare := *ip
		bare.Default = nil
		pat = &bare
	}
	name, _ := printer.Print(pat, printer.DefaultOptions())
	return name
}

// signatureCheckCovers reports whether the missing signature check examines node's
// signature, which it does for a function declaration and for a class method, getter or
// setter, each with a body.
func signatureCheckCovers(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.FuncDecl:
		return n.Body != nil
	case *ast.FuncExpr:
		return n.Body != nil
	}
	return false
}
