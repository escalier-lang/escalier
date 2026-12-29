package soltype

import "fmt"

// EnterResult controls traversal after EnterType.
//
// A non-nil Type replaces the node: with SkipChildren=false it becomes the basis
// for the structural rebuild (its children are walked, so it MUST be the same
// concrete kind), with SkipChildren=true it is handed straight to ExitType without
// descending (and may be ANY kind). A nil Type keeps the node.
type EnterResult struct {
	Type         Type // nil = keep the node; non-nil = replace it
	SkipChildren bool // true = skip the structural rebuild, go straight to ExitType
}

// TypeVisitor is a polarity-threading rewriting visitor over soltype.Type. It
// carries Polarity, and Accept flips it on contravariant
// positions (function parameters) so variance knowledge lives in ONE place rather
// than being re-spelled in every type→type transform (coalesce / extrude /
// freshenAbove). EnterType fires before child traversal — it may prune, replace,
// or take over the recursion via SkipChildren (the var node's bounds are a side
// graph, not tree children, so each transform handles TypeVarType itself in
// EnterType). ExitType fires after, bottom-up, as a function of the
// already-rewritten children.
type TypeVisitor interface {
	EnterType(t Type, pol Polarity) EnterResult
	ExitType(t Type, pol Polarity) Type
}

// Accept methods rebuild structural nodes IDENTITY-PRESERVINGLY: a fresh node is
// allocated only when a child actually changed; an unchanged subtree keeps its
// pointer (no needless allocation, and identity-keyed caches / seen-sets stay
// valid across a walk). The structural arms copy the child slice on first change
// (copy-on-write) so the original is never mutated.

// acceptLeaf handles a childless node (atoms, and TypeVarType — whose bounds are a
// side graph the transforms walk themselves in EnterType): EnterType may replace
// it, then ExitType finalizes. SkipChildren is irrelevant — there are no children.
func acceptLeaf(t Type, v TypeVisitor, pol Polarity) Type {
	cur := t
	if e := v.EnterType(t, pol); e.Type != nil {
		cur = e.Type
	}
	return v.ExitType(cur, pol)
}

// skipReplace resolves the node a SkipChildren EnterResult hands to ExitType: the
// replacement when one was given, else the original. No structural rebuild follows,
// so the replacement may be ANY kind (e.g. coalesce inlining a var to a union) —
// the same-kind requirement the descend path enforces does not apply here.
func skipReplace(t Type, e EnterResult) Type {
	if e.Type != nil {
		return e.Type
	}
	return t
}

// descendReplacement resolves the node the descend path rebuilds children from: the
// EnterType replacement when one was given, else the original. Because the children
// are walked with this node's child structure, a replacement MUST be the same
// concrete kind; a different-kind replacement under SkipChildren=false is a visitor
// contract violation, reported with a clear message rather than a bare
// type-assertion fault. (Use SkipChildren=true to replace with a different kind.)
func descendReplacement[T Type](original T, e EnterResult) T {
	if e.Type == nil {
		return original
	}
	repl, ok := e.Type.(T)
	if !ok {
		panic(fmt.Sprintf("soltype.Accept: EnterType replaced %T with %T under "+
			"SkipChildren=false; a same-kind replacement is required to descend "+
			"(set SkipChildren=true to replace with a different kind)", original, e.Type))
	}
	return repl
}

