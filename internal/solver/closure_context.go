package solver

import (
	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// A closure's context is the function type the closure flows into. It is one of these:
//   - the parameter type of the call argument the closure fills
//   - the annotation of the binding the closure initializes
//   - the type of the field or element the closure is stored into
//   - the written return type of the function the closure is returned from
//
// A context parameter type is the type the context gives the closure's parameter at one
// position. inferFunc binds an unannotated parameter at its context parameter type, so the
// body is checked against the type the parameter will receive.

// setClosureContext records ctx as the context of e when e is a function expression. ctx is a
// function type, read through a borrow and an alias. Nothing is recorded when ctx is nil, is
// not a function type, or gives none of e's parameters a settled type.
func (c *checker) setClosureContext(e ast.Expr, ctx soltype.Type) {
	fe, ok := e.(*ast.FuncExpr)
	if !ok || ctx == nil {
		return
	}
	fn, ok := c.contextFuncType(ctx)
	if !ok {
		return
	}
	// The context's fresh lifetimes belong to the closure, so its mark comes before them.
	c.markLifetimes(fe)
	c.setContextParamTypes(fe, c.contextParamTypes(fn, len(fe.Params), nil))
}

// setContextParamTypes records `types` as the context parameter types of fe, one per parameter
// of fe and nil where the context gives that parameter none. Nothing is recorded when every
// entry is nil.
func (c *checker) setContextParamTypes(fe *ast.FuncExpr, types []soltype.Type) {
	for _, t := range types {
		if t == nil {
			continue
		}
		if c.closureContexts == nil {
			c.closureContexts = map[*ast.FuncExpr][]soltype.Type{}
		}
		c.closureContexts[fe] = types
		return
	}
}

// takeContextParamTypes returns the context parameter types recorded for `node` and removes
// them, so a later inference of the same node starts without them. It returns nil when `node`
// is not a function expression or has none recorded.
func (c *checker) takeContextParamTypes(node ast.Node) []soltype.Type {
	fe, ok := node.(*ast.FuncExpr)
	if !ok {
		return nil
	}
	types, ok := c.closureContexts[fe]
	if !ok {
		return nil
	}
	delete(c.closureContexts, fe)
	return types
}

// contextFuncType returns t as a function type, reading through a borrow and an alias. It
// returns false for any other type, an inference variable included.
func (c *checker) contextFuncType(t soltype.Type) (*soltype.FuncType, bool) {
	fn, ok := c.ctx.expandedCarrier(soltype.CarrierOf(t)).(*soltype.FuncType)
	return fn, ok
}

// contextParamTypes returns the settled type fn gives each of a closure's n parameters. `shared`
// holds the inference variables that something other than the closure can still give a lower
// bound, and may be nil. An entry is nil in these cases:
//   - fn has no plain parameter at that position.
//   - The type holds a variable in `shared`, whose lower bounds are not yet all it will hold.
//   - The type holds one of fn's own type parameters or named lifetime parameters, which only a
//     check of the closure against fn may choose. An elided lifetime parameter is replaced by a
//     fresh lifetime instead, which that check relates to fn's.
//   - settledContextType cannot read the type.
func (c *checker) contextParamTypes(fn *soltype.FuncType, n int, shared set.Set[*soltype.TypeVarType]) []soltype.Type {
	fn = c.ctx.freshenElidedLifetimes(fn)
	types := make([]soltype.Type, n)
	for i := 0; i < n && i < len(fn.Params); i++ {
		if fn.Params[i].Rest {
			break
		}
		if namesLifetimeParam(fn, fn.Params[i].Type) || holdsVarOf(fn.Params[i].Type, fn, shared) {
			continue
		}
		if t, ok := c.settledContextType(fn.Params[i].Type); ok {
			types[i] = t
		}
	}
	return types
}

// namesLifetimeParam reports whether t holds a borrow at one of fn's lifetime parameters.
func namesLifetimeParam(fn *soltype.FuncType, t soltype.Type) bool {
	if len(fn.LifetimeParams) == 0 {
		return false
	}
	params := set.NewSet[*soltype.LifetimeVar]()
	for _, lp := range fn.LifetimeParams {
		params.Add(lp.Var)
	}
	for _, lt := range collectLifetimes(t, true) {
		if params.Contains(lt) {
			return true
		}
	}
	return false
}

// holdsVarOf reports whether t holds a variable in `shared` or one of fn's own type parameters.
func holdsVarOf(t soltype.Type, fn *soltype.FuncType, shared set.Set[*soltype.TypeVarType]) bool {
	for _, v := range typeVarsIn(t) {
		if shared.Contains(v) {
			return true
		}
		for _, tp := range fn.TypeParams {
			if tp.Var == v {
				return true
			}
		}
	}
	return false
}

// typeVarSet returns every type variable reachable from ts, as typeVarsIn reads them.
func typeVarSet(ts ...soltype.Type) set.Set[*soltype.TypeVarType] {
	vars := set.NewSet[*soltype.TypeVarType]()
	for _, t := range ts {
		if t == nil {
			continue
		}
		for _, v := range typeVarsIn(t) {
			vars.Add(v)
		}
	}
	return vars
}

// settledContextType returns t with each inference variable in it replaced by the join of its
// lower bounds and each type operator reduced, as `keyof α` reduces to `"x" | "y"` for an α
// bounded below by `{x: number, y: number}`. It returns false when a variable remains, which
// happens for a variable boundValueType cannot read. A rigid type parameter is not an inference
// variable and stays in place.
func (c *checker) settledContextType(t soltype.Type) (soltype.Type, bool) {
	if !hasInferenceVar(t) {
		return t, true
	}
	sub := &lowerBoundSubst{c: c}
	substituted := t.Accept(sub, soltype.Positive)
	if sub.unread {
		return nil, false
	}
	reduced := substituted.Accept(&levelReducer{eval: newTypeEvaluator(c.ctx, newSeenPairs())}, soltype.Positive)
	if hasInferenceVar(reduced) || c.ctx.containsResidualOp(reduced) {
		return nil, false
	}
	return reduced, true
}

// hasInferenceVar reports whether t holds a type variable that is not a rigid type parameter.
func hasInferenceVar(t soltype.Type) bool {
	for _, v := range typeVarsIn(t) {
		if v.Rigid == nil {
			return true
		}
	}
	return false
}

// overloadContextParamTypes returns the context parameter types the arms of b give the closure
// argument at position i of a call with n arguments, for a closure of m parameters. Only the
// arms that accept n arguments count. A parameter gets a type only when every such arm gives
// it a type holding no variable of the arm and all of those types are equal. Any other
// parameter gets nil. An arm is read without instantiating it, so a variable in it is one the
// arm quantifies or captures. The lower bounds such a variable has say nothing about this
// call's arguments.
func (c *checker) overloadContextParamTypes(b ValueBinding, n, i, m int) []soltype.Type {
	var agreed []soltype.Type
	for _, s := range b.Schemes {
		arm, ok := schemeFuncType(s)
		if !ok || n < requiredCount(arm) || (!hasRest(arm) && n > len(arm.Params)) {
			continue
		}
		var types []soltype.Type
		if i < len(arm.Params) && !arm.Params[i].Rest {
			if fn, ok := c.contextFuncType(arm.Params[i].Type); ok {
				types = c.contextParamTypes(fn, m, typeVarSet(arm))
			}
		}
		if types == nil {
			return nil
		}
		if agreed == nil {
			agreed = types
			continue
		}
		for j := range agreed {
			if agreed[j] != nil && (types[j] == nil || !c.sameType(agreed[j], types[j])) {
				agreed[j] = nil
			}
		}
	}
	return agreed
}

// schemeFuncType returns the function type s describes without instantiating it.
func schemeFuncType(s TypeScheme) (*soltype.FuncType, bool) {
	switch s := s.(type) {
	case *MonoScheme:
		fn, ok := s.Ty.(*soltype.FuncType)
		return fn, ok
	case *PolyScheme:
		fn, ok := s.Body.(*soltype.FuncType)
		return fn, ok
	}
	return nil, false
}

// sameType reports whether a and b are each a subtype of the other.
func (c *checker) sameType(a, b soltype.Type) bool {
	return len(c.ctx.trialUnderProbe(a, b)) == 0 && len(c.ctx.trialUnderProbe(b, a)) == 0
}

// setArgClosureContexts records the context of each function expression among e's arguments.
// A single signature gives a closure argument the parameter types of the callback type at the
// argument's position. An overload set gives it the parameter types its arms agree on, as
// overloadContextParamTypes computes. An argument `preset` holds is not inferred, so it gets
// no context.
func (c *checker) setArgClosureContexts(e *ast.CallExpr, target callTarget, preset map[ast.Expr]soltype.Type) {
	for i, a := range e.Args {
		fe, ok := a.(*ast.FuncExpr)
		if !ok {
			continue
		}
		if _, isPreset := preset[a]; isPreset {
			continue
		}
		// The context's fresh lifetimes belong to the closure, so its mark comes before them.
		c.markLifetimes(fe)
		switch {
		case target.overloads != nil:
			c.setContextParamTypes(fe, c.overloadContextParamTypes(*target.overloads, len(e.Args), i, len(fe.Params)))
		case target.fn != nil && i < len(target.fn.Params) && !target.fn.Params[i].Rest:
			slot, ok := c.contextFuncType(target.fn.Params[i].Type)
			if !ok {
				continue
			}
			// Another argument fills a variable in another parameter, and the closure's own
			// result fills one in `slot`'s return or throws. Either can add a lower bound
			// after the body is checked, so a parameter type holding such a variable is left
			// to the check of the closure against `slot`.
			others := []soltype.Type{slot.Ret, slot.Throws}
			for j, p := range target.fn.Params {
				if j != i {
					others = append(others, p.Type)
				}
			}
			c.setContextParamTypes(fe, c.contextParamTypes(slot, len(fe.Params), typeVarSet(others...)))
		}
	}
}

// declaredPlaceType returns the type the place e names was declared with, read without
// inferring e. A name reads its binding's type when the binding has one scheme that quantifies
// nothing. A member read and a constant-string index read the declared field of the object's
// type, and any other index of an `Array` reads its element type. It returns false for every
// other expression, for a binding whose type is still being inferred, and for a type it cannot
// read a field or element off.
func (c *checker) declaredPlaceType(scope *Scope, e ast.Expr) (soltype.Type, bool) {
	switch e := e.(type) {
	case *ast.IdentExpr:
		b, found := c.lookupValueBinding(scope, e.Name)
		if !found || len(b.Schemes) != 1 {
			return nil, false
		}
		switch s := b.Schemes[0].(type) {
		case *MonoScheme:
			return s.Ty, true
		case *PolyScheme:
			// A scheme with no inference variable quantifies nothing, so every read of the
			// binding has its body's type.
			if !hasInferenceVar(s.Body) {
				return s.Body, true
			}
		}
		return nil, false
	case *ast.MemberExpr:
		if e.Prop == nil || e.OptChain {
			return nil, false
		}
		return c.declaredFieldType(scope, e.Object, e.Prop.Name)
	case *ast.IndexExpr:
		if e.OptChain {
			return nil, false
		}
		if name, ok := constStringKey(e.Index); ok {
			return c.declaredFieldType(scope, e.Object, name)
		}
		obj, ok := c.declaredPlaceType(scope, e.Object)
		if !ok {
			return nil, false
		}
		return c.ctx.arrayElem(c.memberCarrier(soltype.CarrierOf(obj)))
	}
	return nil, false
}

// declaredFieldType returns the declared type of the field `name` on the type the place obj
// was declared with, as declaredPlaceType reads it.
func (c *checker) declaredFieldType(scope *Scope, obj ast.Expr, name string) (soltype.Type, bool) {
	t, ok := c.declaredPlaceType(scope, obj)
	if !ok {
		return nil, false
	}
	prop, ok := c.declaredField(t, name)
	if !ok {
		return nil, false
	}
	return prop.Type, true
}