func (t *TypeVarType) Accept(v TypeVisitor, pol Polarity) Type   { return acceptLeaf(t, v, pol) }
func (t *PrimType) Accept(v TypeVisitor, pol Polarity) Type      { return acceptLeaf(t, v, pol) }
func (t *LitType) Accept(v TypeVisitor, pol Polarity) Type       { return acceptLeaf(t, v, pol) }
func (t *NullType) Accept(v TypeVisitor, pol Polarity) Type      { return acceptLeaf(t, v, pol) }
func (t *UndefinedType) Accept(v TypeVisitor, pol Polarity) Type { return acceptLeaf(t, v, pol) }
func (t *NeverType) Accept(v TypeVisitor, pol Polarity) Type     { return acceptLeaf(t, v, pol) }
func (t *UnknownType) Accept(v TypeVisitor, pol Polarity) Type   { return acceptLeaf(t, v, pol) }
func (t *ErrorType) Accept(v TypeVisitor, pol Polarity) Type     { return acceptLeaf(t, v, pol) }
func (t *FunctionTopType) Accept(v TypeVisitor, pol Polarity) Type {
	return acceptLeaf(t, v, pol)
}
func (t *SkolemType) Accept(v TypeVisitor, pol Polarity) Type    { return acceptLeaf(t, v, pol) }
func (t *InferType) Accept(v TypeVisitor, pol Polarity) Type     { return acceptLeaf(t, v, pol) }
func (t *MappedKeyType) Accept(v TypeVisitor, pol Polarity) Type { return acceptLeaf(t, v, pol) }

func (t *UniqueSymbolType) Accept(v TypeVisitor, pol Polarity) Type { return acceptLeaf(t, v, pol) }

func (t *RecursiveVarType) Accept(v TypeVisitor, pol Polarity) Type { return acceptLeaf(t, v, pol) }

func (t *FuncType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	tparams, tpChanged := acceptTypeParams(cur.TypeParams, v, pol)
	self, selfChanged := acceptSelfParam(cur.SelfParam, v, pol) // receiver contravariant
	params, changed := acceptParams(cur.Params, v, pol)         // params contravariant
	ret := cur.Ret.Accept(v, pol)                               // return covariant
	// The throws type is the exceptional exit, so it walks at the same polarity as the
	// return. A nil Throws is the `never` shorthand and has nothing to walk.
	throws := cur.Throws
	if throws != nil {
		throws = throws.Accept(v, pol)
	}
	out := cur
	if tpChanged || selfChanged || changed || ret != cur.Ret || throws != cur.Throws {
		// LifetimeParams and Lt carry through unchanged here, because Accept never walks a
		// lifetime. A lifetime-aware visitor freshens them in its EnterType, replacing
		// the whole FuncType before this rebuild, so cur already holds the freshened
		// params.
		out = &FuncType{SelfParam: self, Params: params, Ret: ret, Throws: throws, Inexact: cur.Inexact, TypeParams: tparams, LifetimeParams: cur.LifetimeParams, Lt: cur.Lt, ElidedIn: cur.ElidedIn}
	}
	return v.ExitType(out, pol)
}

// acceptAccessorLifetime returns lt, the lifetime of a getter or a setter, as v rewrites it.
// v visits it as the lifetime of an AccessorLifetime function, since a visitor rewrites a
// lifetime only while entering or leaving the type that carries it. A nil lt is not visited.
func acceptAccessorLifetime(lt Lifetime, v TypeVisitor, pol Polarity) Lifetime {
	if lt == nil {
		return nil
	}
	if ft, ok := AccessorLifetime(lt).Accept(v, pol).(*FuncType); ok {
		return ft.Lt
	}
	return lt
}

// acceptSelfParam walks a method's receiver type contravariantly, like an ordinary
// parameter, and returns the original *FuncParam when its type did not change. A nil
// receiver passes through unchanged, since a static method or plain function has none.
func acceptSelfParam(sp *FuncParam, v TypeVisitor, pol Polarity) (*FuncParam, bool) {
	if sp == nil {
		return nil, false
	}
	pt := sp.Type.Accept(v, pol.Flip())
	if pt == sp.Type {
		return sp, false
	}
	return &FuncParam{Pattern: sp.Pattern, Type: pt, Optional: sp.Optional, Rest: sp.Rest, Moved: sp.Moved}, true
}

func (t *TupleType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	elems, changed := acceptTypes(cur.Elems, v, pol) // covariant
	out := cur
	if changed {
		out = &TupleType{Elems: elems, Inexact: cur.Inexact}
	}
	return v.ExitType(out, pol)
}

func (t *ObjectType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	elems, changed := acceptObjElems(cur.Elems, v, pol) // covariant
	out := cur
	if changed {
		out = &ObjectType{Elems: elems, Inexact: cur.Inexact, Class: cur.Class}
	}
	return v.ExitType(out, pol)
}

func (t *GeneratorType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	yield := cur.Yield.Accept(v, pol)      // covariant, what the generator produces
	ret := cur.Ret.Accept(v, pol)          // covariant, like a function's return
	next := cur.Next.Accept(v, pol.Flip()) // contravariant, the value `next(v)` sends in
	// The raise is an exit, so it walks at the same polarity as the return. A nil Throws
	// is the `never` shorthand and has nothing to walk.
	throws := cur.Throws
	if throws != nil {
		throws = throws.Accept(v, pol)
	}
	out := cur
	if yield != cur.Yield || ret != cur.Ret || next != cur.Next || throws != cur.Throws {
		out = &GeneratorType{Yield: yield, Ret: ret, Next: next, Throws: throws, Async: cur.Async}
	}
	return v.ExitType(out, pol)
}

func (t *KeyofType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The operand walks in the current polarity, a single-child covariant visit. The
	// residual is inert in M9 PR1a — the visit rebuilds it around a rewritten operand
	// without reducing the operator, so extrude/coalesce/freshenAbove carry `keyof T`
	// through untouched. The evaluator's reduction lands in PR1b.
	operand := cur.Operand.Accept(v, pol)
	out := cur
	if operand != cur.Operand {
		out = &KeyofType{Operand: operand, Inexact: cur.Inexact}
	}
	return v.ExitType(out, pol)
}

func (t *IndexType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// Both operands walk in the current polarity, the two-child analogue of KeyofType's
	// single covariant visit. The residual is inert — the visit rebuilds it around
	// rewritten operands without reducing the access, so extrude/coalesce/freshenAbove
	// carry `T[K]` through untouched.
	target := cur.Target.Accept(v, pol)
	index := cur.Index.Accept(v, pol)
	out := cur
	if target != cur.Target || index != cur.Index {
		out = &IndexType{Target: target, Index: index, Inexact: cur.Inexact}
	}
	return v.ExitType(out, pol)
}

func (t *TypeofType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The resolved value type walks in the current polarity, the same single-child covariant
	// visit KeyofType uses. The query is inert: the visit rebuilds it around a rewritten Ty
	// without resolving it, so extrude/coalesce/freshenAbove carry `typeof x` through untouched
	// and it still renders under its Ident.
	ty := cur.Ty.Accept(v, pol)
	out := cur
	if ty != cur.Ty {
		out = &TypeofType{Ident: cur.Ident, Ty: ty}
	}
	return v.ExitType(out, pol)
}

func (t *CondType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// All four operands walk in the current polarity, the four-child analogue of KeyofType's
	// single covariant visit. The residual is inert — the visit rebuilds it around rewritten
	// operands without deciding the branch, so extrude/coalesce/freshenAbove carry the whole
	// conditional through untouched.
	check := cur.Check.Accept(v, pol)
	extends := cur.Extends.Accept(v, pol)
	then := cur.Then.Accept(v, pol)
	els := cur.Else.Accept(v, pol)
	out := cur
	if check != cur.Check || extends != cur.Extends || then != cur.Then || els != cur.Else {
		out = &CondType{Check: check, Extends: extends, Then: then, Else: els, Distribute: cur.Distribute}
	}
	return v.ExitType(out, pol)
}

// acceptOptional walks an operand a node carries only when the source wrote it, returning the
// walked type and whether the visit replaced it. A nil operand stays nil and reports no change, so
// a caller rebuilds only when a present operand was rewritten.
func acceptOptional(t Type, v TypeVisitor, pol Polarity) (Type, bool) {
	if t == nil {
		return nil, false
	}
	out := t.Accept(v, pol)
	return out, out != t
}

func (t *RestSpreadType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The operand walks in the current polarity, the covariant visit a tuple element gets. The
	// spread is inert — the visit rebuilds it around a rewritten operand without splicing, so
	// extrude/coalesce/freshenAbove carry `...T` through untouched. The enclosing TupleType.Accept
	// walks this element like any other, so no separate spread-list traversal is needed.
	operand := cur.Operand.Accept(v, pol)
	out := cur
	if operand != cur.Operand {
		out = &RestSpreadType{Operand: operand}
	}
	return v.ExitType(out, pol)
}

func (t *RegexType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The group types walk in the current polarity, the way a template literal's
	// interpolations do. The pattern and its source carry through unchanged.
	types := make([]Type, len(cur.Groups))
	for i, group := range cur.Groups {
		types[i] = group.Type
	}
	rewritten, changed := acceptTypes(types, v, pol)
	out := cur
	if changed {
		groups := make([]RegexGroup, len(cur.Groups))
		for i, group := range cur.Groups {
			groups[i] = RegexGroup{Name: group.Name, Type: rewritten[i]}
		}
		out = &RegexType{Source: cur.Source, Pattern: cur.Pattern, Groups: groups}
	}
	return v.ExitType(out, pol)
}

func (t *TemplateLitType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The interpolations walk in the current polarity, the multi-child analogue of KeyofType's
	// single covariant visit. The residual is inert — the visit rebuilds it around rewritten
	// interpolations without reducing the template, so extrude/coalesce/freshenAbove carry
	// `on${T}` through untouched. The fixed string segments carry through unchanged.
	interps, changed := acceptTypes(cur.Interps, v, pol)
	out := cur
	if changed {
		out = &TemplateLitType{Quasis: cur.Quasis, Interps: interps}
	}
	return v.ExitType(out, pol)
}

func (t *StringIntrinsicType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The operand walks in the current polarity, the same single-child covariant visit KeyofType
	// uses. The residual is inert — the visit rebuilds it around a rewritten operand without
	// reducing the operator, so extrude/coalesce/freshenAbove carry `Uppercase<T>` through untouched.
	operand := cur.Operand.Accept(v, pol)
	out := cur
	if operand != cur.Operand {
		out = &StringIntrinsicType{Kind: cur.Kind, Operand: operand}
	}
	return v.ExitType(out, pol)
}

func (t *ExactnessType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The operand walks in the current polarity, the same single-child covariant visit KeyofType
	// uses. The residual is inert — the visit rebuilds it around a rewritten operand without
	// reducing the operator, so extrude/coalesce/freshenAbove carry `Exact<T>` through untouched.
	operand := cur.Operand.Accept(v, pol)
	out := cur
	if operand != cur.Operand {
		out = &ExactnessType{Kind: cur.Kind, Operand: operand}
	}
	return v.ExitType(out, pol)
}

func (t *RecursiveType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The body walks in the current polarity, a single-child covariant visit. A knot stands
	// for the type its body unfolds to, and unfolding introduces no variance flip. Binder is
	// the binding this node owns rather than a type to rewrite, so it carries through and
	// every reference to it inside the rewritten body stays bound to it. That split is how a
	// knot crosses a level boundary intact. extrude freshens the body's inference variables
	// and leaves the binder alone.
	body := cur.Body.Accept(v, pol)
	out := cur
	if body != cur.Body {
		out = &RecursiveType{Binder: cur.Binder, Body: body}
	}
	return v.ExitType(out, pol)
}

func (t *RefType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The inner is visited ONCE in the current polarity — the read view. When Mut,
	// the inner is also a write view (the contravariant constrain step in C2), but
	// the rewriting transforms visit it a single time and share fresh vars through
	// their own cache, exactly as the spike's extrude treated a Mut inner. The
	// lifetime is not a Type, so Accept never walks it; only the lifetime-aware
	// passes (D4) do.
	//
	// KNOWN GAP (D2): C2's constrain rule makes a Mut borrow's inner INVARIANT (it
	// adds both a read and a write constraint), but this single covariant visit means
	// extrude/freshenAbove wire an out-of-level inner var through only one bound
	// direction. This is inert today — no inference path mints a RefType, so extrude
	// never sees a real Mut borrow — and Accept is shared with coalesce, which WANTS a
	// single covariant visit, so the fix belongs in extrude/freshenAbove (not here)
	// once borrows originate (D2) and the case becomes reachable and testable.
	//
	// The OCCURRENCE-analysis half of this invariance is already handled separately,
	// not here: simplify.go's recordMutWriteView walks a Mut inner in the flipped
	// polarity for the occurrence and co-occurrence visitors, so a var written through
	// a mut field is retained as a type parameter rather than dropped (#737). That is a
	// record-only pass, so it can add the write view without the double visit coalesce
	// must avoid.
	inner := cur.Inner.Accept(v, pol)
	var out Type = cur
	if inner != cur.Inner {
		if ri, ok := inner.(RefInner); ok {
			out = &RefType{Mut: cur.Mut, Lt: cur.Lt, Inner: ri}
		} else {
			// The inner rewrote to a non-borrowable type — e.g. coalescing a borrowed
			// inference variable `mut β` whose β inlines to a union, never, or a
			// primitive. A borrow of a non-RefInner is meaningless: a `mut number` is a
			// JS no-op, exactly the degenerate case the RefInner set excludes. Peel the
			// wrapper and yield the bare inner, mirroring NewRef's collapse of the
			// (false, nil) cell.
			out = inner
		}
	}
	return v.ExitType(out, pol)
}

func (t *UnionType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	types, changed := acceptTypes(cur.Types, v, pol)
	out := cur
	if changed {
		out = &UnionType{Types: types}
	}
	return v.ExitType(out, pol)
}

func (t *IntersectionType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	types, changed := acceptTypes(cur.Types, v, pol)
	out := cur
	if changed {
		out = &IntersectionType{Types: types}
	}
	return v.ExitType(out, pol)
}

func (t *NegationType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// ~Inner shrinks as Inner grows, so the operand walks at the flipped polarity, the flip
	// acceptParams applies to a function's parameters. This is the only node that inverts,
	// and every rewriter rides on Accept, so the single flip here is what gives coalesce,
	// extrude, and freshenAbove their variance under a negation.
	inner := cur.Inner.Accept(v, pol.Flip())
	out := cur
	if inner != cur.Inner {
		out = &NegationType{Inner: inner}
	}
	return v.ExitType(out, pol)
}

func (t *ClassType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	args, changed := acceptTypes(cur.TypeArgs, v, pol) // type arguments covariant
	out := cur
	if changed {
		// Name and Final are the nominal identity, carried through unchanged.
		// LifetimeArgs and Lt are lifetimes, not Types, so Accept never walks them; a
		// lifetime-aware visitor freshens them in its EnterType, replacing the whole
		// ClassType before this rebuild, so cur already holds the freshened lifetimes.
		out = &ClassType{Name: cur.Name, TypeArgs: args, Defaults: cur.Defaults, LifetimeArgs: cur.LifetimeArgs, Lt: cur.Lt, Final: cur.Final, Variant: cur.Variant}
	}
	return v.ExitType(out, pol)
}

func (t *SelfType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	// The declaring class walks covariantly, the way a ClassType's own arguments do, so a
	// substitution or a freshening reaches the arguments a `Self` inside a generic class carries.
	// A visitor that replaces `Self` outright does so in its EnterType and skips this rebuild.
	class := cur.Class.Accept(v, pol)
	out := cur
	if class != Type(cur.Class) {
		ct, ok := class.(*ClassType)
		if !ok {
			// A visitor rewrote the declaring class into something that is not a class, so
			// there is no `Self` left to speak of. Hand back what the walk produced.
			return v.ExitType(class, pol)
		}
		out = &SelfType{Class: ct}
	}
	return v.ExitType(out, pol)
}

func (t *AliasType) Accept(v TypeVisitor, pol Polarity) Type {
	e := v.EnterType(t, pol)
	if e.SkipChildren {
		return v.ExitType(skipReplace(t, e), pol)
	}
	cur := descendReplacement(t, e)
	args, changed := acceptTypes(cur.TypeArgs, v, pol) // type arguments covariant
	out := cur
	if changed {
		// Name is the handle's identity, carried through unchanged. An alias is
		// transparent, so its arguments walk covariantly like a class's, and variance
		// is resolved by expansion at subtyping time rather than stored on the handle.
		// LifetimeArgs are lifetimes, not Types, so Accept never walks them; a
		// lifetime-aware visitor freshens them in its EnterType, replacing the whole
		// AliasType before this rebuild, so cur already holds the freshened lifetimes.
		out = &AliasType{Name: cur.Name, TypeArgs: args, Defaults: cur.Defaults, LifetimeArgs: cur.LifetimeArgs}
	}
	return v.ExitType(out, pol)
}

// acceptTypes walks each element covariantly, returning (originalSlice, false)
// when nothing changed and (copy-on-write slice, true) otherwise.
func acceptTypes(ts []Type, v TypeVisitor, pol Polarity) ([]Type, bool) {
	out := ts
	changed := false
	for i, el := range ts {
		ne := el.Accept(v, pol)
		if ne != el {
			if !changed {
				out = append([]Type(nil), ts...)
				changed = true
			}
			out[i] = ne
		}
	}
	return out, changed
}

// acceptParams walks each parameter's type CONTRAVARIANTLY (pol flipped),
// copy-on-write like acceptTypes: a changed param gets a fresh *FuncParam that keeps
// the Optional, Rest, and Moved markers, and unchanged params keep their pointer.
func acceptParams(ps []*FuncParam, v TypeVisitor, pol Polarity) ([]*FuncParam, bool) {
	out := ps
	changed := false
	for i, p := range ps {
		pt := p.Type.Accept(v, pol.Flip())
		if pt != p.Type {
			if !changed {
				out = append([]*FuncParam(nil), ps...)
				changed = true
			}
			out[i] = &FuncParam{Pattern: p.Pattern, Type: pt, Optional: p.Optional, Rest: p.Rest, Moved: p.Moved}
		}
	}
	return out, changed
}

// acceptTypeParams rewrites each type parameter's binding variable, its default, and its
// declared bounds, so a rewriting visitor copies all four. The main such visitor is
// freshenAbove. The binding variable is visited as a Type and must stay a *TypeVarType.
// freshenAbove replaces it with a fresh variable whose bounds it has already freshened, so
// the bounds carried on the variable ride along on the copy. The Constraint and LowerBound
// fields are the same types reachable through a second path, and they are rewritten here so
// the copy's fields and the copy's variable agree. The default is visited covariantly and
// may reference the variable or an earlier parameter, which Accept rewrites through the
// visitor's cache. Copy-on-write mirrors acceptParams. A changed parameter gets a fresh
// *TypeParam and unchanged ones keep their pointer.
func acceptTypeParams(tps []*TypeParam, v TypeVisitor, pol Polarity) ([]*TypeParam, bool) {
	out := tps
	changed := false
	for i, tp := range tps {
		nv := acceptTypeParamVar(tp.Var, v, pol)
		def := tp.Default
		if def != nil {
			def = def.Accept(v, pol)
		}
		cons := tp.UpperBound
		if cons != nil {
			cons = cons.Accept(v, pol)
		}
		lower := tp.LowerBound
		if lower != nil {
			lower = lower.Accept(v, pol)
		}
		if nv != tp.Var || def != tp.Default || cons != tp.UpperBound || lower != tp.LowerBound {
			if !changed {
				out = append([]*TypeParam(nil), tps...)
				changed = true
			}
			out[i] = &TypeParam{Name: tp.Name, Var: nv, Default: def, UpperBound: cons, LowerBound: lower}
		}
	}
	return out, changed
}

// acceptTypeParamVar visits a type parameter's binding variable and requires the result
// to stay a *TypeVarType, since the TypeParams slot can hold only a variable. freshenAbove
// meets this contract: it rewrites a variable to a fresh variable. A visitor that instead
// inlines a variable to a non-variable form, such as the display coalescer, must skip a
// type parameter's binder before rewriting a generic function. Otherwise it trips this
// guard, which fails loudly rather than desyncing the binder from its uses in the params
// and return.
func acceptTypeParamVar(tv *TypeVarType, v TypeVisitor, pol Polarity) *TypeVarType {
	nt := tv.Accept(v, pol)
	nv, ok := nt.(*TypeVarType)
	if !ok {
		panic(fmt.Sprintf("soltype.Accept: a FuncType type parameter rewrote to %T, "+
			"not *TypeVarType; a bound parameter must stay a variable", nt))
	}
	return nv
}

// acceptObjElems walks each member, copy-on-write like acceptParams: a member
// whose type changed gets a fresh element, unchanged members keep their pointer.
// Each kind threads polarity by its variance — a property or getter reads
// covariantly, a setter writes contravariantly, and a method delegates to
// FuncType.Accept, which flips polarity on its own parameters.
func acceptObjElems(es []ObjTypeElem, v TypeVisitor, pol Polarity) ([]ObjTypeElem, bool) {
	out := es
	changed := false
	for i, e := range es {
		ne := AcceptObjElem(e, v, pol)
		if ne != e {
			if !changed {
				out = append([]ObjTypeElem(nil), es...)
				changed = true
			}
			out[i] = ne
		}
	}
	return out, changed
}

// AcceptObjElem rewrites one object member through the visitor, returning the original
// pointer when no child changed and threading polarity by the member's variance, as
// acceptObjElems does for a whole member list. It is exported so a caller projecting a
// single member can reuse this logic without wrapping the member in an ObjectType. It
// panics on an unknown element kind, matching AsProperty.
func AcceptObjElem(e ObjTypeElem, v TypeVisitor, pol Polarity) ObjTypeElem {
	switch e := e.(type) {
	case *PropertyElem:
		pt := e.Type.Accept(v, pol) // covariant read
		if pt == e.Type {
			return e
		}
		return &PropertyElem{Name: e.Name, Type: pt, Optional: e.Optional, Readonly: e.Readonly}
	case *MappedElem:
		// Every operand walks in the current polarity, the many-child analogue of CondType's
		// four-child visit. The member is inert — the visit rebuilds it around rewritten operands
		// without emitting any field, so extrude/coalesce/freshenAbove carry the whole mapped member
		// through untouched. Key is the binding this member owns, not a type to rewrite, so it
		// carries through.
		keys := e.Keys.Accept(v, pol)
		value := e.Value.Accept(v, pol)
		name, nameChanged := acceptOptional(e.Name, v, pol)
		check, checkChanged := acceptOptional(e.Check, v, pol)
		extends, extendsChanged := acceptOptional(e.Extends, v, pol)
		if keys == e.Keys && value == e.Value && !nameChanged && !checkChanged && !extendsChanged {
			return e
		}
		return &MappedElem{
			Key:      e.Key,
			Keys:     keys,
			Value:    value,
			Name:     name,
			Check:    check,
			Extends:  extends,
			Optional: e.Optional,
			Readonly: e.Readonly,
		}
	case *GetterElem:
		self, selfChanged := acceptSelfParam(e.SelfParam, v, pol) // receiver contravariant
		rt := e.Type.Accept(v, pol)                               // covariant read
		// A nil Throws is the `never` shorthand and has nothing to walk, the same way
		// FuncType's visit leaves its own nil throws position alone.
		throws := e.Throws
		if throws != nil {
			throws = throws.Accept(v, pol) // covariant, like the read
		}
		lt := acceptAccessorLifetime(e.Lt, v, pol)
		if !selfChanged && rt == e.Type && throws == e.Throws && lt == e.Lt {
			return e
		}
		return &GetterElem{Name: e.Name, SelfParam: self, Type: rt, Throws: throws, Lt: lt}
	case *SetterElem:
		self, selfChanged := acceptSelfParam(e.SelfParam, v, pol) // receiver contravariant
		pt := e.Param.Type.Accept(v, pol.Flip())                  // contravariant write
		throws := e.Throws
		if throws != nil {
			throws = throws.Accept(v, pol) // covariant, unlike the written value
		}
		lt := acceptAccessorLifetime(e.Lt, v, pol)
		if !selfChanged && pt == e.Param.Type && throws == e.Throws && lt == e.Lt {
			return e
		}
		return &SetterElem{Name: e.Name, SelfParam: self, Param: e.Param.WithType(pt), Throws: throws, Lt: lt}
	case *MethodElem:
		sigs, changed := acceptSignatures(e.Signatures, v, pol)
		if !changed {
			return e
		}
		return &MethodElem{Name: e.Name, Signatures: sigs, Static: e.Static, Optional: e.Optional}
	case *ConstructorElem:
		sigs, changed := acceptSignatures(e.Signatures, v, pol) // params contravariant, via FuncType.Accept
		if !changed {
			return e
		}
		return &ConstructorElem{Signatures: sigs}
	case *CallableElem:
		sigs, changed := acceptSignatures(e.Signatures, v, pol)
		if !changed {
			return e
		}
		return &CallableElem{Signatures: sigs}
	case *SpreadElem:
		// The operand walks in the current polarity, the covariant visit KeyofType applies to its
		// single operand. The spread is inert — the visit rebuilds it around a rewritten operand
		// without merging, so extrude/coalesce/freshenAbove carry `...A` through untouched.
		ty := e.Type.Accept(v, pol)
		if ty == e.Type {
			return e
		}
		return &SpreadElem{Type: ty}
	}
	panic(fmt.Sprintf("AcceptObjElem: unhandled ObjTypeElem %T", e))
}

// acceptSignatures walks each signature of a method's overload set through
// FuncType.Accept, copy-on-write like acceptObjElems. A signature is always a
// FuncType and FuncType.Accept rewrites it to a FuncType, so a non-FuncType result
// is a visitor-contract violation and panics with a clear message.
func acceptSignatures(sigs []*FuncType, v TypeVisitor, pol Polarity) ([]*FuncType, bool) {
	out := sigs
	changed := false
	for i, sig := range sigs {
		ns := sig.Accept(v, pol)
		if ns == sig {
			continue
		}
		nf, ok := ns.(*FuncType)
		if !ok {
			panic(fmt.Sprintf("acceptSignatures: method signature rewrote to non-FuncType %T", ns))
		}
		if !changed {
			out = append([]*FuncType(nil), sigs...)
			changed = true
		}
		out[i] = nf
	}
	return out, changed
}

// HasTypeVar reports whether t contains any TypeVarType in its structure.
// It drives the shared TypeVisitor so every kind that participates in Accept
// participates here, with no parallel switch to keep in sync as new kinds land.
// The visitor sets found on the first TypeVarType it sees and returns
// SkipChildren so the walk short-circuits.
func HasTypeVar(t Type) bool {
	s := &typeVarSeeker{}
	t.Accept(s, Positive)
	return s.found
}

// typeVarSeeker is the read-only TypeVisitor that backs HasTypeVar. It rewrites
// nothing. EnterType returns SkipChildren once it has seen a TypeVarType so
// later sibling subtrees are not walked.
type typeVarSeeker struct{ found bool }

func (s *typeVarSeeker) EnterType(t Type, _ Polarity) EnterResult {
	if s.found {
		return EnterResult{SkipChildren: true}
	}
	if _, ok := t.(*TypeVarType); ok {
		s.found = true
		return EnterResult{SkipChildren: true}
	}
	return EnterResult{}
}

func (s *typeVarSeeker) ExitType(t Type, _ Polarity) Type { return t }

// HasLifetimeVar reports whether t contains any LifetimeVar in a borrow's
// lifetime slot, the lifetime-sort twin of HasTypeVar. It reuses freeLifetimeVars.
func HasLifetimeVar(t Type) bool {
	return len(freeLifetimeVars(t)) > 0
}
