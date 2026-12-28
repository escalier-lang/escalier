package soltype

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/escalier-lang/escalier/internal/set"
)

// Precedence levels for type operators, matching the Escalier parser.
// Higher values bind more tightly. precPrefix covers the
// prefix forms — the `mut`/lifetime borrow prefix (RefType) and the `keyof` operator
// (KeyofType); the `...T` spread prefix lands with tuple/object spread types.
const (
	precFunc         = 2 // fn (...) -> T — return type is greedy, needs parens in union/intersection
	precUnion        = 3 // A | B
	precIntersection = 4 // A & B
	precPrefix       = 5 // mut T, 'a T, keyof T — a prefix binds looser than an atom
	precAtom         = 6 // primary types, never need parens
)

// typePrec returns the printing precedence of a coalesced M1 type.
func typePrec(t Type) int {
	switch t := t.(type) {
	case *FuncType:
		return precFunc
	case *UnionType:
		return precUnion
	case *IntersectionType:
		return precIntersection
	case *NegationType:
		// `~T` leads with a prefix operator, so it binds like the `mut` borrow and `keyof`
		// forms. It is tighter than `|` and `&` and looser than an atom.
		return precPrefix
	case *RefType:
		return precPrefix
	case *KeyofType:
		return precPrefix
	case *IndexType:
		// `T[K]` is a postfix primary that binds tighter than any prefix, so it never needs
		// outer parens. `keyof T[K]` reads as `keyof (T[K])`, matching TypeScript.
		return precAtom
	case *TypeofType:
		return precPrefix
	case *UniqueSymbolType:
		// A symbol a declaration names renders `typeof sym`, which leads with a prefix the
		// way a TypeofType does. One with no name renders as the atom `unique symbol#0`.
		if t.Name != "" {
			return precPrefix
		}
		return precAtom
	case *CondType:
		// `if C : E { T } else { E }` is self-delimiting — the leading `if` and trailing `}` bound
		// it — so it binds like an atom and never needs outer parens.
		return precAtom
	case *InferType:
		// The `infer U` binder leads with a keyword, so it binds like the other prefixes. A
		// reference to that name renders as the bare `U`, an atom, and so does the anonymous
		// binder `_`, which leads with no keyword.
		if t.Binder && !t.IsWildcardInfer() {
			return precPrefix
		}
		return precAtom
	case *MappedKeyType:
		// A mapped type's key variable renders as its bare name, an atom.
		return precAtom
	case *RecursiveType:
		// A μ-knot is self-delimiting, because printType parenthesizes any body that is not itself
		// an atom, so it never needs outer parens. `μX0.{next: X0} | number` and
		// `μX0.(number | X0) | number` both read correctly with no wrapper.
		return precAtom
	case *RecursiveVarType:
		// A μ-knot's bound variable renders as its bare name, an atom.
		return precAtom
	case *RestSpreadType:
		// A `...P` spread element only appears inside a tuple's bracket list, which prints each
		// element unparenthesized, so its precedence is consulted only if it is rendered on its
		// own. The `...` prefix binds like the other prefixes.
		return precPrefix
	case *TemplateLitType:
		// A template literal is backtick-delimited, so like an object or a `Name<args>` reference
		// it is an atom that never needs outer parens.
		return precAtom
	case *StringIntrinsicType, *ExactnessType:
		// `Uppercase<T>` and `Exact<T>` render as a name with an argument list, the same atom shape
		// a class or alias reference takes, so neither needs outer parens.
		return precAtom
	default:
		// PrimType, LitType, TupleType, ObjectType, ClassType, AliasType, NullType,
		// UndefinedType, NeverType, UnknownType — atoms. ObjectType is brace-delimited, and ClassType
		// and AliasType each render as a bare name or `Name<args>`, so neither needs parens. A raw TypeVarType
		// appears only when printing an un-coalesced type, see printType; it is also an
		// atom rendered as `t{ID}`, so it lands here. A `mut 'a Point` borrow wraps the
		// ClassType in a RefType, which carries the looser precPrefix precedence.
		return precAtom
	}
}

// Print renders a coalesced Type as an Escalier type-annotation string.
//
// This is Delta #2 of m1-implementation-plan §2.2, a native soltype printer. It
// renders the M1 coalesced type set only
// (PrimType/LitType/FuncType/TupleType/UndefinedType/NeverType/UnknownType/UnionType/
// IntersectionType). Print itself emits no <T0, ...> quantifier prefix — a
// monotype has no parameters to name; PrintAsScheme renders the generalized form.
//
// Print is distinct from solver's describe(): describe renders a RAW,
// uncoalesced type (t0, function, number) mid-constrain for error messages,
// whereas Print renders a COALESCED type as user-facing syntax. They look
// similar but operate at different stages and must not be merged (§2.2).
//
// Print's normal input is a coalesced type, but it also tolerates a raw,
// un-coalesced TypeVarType (rendering it as `t{ID}`) rather than panicking: the
// M2 walk records var-carrying types in its Info side table and coalesces only
// at binding boundaries, so a consumer may legitimately print an inner node's
// still-raw type (M2 plan §7).
//
// Equal currently answers by comparing two of these renderings, so a change made here
// for readability changes what it answers. #1737 moves Equal onto a structural
// comparison, after which this function has no caller outside display.
func Print(t Type) string {
	return (&namedPrinter{}).printType(t)
}

// PrintQualified renders a type like Print but under the full dep_graph-qualified name of
// every ClassType and AliasType, so two nominal types sharing a local name in different
// namespaces render distinctly. Print strips the namespace for display, which suits
// user-facing output but collapses `A.Point` and `B.Point` to one string. The solver forms
// a collision-free canonical identity key from PrintQualified. It is not a surface form.
func PrintQualified(t Type) string {
	return (&namedPrinter{qualify: true, symbolIDs: true, sortMembers: true}).printType(t)
}

// PrintWithIDs renders a type like PrintQualified but also tells apart two types that differ
// only in something PrintQualified shows by name or leaves out:
//
//   - A lifetime variable shows its id, so `&'l1 A` and `&'l2 A` differ.
//   - A rigid type parameter shows its id, so the `T` of one function differs from the `T` of
//     another.
//   - A `typeof x` shows the type of `x`, so two values named `x` in different scopes differ
//     when their types do.
func PrintWithIDs(t Type) string {
	return (&namedPrinter{qualify: true, symbolIDs: true, sortMembers: true, showIDs: true}).printType(t)
}

// printIdentity renders a type like Print but shows every unique symbol by its id, the
// form Equal compares.
func printIdentity(t Type) string {
	return (&namedPrinter{symbolIDs: true, sortMembers: true}).printType(t)
}

// ElisionMark stands for the subtree PrintElided dropped. It is U+2026, distinct from the `...`
// that marks an inexact object or tuple, so a reader can tell an elided branch from an open one.
const ElisionMark = "…"

// PrintElided renders a type like Print but replaces every subtree nested deeper than maxDepth
// with ElisionMark, so `Grow<{a: {a: {a: number}}}>` at maxDepth 3 reads `Grow<{a: {a: …}}>`. The
// root sits at depth 0, so maxDepth 1 renders only the root's immediate children.
//
// A type reduction can build a type far larger than any the source wrote. Grounding one alias whose
// body spreads another twice, repeated over a few dozen such aliases, reduces to a type exponential
// in that count before the evaluator's budget stops it — see maxExpandKeyChars in internal/solver.
// Print renders that in full, which is right for an identity key but useless in a diagnostic, where
// it buries the one line a reader needs under tens of thousands of characters.
//
// maxDepth <= 0 elides nothing, so the zero value renders exactly as Print does.
func PrintElided(t Type, maxDepth int) string {
	return (&namedPrinter{maxDepth: maxDepth}).printType(t)
}

// PrintAsScheme renders a coalesced GENERALIZED type (M3): it collects the type's
// free variables into a <T0, T1, …> quantifier prefix and renders each as its
// assigned name. A type with no free variables renders exactly as Print would (no
// prefix), so PrintAsScheme is safe on a monotype. The prefix attaches to a
// function (`fn <T0>(…) -> …`, matching Escalier's generic-function surface
// syntax); a non-function body carrying free variables — not produced by M3's
// generalization, which only generalizes function values — falls back to a
// leading <…> group.
//
// Variables are named by first appearance in print order (params left to right,
// then return; tuple elements; record fields), so the same coalesced variable
// renders under one name everywhere it occurs.
//
// PrintAsScheme treats EVERY free variable as a quantified parameter — for a caller
// that trusts its input is a fully-generalized type. The solver's renderScheme
// uses PrintAsSchemeWith to restrict naming to the variables generalization
// actually quantified, so a stray variable is not disguised as a parameter.
//
// PrintAsScheme passes no lifetime bounds, so a quantified lifetime renders as a bare
// name with no outlives bound. A join lifetime then shows as `<'a, 'b, 'c>` with no
// `'a: 'c` linkage. To render those bounds a caller must supply them through
// PrintAsSchemeWith, which the solver's renderScheme does. Use renderScheme, not
// PrintAsScheme, to display a solver scheme that may carry borrow lifetimes.
func PrintAsScheme(t Type) string {
	return PrintAsSchemeWith(t, func(*TypeVarType) bool { return true }, nil, nil, nil)
}

// PrintSignature renders t as PrintAsScheme does and returns the byte range each of t's
// parameters takes in the result, in parameter order. A receiver and the inexact `...`
// marker get no range. `fn (a: number, b?: string) -> number` returns the ranges of
// `a: number` and `b?: string`. The ranges are nil when t renders through a form that
// does not end in its parameter list and return type, such as a function with a lifetime
// rendering `<'a> ('a fn (x: number) -> number)`.
func PrintSignature(t *FuncType) (string, [][2]int) {
	rec := &paramRecord{fn: t}
	out := printAsSchemeWith(
		&namedPrinter{record: rec}, t, func(*TypeVarType) bool { return true }, nil, nil, nil,
	)
	if rec.body == "" || !strings.HasSuffix(out, rec.body) {
		return out, nil
	}
	start := len(out) - len(rec.body)
	ranges := make([][2]int, len(rec.ranges))
	for i, r := range rec.ranges {
		ranges[i] = [2]int{start + r[0], start + r[1]}
	}
	return out, ranges
}

// PrintWithParams renders a type like Print, naming each variable in declared under the
// source name its declaration wrote.
//
// A class, alias, or enum keeps its type parameters in the checker's registry rather than
// in the type it binds, so the type carries the parameter's variable and nothing else.
// `class Node<T> {value: T}` binds the type Node<t0>, which Print renders with the raw
// `t{ID}` debug form. Passing the class's parameters here renders it Node<T>. A variable no
// entry of `declared` points at keeps the `t{ID}` form, the fallback Print applies to every
// variable.
func PrintWithParams(t Type, declared []*TypeParam) string {
	return PrintWithDeclaredParams(t, declared, nil)
}

// PrintWithDeclaredParams renders a type under the source names of a declaration's own
// type AND lifetime parameters. It is PrintWithParams extended to the lifetime sort, for a
// declaration that quantifies both.
//
// A borrow whose lifetime carries no name prints as a bare `&`, since an inferred borrow
// has no name worth showing. That rule also hides a lifetime the source did write. The
// body of `type Result<'a> = ~(&'a Point)` holds the variable `'a` binds, and plain Print
// knows no name for it, so it renders `~&Point`. A reader cannot tell from that which
// borrow is excluded. Passing the alias's LifetimeParams here renders `~&'a Point`.
//
// A variable that no entry names keeps its fallback form. That is `t{ID}` for a type
// variable and a bare `&` for a borrow lifetime.
func PrintWithDeclaredParams(t Type, declared []*TypeParam, declaredLts []*LifetimeParam) string {
	p := &namedPrinter{}
	p.bindTypeParams(declared)
	p.nameLifetimeParams(declaredLts)
	return p.printType(t)
}

// PrintAsSchemeWith renders a generalized type, naming ONLY the free variables
// isParam accepts as quantified type parameters; any other free variable renders
// as the raw `t{ID}` debug form instead of being masked as a parameter. This
// preserves the leak anchor: a variable coalescing failed to inline (a captured
// var that escaped, a stray inference var) shows as `t{ID}` rather than a spurious
// `<Tn>` that would make a malformed signature look valid.
//
// ltBounds carries the transitively-reduced outlives relation among the type's named
// lifetime variables: ltBounds[lv] is the lifetimes lv outlives. A join lifetime
// bounded below by two borrows renders as `<'a: 'c, 'b: 'c, 'c>`, where 'a and 'b
// each carry the bound {'c}. A nil map draws no bounds, so a caller that does not
// solve lifetime bounds renders bare names.
//
// declared carries the source type parameters of the declaration t stands for, in
// declaration order. A class, alias, or enum keeps them in the checker's registry rather
// than in the type, so the caller must hand them over. Each one whose variable isParam
// accepts renders under its source name and leads the quantifier prefix in declaration
// order, ahead of the generated names. `class Pair<K, V>` whose constructor takes v before
// k therefore renders `<K, V> {new (v: V, k: K) -> Pair<K, V>}` rather than a binder list
// permuted by first appearance. Pass nil when there is no such declaration. That is every
// function, since a FuncType carries its own parameters and names them itself.
func PrintAsSchemeWith(
	t Type,
	isParam func(*TypeVarType) bool,
	ltBounds map[*LifetimeVar][]*LifetimeVar,
	declared []*TypeParam,
	declaredLts []*LifetimeParam,
) string {
	return printAsSchemeWith(&namedPrinter{}, t, isParam, ltBounds, declared, declaredLts)
}

// printAsSchemeWith is PrintAsSchemeWith rendering through p, so a caller can set fields
// such as record on the printer first. p must not have rendered anything yet.
func printAsSchemeWith(
	p *namedPrinter,
	t Type,
	isParam func(*TypeVarType) bool,
	ltBounds map[*LifetimeVar][]*LifetimeVar,
	declared []*TypeParam,
	declaredLts []*LifetimeParam,
) string {
	// A function's own type parameters claim their source names before anything else, so a
	// generated T0 skips a name the source itself wrote. `fn <T0>` beside a free scheme
	// variable renders `fn <T1, T0>`, with each binder naming one variable.
	// A function with a lifetime binds its own type parameters in printFuncTail instead, since it
	// renders through the general path below.
	if ft, ok := t.(*FuncType); ok && ft.Lt == nil {
		p.bindTypeParams(ft.TypeParams)
	}
	b := p.nameScheme(t, isParam, ltBounds, declared, declaredLts, nil)
	if len(b.labels) == 0 && len(b.ltLabels) == 0 {
		// No quantified parameters: render as a plain (possibly raw-var) type, which
		// keeps a leaked variable visible as t{ID}. A fresh printer renders it, as in Print,
		// because p has already bound the function's own type parameters and printFuncTail
		// would bind them a second time. The fresh printer keeps p's record.
		return (&namedPrinter{record: p.record}).printType(t)
	}
	switch t.(type) {
	case *ClassType, *AliasType:
		// A class instance or alias reference already displays its parameters inline in its
		// `<...>` argument list, so it needs no separate quantifier prefix. A generalized
		// Map<K, V> renders as Map<T0, T1>, not <T0, T1> Map<T0, T1>, and Foo<'a> as Foo<'a>,
		// not <'a> Foo<'a>. Their only free-variable children are their arguments, so every
		// quantified variable is shown inline and none is lost by dropping the prefix.
		return p.printType(t)
	}
	// A function with a lifetime such as `'a fn () -> R` takes the general prefix path below,
	// since its quantifier prefix must also bind the lifetime written ahead of `fn`.
	if ft, ok := t.(*FuncType); ok && ft.Lt == nil {
		// Merge the scheme's free variables, the function's OWN type and lifetime
		// parameters, and the free scheme lifetimes into one ordered prefix, so a generic
		// method that also captures a scheme variable renders `fn <T0, U, 'a>(...)` rather
		// than adjacent groups. A function's own lifetime params are excluded from ltLabels
		// by freeLifetimeVars, so they are named and rendered here from their declared
		// bounds. printFuncBody omits the prefix so the own parameters are not repeated. The
		// own TYPE parameters were bound at the top of this function, so typeParamBinders
		// reads their names back rather than binding them a second time.
		p.nameLifetimeParams(ft.LifetimeParams)
		binders := append([]string{}, b.labels...)
		binders = append(binders, p.typeParamBinders(ft.TypeParams)...)
		binders = append(binders, p.lifetimeParamBinders(ft.LifetimeParams)...)
		binders = append(binders, b.ltLabels...)
		// The scheme's declared parameters and the function's own share one clause, so a
		// lower bound on either renders once, after the signature.
		where := p.whereClause(append(append([]*TypeParam{}, b.labeled...), ft.TypeParams...))
		return "fn <" + strings.Join(binders, ", ") + ">" + p.printFuncBody(ft, where)
	}
	prefix := "<" + strings.Join(append(b.labels, b.ltLabels...), ", ") + ">"
	// The prefix binds the WHOLE body, and a body joined by `|` or `&` needs parens to
	// say so. `<'a, 'b> &'a T | &'b T` reads as though the prefix covered the first
	// member alone, which would leave 'b bound by nothing. A body that is one atom or
	// one prefix form cannot be split by a following operator, so it needs none: the
	// class-constructor rendering stays `<T> {new (value: T) -> Node<T>}`. A declared
	// parameter's lower bound follows the body as a `where` clause.
	return prefix + " " + p.printTypeMinPrec(t, precPrefix) + p.whereClause(b.labeled)
}

// schemeBinders are the quantifier binders nameScheme assigns to a scheme's free variables.
type schemeBinders struct {
	// labels are the type-parameter binders, the declared ones first in declaration order
	// and the generated T0, T1, … after them, each with its bound.
	labels []string
	// labeled lists the declared parameters that got a label, in label order, for the
	// `where` clause.
	labeled []*TypeParam
	// ltLabels are the lifetime binders, each with its outlives bounds.
	ltLabels []string
}

// nameScheme names the free variables of t that a quantifier prefix binds, registers each
// name with p, and returns the binders. isParam, ltBounds, declared and declaredLts mean what
// they mean for PrintAsSchemeWith. A free lifetime in unbound gets no name and no binder, so
// it renders as a bare borrow. A type variable or lifetime p already names keeps its name and
// gets no binder, and a generated name skips every name p already holds.
func (p *namedPrinter) nameScheme(
	t Type,
	isParam func(*TypeVarType) bool,
	ltBounds map[*LifetimeVar][]*LifetimeVar,
	declared []*TypeParam,
	declaredLts []*LifetimeParam,
	unbound set.Set[*LifetimeVar],
) schemeBinders {
	// The free variables the caller is willing to quantify, in first-appearance print order.
	// Anything isParam rejects is left unnamed and renders as t{ID}.
	var params []*TypeVarType
	for _, v := range freeTypeVars(t) {
		if isParam(v) {
			params = append(params, v)
		}
	}
	quantified := set.FromSlice(params)
	var b schemeBinders
	// A declared parameter's binder carries its name here and its bound further down, once
	// every name a bound could reach is registered. declaredAt records where each one's
	// label sits so the bound can be appended to it in place.
	declaredAt := map[int]*TypeParam{}
	for _, tp := range declared {
		if tp.Name == "" || !quantified.Contains(tp.Var) {
			continue
		}
		if _, bound := p.names[tp.Var]; bound {
			continue // one variable gets one binder, however many parameters point at it
		}
		declaredAt[len(b.labels)] = tp
		b.labels = append(b.labels, p.bindTypeParam(tp.Var, tp.Name))
	}
	// Every remaining quantified variable takes a generated T0, T1, … in first-appearance
	// order, skipping any name a source parameter already claims.
	next := 0
	// generatedAt records the variable behind each generated label, so its bound can be
	// appended in place once every name is registered.
	generatedAt := map[int]*TypeVarType{}
	for _, v := range params {
		if _, bound := p.names[v]; bound {
			continue
		}
		generatedAt[len(b.labels)] = v
		name := typeParamName(next)
		for p.nameTaken(name) {
			next++
			name = typeParamName(next)
		}
		next++
		b.labels = append(b.labels, p.bindTypeParam(v, name))
	}
	// Borrow lifetimes left in the coalesced type by coalesceLifetimes are all
	// nameable. A connect-nothing one was already elided unless a complement encloses
	// it. Three kinds survive to here: a param lifetime, a kept join lifetime, and a
	// lifetime occurring under a complement.
	//
	// The third kind is named even when it reaches no parameter, so
	// `declare fn f<'a>() -> ~(&'a mut {x: number})` renders
	// `fn <'a>() -> ~&'a mut {x: number}`, while the same signature over a plain borrow
	// renders `fn () -> &mut {x: number}`. resolveLt carries the reason.
	//
	// Name each 'a, 'b, … in first-appearance order and add it to the quantifier prefix
	// after the type parameters.
	var ltVars []*LifetimeVar
	for _, lv := range declaredLtsFirst(freeLifetimeVars(t), declaredLts) {
		if _, named := p.ltNames[lv]; named || unbound.Contains(lv) {
			continue
		}
		ltVars = append(ltVars, lv)
	}
	ltNames := map[*LifetimeVar]string{}
	ltIndex := map[*LifetimeVar]int{}
	// A lifetime the declaration named keeps that name, the lifetime twin of the declared
	// type parameters above, so a declaration's 'x and 'y render under those names rather
	// than taking the generated 'a and 'b. A generated name skips one a declaration claims,
	// the way it skips a name a function's own parameter claims.
	declaredLtNames := map[*LifetimeVar]string{}
	for _, lp := range declaredLts {
		if lp.Name != "" {
			declaredLtNames[lp.Var] = lp.Name
		}
	}
	// A function's own lifetime parameters keep their source names in the prefix, and a
	// free lifetime gets a generated name from the same 'a, 'b, … alphabet, so a generated
	// name must skip any source name a parameter already claims. Without this a captured
	// 'a and a declared 'a would both render as 'a. The type-parameter loop above skips a
	// claimed name the same way.
	reserved := ownLifetimeParamNames(t)
	for _, name := range declaredLtNames {
		reserved.Add(name)
	}
	for _, name := range p.ltNames {
		reserved.Add(name)
	}
	nextLt := 0
	for i, lv := range ltVars {
		ltIndex[lv] = i
		if declaredName, ok := declaredLtNames[lv]; ok {
			ltNames[lv] = declaredName
			continue
		}
		name := lifetimeParamName(nextLt)
		for reserved.Contains(name) {
			nextLt++
			name = lifetimeParamName(nextLt)
		}
		nextLt++
		ltNames[lv] = name
	}
	if len(b.labels) == 0 && len(ltVars) == 0 {
		return b
	}
	if p.ltNames == nil {
		p.ltNames = map[*LifetimeVar]string{}
	}
	for lv, name := range ltNames {
		p.ltNames[lv] = name
	}
	// A declared parameter's bound renders here rather than beside its name, because a
	// bound may name a sibling parameter or a lifetime and both are registered only now.
	// `class Holder<'a, T: &'a {value: number}>` would otherwise drop the `'a`.
	//
	// Only the bounds the source wrote render. The variable's accumulated bounds carry
	// what a body forced, which is not what the declaration promises, and showing one
	// would read as if the source had written it.
	for i := range b.labels {
		tp, ok := declaredAt[i]
		if !ok {
			continue
		}
		b.labeled = append(b.labeled, tp)
		var bounds []Type
		if tp.UpperBound != nil {
			bounds = []Type{tp.UpperBound}
		}
		b.labels[i] += p.typeParamSuffix(bounds, tp.Default)
	}
	// A generated binder renders the upper bounds its variable carries. The solver hands
	// this function a display copy that carries only the concrete bounds the parameter is
	// held to. Passing a to a callee's `A: number` renders `fn <T0: number>(a: T0) -> T0`.
	for i := range b.labels {
		if v, generated := generatedAt[i]; generated {
			b.labels[i] += p.typeParamSuffix(v.UpperBounds, nil)
		}
	}
	b.ltLabels = make([]string, len(ltVars))
	for i, lv := range ltVars {
		b.ltLabels[i] = p.lifetimeBinder(lv, ltBounds[lv], ltIndex)
	}
	return b
}

// FuncSignature is a function type rendered one part at a time, so that each part can be
// written where the source declares it.
type FuncSignature struct {
	// Binders are the type and lifetime parameters, each as it renders between `<` and `>`.
	Binders []string
	// Receiver is the method receiver, such as `&self` or `&'a mut self`, and the empty
	// string for a function with none.
	Receiver string
	// Params is the type of each parameter after the receiver, in order.
	Params []string
	// Ret is the return type.
	Ret string
	// Throws is the type a call may raise, and the empty string when it raises nothing.
	Throws string
}

// PrintFuncSignature renders t one part at a time, under the names PrintAsSchemeWith gives
// a function scheme when every free variable is quantified. ltBounds means what it means for
// PrintAsSchemeWith.
//
// scoped and scopedLts are the type and lifetime parameters of the declaration around t,
// such as the class a method belongs to. Each renders under its source name and gets no
// binder. A lifetime in elided gets no binder either and renders as a bare borrow, whether
// it is free in t or one of t's own lifetime parameters.
func PrintFuncSignature(
	t *FuncType,
	scoped []*TypeParam,
	scopedLts []*LifetimeParam,
	ltBounds map[*LifetimeVar][]*LifetimeVar,
	elided set.Set[*LifetimeVar],
) FuncSignature {
	p := &namedPrinter{}
	// The signature's own type parameters bind first, so each renders under the name the
	// source wrote for it. A method's `<T>` inside a class's `<T>` hides the class's
	// parameter in the source, so the class's takes the renamed form, which the method
	// cannot name anyway.
	p.bindTypeParams(t.TypeParams)
	p.bindTypeParams(scoped)
	p.nameLifetimeParams(scopedLts)
	b := p.nameScheme(t, func(*TypeVarType) bool { return true }, ltBounds, nil, nil, elided)
	var own []*LifetimeParam
	for _, lp := range t.LifetimeParams {
		if !elided.Contains(lp.Var) {
			own = append(own, lp)
		}
	}
	p.scopeLifetimeNames(own)
	sig := FuncSignature{Binders: append([]string{}, b.labels...)}
	sig.Binders = append(sig.Binders, p.typeParamBinders(t.TypeParams)...)
	// A written signature has to declare every bound the body relies on, so a lifetime the
	// declaration names takes the bounds ltBounds computed for it beside the ones it wrote.
	sig.Binders = append(sig.Binders, p.lifetimeParamBindersWith(own, ltBounds)...)
	sig.Binders = append(sig.Binders, b.ltLabels...)
	if t.SelfParam != nil {
		sig.Receiver = p.printSelfReceiver(t.SelfParam)
	}
	p.inParams++
	for _, param := range t.Params {
		sig.Params = append(sig.Params, p.printType(param.Type))
	}
	p.inParams--
	sig.Ret = p.printType(t.Ret)
	if throws := t.ThrowsOrNever(); !isNever(throws) {
		sig.Throws = p.printType(throws)
	}
	return sig
}

// declaredLtsFirst returns free with the lifetimes a declaration names moved to the front, in
// the order the declaration wrote them, and the rest left in first-appearance order. The
// quantifier prefix then reads in the same order as the argument list a reference writes,
// whichever member mentions a later one first. It is the lifetime twin of the declared-first
// ordering the type-parameter labels take.
func declaredLtsFirst(free []*LifetimeVar, declared []*LifetimeParam) []*LifetimeVar {
	if len(declared) == 0 {
		return free
	}
	present := set.FromSlice(free)
	taken := set.NewSet[*LifetimeVar]()
	out := make([]*LifetimeVar, 0, len(free))
	for _, lp := range declared {
		if present.Contains(lp.Var) && !taken.Contains(lp.Var) {
			taken.Add(lp.Var)
			out = append(out, lp.Var)
		}
	}
	for _, lv := range free {
		if !taken.Contains(lv) {
			out = append(out, lv)
		}
	}
	return out
}

// lifetimeBinder renders one lifetime binder in the quantifier prefix: the bare name
// `'a`, or `'a: 'b & 'c` when lv outlives 'b and 'c. The bound lifetimes are ordered
// by first appearance via ltIndex, the same order the prefix names them, so the output
// is stable. A bound lifetime absent from ltIndex is skipped rather than rendered as an
// out-of-band name. The solver never produces such a bound, so this is only a guard.
func (p *namedPrinter) lifetimeBinder(lv *LifetimeVar, bounds []*LifetimeVar, ltIndex map[*LifetimeVar]int) string {
	name := p.ltNames[lv]
	if len(bounds) == 0 {
		return name
	}
	targets := make([]*LifetimeVar, 0, len(bounds))
	for _, b := range bounds {
		if _, ok := ltIndex[b]; ok {
			targets = append(targets, b)
		}
	}
	if len(targets) == 0 {
		return name
	}
	sort.Slice(targets, func(i, j int) bool { return ltIndex[targets[i]] < ltIndex[targets[j]] })
	parts := make([]string, len(targets))
	for i, b := range targets {
		parts[i] = p.ltNames[b]
	}
	return name + ": " + strings.Join(parts, " & ")
}

// typeParamName is the surface name for the i-th quantified type parameter: T0,
// T1, …, matching the planned `fn <T0>(x: T0) -> T0` rendering.
func typeParamName(i int) string {
	return "T" + strconv.Itoa(i)
}

// ownLifetimeParamNames returns the source names the lifetime parameters of every signature
// in t claim, so the free-lifetime naming can avoid colliding with them. A class value's
// method `s<'a>(…)` renders its binder under 'a, so a free lifetime of the value takes 'b.
func ownLifetimeParamNames(t Type) set.Set[string] {
	c := &ltParamNameCollector{names: set.NewSet[string]()}
	t.Accept(c, Positive)
	return c.names
}

// ltParamNameCollector gathers the source names of every FuncType's lifetime parameters in
// a type. It rewrites nothing.
type ltParamNameCollector struct {
	names set.Set[string]
}

func (c *ltParamNameCollector) EnterType(t Type, _ Polarity) EnterResult {
	if ft, ok := t.(*FuncType); ok {
		for _, lp := range ft.LifetimeParams {
			if lp.Name != "" {
				c.names.Add(lp.Name)
			}
		}
	}
	return EnterResult{}
}

func (c *ltParamNameCollector) ExitType(t Type, _ Polarity) Type { return t }

// lifetimeParamName is the surface name for the i-th quantified lifetime parameter:
// 'a, 'b, …, 'z, 'aa, 'ab, … in Excel-style base-26, so a borrow renders as
// `fn <'a>(p: &'a mut {x}) -> &'a mut {x}`.
func lifetimeParamName(i int) string {
	var b []byte
	for {
		b = append([]byte{byte('a' + i%26)}, b...)
		i = i/26 - 1
		if i < 0 {
			break
		}
	}
	return "'" + string(b)
}

// freeLifetimeVars collects the LifetimeVars appearing in t in first-appearance
// print order, the lifetime-sort twin of freeTypeVars. It rides the shared Accept
// visitor rather than a hand-rolled walk, the same way simplify.go's varCollector
// collects type vars. Lifetimes are not Types, so Accept never visits a Lt slot
// itself. The collector reads it in EnterType when it reaches a RefType, before
// Accept descends into the borrow's inner. That preserves print order, because a
// borrow's own lifetime precedes any lifetime nested in its inner.
func freeLifetimeVars(t Type) []*LifetimeVar {
	c := &ltVarCollector{seen: set.NewSet[*LifetimeVar]()}
	t.Accept(c, Positive)
	return c.out
}

// ltVarCollector gathers LifetimeVars in Accept-traversal order. It rewrites nothing.
// EnterType returns the default descend result and ExitType returns the node
// unchanged, so Accept performs no allocation and the walk is a pure collection.
type ltVarCollector struct {
	out  []*LifetimeVar
	seen set.Set[*LifetimeVar]
}

func (c *ltVarCollector) EnterType(t Type, _ Polarity) EnterResult {
	switch t := t.(type) {
	case *RefType:
		c.add(t.Lt)
	case *ClassType:
		// A nominal instance's lifetime arguments and its own borrow lifetime are free
		// lifetimes reached here, so `Ref<'x, T>` collects 'x. They precede any lifetime
		// nested inside the type arguments, matching print order.
		for _, la := range t.LifetimeArgs {
			c.add(la)
		}
		c.add(t.Lt)
	case *AliasType:
		// An alias reference's lifetime arguments are free lifetimes reached here, so
		// `Foo<'a>` collects 'a. They precede any lifetime nested inside the type arguments,
		// matching print order. An alias has no own borrow lifetime. A borrow rides a RefType.
		for _, la := range t.LifetimeArgs {
			c.add(la)
		}
	case *FuncType:
		// The lifetime of `'a fn` is free and prints ahead of the function's
		// own binders, so it is collected before they are marked seen.
		c.add(t.Lt)
		// A function's own lifetime parameters are bound, not free, so mark their
		// variables seen up front to exclude every use in the receiver, params, and
		// return. An outlives bound may reference an outer free lifetime, collected
		// after the binders are marked so the bound's own parameter lifetimes stay
		// excluded, mirroring freeTypeVars' treatment of a type parameter's upper bound.
		// c.add skips lifetime if it's already in c.seen.
		for _, lp := range t.LifetimeParams {
			c.seen.Add(lp.Var)
		}
		for _, lp := range t.LifetimeParams {
			for _, b := range lp.Bounds {
				c.add(b)
			}
		}
	}
	return EnterResult{}
}

func (c *ltVarCollector) ExitType(t Type, _ Polarity) Type { return t }

// add records a lifetime when it is a LifetimeVar, deduped by identity. 'static and an
// anonymous display lifetime carry no variable and are skipped. A variable already
// marked seen, such as a function's own bound lifetime parameter, is skipped too.
func (c *ltVarCollector) add(lt Lifetime) {
	if lv, ok := lt.(*LifetimeVar); ok && !c.seen.Contains(lv) {
		c.seen.Add(lv)
		c.out = append(c.out, lv)
	}
}

// freeTypeVars collects the TypeVarTypes appearing in t in first-appearance print
// order. It does NOT descend into a variable's bound lists — a coalesced display
// type already carries the relevant structure inline (a retained variable's
// bounds are sibling union/intersection members), so the variable node is a leaf
// here.
func freeTypeVars(t Type) []*TypeVarType {
	var out []*TypeVarType
	seen := set.NewSet[*TypeVarType]()
	var walk func(Type)
	walk = func(t Type) {
		switch t := t.(type) {
		case *TypeVarType:
			if !seen.Contains(t) {
				seen.Add(t)
				out = append(out, t)
			}
		case *FuncType:
			// A function's own type parameters are bound, not free, so mark their
			// variables seen up front to exclude every use in the params, return,
			// constraints, and defaults. Their constraints and defaults may still
			// reference outer free variables, so walk those once the bound variables are
			// seen.
			for _, tp := range t.TypeParams {
				seen.Add(tp.Var)
			}
			// Walk the bounds the binder renders. On a `C<number>`, `m<U: T>` renders as
			// `U: number`, so C's `T` left on the variable's own list is not counted free.
			for _, tp := range t.TypeParams {
				for _, b := range tp.DeclaredLowerBounds() {
					walk(b)
				}
				for _, b := range tp.DeclaredUpperBounds() {
					walk(b)
				}
				if tp.Default != nil {
					walk(tp.Default)
				}
			}
			if t.SelfParam != nil {
				walk(t.SelfParam.Type)
			}
			for _, p := range t.Params {
				walk(p.Type)
			}
			walk(t.Ret)
			if t.Throws != nil {
				walk(t.Throws)
			}
		case *TupleType:
			for _, e := range t.Elems {
				walk(e)
			}
		case *ObjectType:
			for _, e := range t.Elems {
				switch e := e.(type) {
				case *PropertyElem:
					walk(e.Type)
				case *MethodElem:
					for _, sig := range e.Signatures {
						walk(sig)
					}
				case *GetterElem:
					if e.SelfParam != nil {
						walk(e.SelfParam.Type)
					}
					walk(e.Type)
					if e.Throws != nil {
						walk(e.Throws)
					}
				case *SetterElem:
					if e.SelfParam != nil {
						walk(e.SelfParam.Type)
					}
					walk(e.Param.Type)
					if e.Throws != nil {
						walk(e.Throws)
					}
				case *ConstructorElem:
					for _, sig := range e.Signatures {
						walk(sig)
					}
				case *CallableElem:
					for _, sig := range e.Signatures {
						walk(sig)
					}
				case *SpreadElem:
					walk(e.Type)
				case *MappedElem:
					walk(e.Keys)
					walk(e.Value)
					for _, operand := range MappedOptionalOperands(e) {
						walk(operand)
					}
				}
			}
		case *ClassType:
			for _, a := range t.TypeArgs {
				walk(a)
			}
		case *AliasType:
			for _, a := range t.TypeArgs {
				walk(a)
			}
		case *KeyofType:
			walk(t.Operand)
		case *IndexType:
			walk(t.Target)
			walk(t.Index)
		case *TypeofType:
			walk(t.Ty)
		case *CondType:
			walk(t.Check)
			walk(t.Extends)
			walk(t.Then)
			walk(t.Else)
		case *RestSpreadType:
			walk(t.Operand)
		case *TemplateLitType:
			for _, interp := range t.Interps {
				walk(interp)
			}
		case *StringIntrinsicType:
			walk(t.Operand)
		case *ExactnessType:
			walk(t.Operand)
		case *RecursiveType:
			walk(t.Body)
		case *GeneratorType:
			walk(t.Yield)
			walk(t.Ret)
			walk(t.Next)
			if t.Throws != nil {
				walk(t.Throws)
			}
		case *RefType:
			walk(t.Inner)
		case *UnionType:
			for _, m := range t.Types {
				walk(m)
			}
		case *IntersectionType:
			for _, m := range t.Types {
				walk(m)
			}
		case *NegationType:
			walk(t.Inner)
		}
	}
	walk(t)
	return out
}

// namedPrinter carries the optional retained-variable → quantifier-name map for a
// single render. names is nil for plain Print (a raw variable then renders as
// `t{ID}`) and populated by PrintAsScheme (a retained variable renders as `T{i}`).
type namedPrinter struct {
	names map[*TypeVarType]string
	// ltNames maps a retained lifetime variable to its surface name (`'a`, `'b`,
	// …). It is nil for plain Print, where a lifetime var renders as the raw
	// `'l{ID}` debug form. Display-time lifetime coalescing populates it so a
	// param-originated lifetime renders under its quantified name.
	ltNames map[*LifetimeVar]string
	// inParams counts the parameter lists being rendered around the current type. Inside
	// one, a function type with no lifetime renders `'static fn`, since a bare `fn` there
	// reads as a function that may be called only during the call.
	inParams int
	// qualify renders a ClassType or AliasType under its full dep_graph-qualified name
	// instead of the namespace-stripped display name, so two nominal types sharing a local
	// name across namespaces stay distinct. PrintQualified sets it for identity-key use;
	// plain Print leaves it false so user-facing output stays unqualified.
	qualify bool
	// symbolIDs renders a unique symbol as `unique symbol#0` and a key off it as
	// `[unique symbol#0]`, even when the symbol carries the name of its declaration. Two
	// declarations can share a name, so a rendering used as an identity key has to show
	// the id. Plain Print leaves it false and shows the name.
	symbolIDs bool
	// sortMembers renders the members of a union or an intersection in sorted string order
	// rather than the order the type holds them in. A union keeps the order its members
	// arrived in, so `A | B` and `B | A` are one type held two ways, and a rendering used as
	// an identity key has to give both one key. Plain Print leaves it false and shows the
	// held order.
	sortMembers bool
	// showIDs renders what PrintWithIDs adds to a PrintQualified rendering.
	showIDs bool
	// maxDepth bounds how deep printType descends before it renders ElisionMark in place of a
	// subtree. Zero, the value Print and PrintQualified leave, descends without limit. depth is
	// the nesting of the node being rendered, counted from 0 at the root.
	maxDepth int
	depth    int
	// claimed holds every surface name a type parameter in scope at this point renders
	// under, across both alphabets — a source name such as `K` and a generated `T0`. A new
	// binder consults it so two parameters in scope at once never share one name. A
	// signature releases its own parameters' names on the way out, so two sibling signatures
	// each written `<T>` both render `T`.
	claimed set.Set[string]
	// record is the parameter layout PrintSignature asks for, or nil when nothing reads one.
	record *paramRecord
}

// paramRecord is where printFuncBody writes the parameter layout of one function as it
// renders it. fn is the function to record. ranges holds the byte range each of fn's
// parameters takes within body, in parameter order. body is the string printFuncBody
// returned for fn, and it is empty until fn has rendered.
type paramRecord struct {
	fn     *FuncType
	ranges [][2]int
	body   string
}

// nameTaken reports whether a type parameter in scope at this point already renders under
// name. Reading a nil set is safe, so plain Print needs no initialization.
func (p *namedPrinter) nameTaken(name string) bool {
	return p.claimed.Contains(name)
}

// bindTypeParam registers v under a surface name derived from base and returns that name.
// base is used as written when no parameter in scope holds it. When one does, a numeric
// suffix disambiguates. A method written `<T>` inside a class written `<T>` renders its own
// parameter as `T_2`, so the two read as different types everywhere in the method, which is
// the whole region where both are in scope.
func (p *namedPrinter) bindTypeParam(v *TypeVarType, base string) string {
	if p.names == nil {
		p.names = map[*TypeVarType]string{}
	}
	if p.claimed == nil {
		p.claimed = set.NewSet[string]()
	}
	name := base
	for n := 2; p.nameTaken(name); n++ {
		name = base + "_" + strconv.Itoa(n)
	}
	p.claimed.Add(name)
	p.names[v] = name
	return name
}

// bindTypeParams registers each type parameter's binding variable under its source name, so
// a use of the parameter renders as that name rather than the raw t{ID} debug form. A
// parameter with no source name is left unregistered and falls back to t{ID}.
//
// It returns the surface names it bound. A caller whose parameters go out of scope partway
// through the render hands them to releaseNames at that point; one whose parameters stay in
// scope for the whole render discards them.
func (p *namedPrinter) bindTypeParams(tps []*TypeParam) []string {
	if len(tps) == 0 {
		return nil
	}
	bound := make([]string, 0, len(tps))
	for _, tp := range tps {
		if tp.Name != "" {
			bound = append(bound, p.bindTypeParam(tp.Var, tp.Name))
		}
	}
	return bound
}

// releaseNames frees each name for a later binder to reuse. A signature's parameters are in
// scope only inside it, so releasing them on the way out is what lets two overload arms each
// written `<T>` both render `T`. A `<T>` nested inside an enclosing `<T>` is still renamed,
// because the enclosing binder holds its name across the whole nested signature.
//
// The variable-to-name bindings themselves are left in place, so a variable that escaped its
// binder still renders under the name its declaration gave it.
func (p *namedPrinter) releaseNames(names []string) {
	for _, name := range names {
		p.claimed.Remove(name)
	}
}

// printLifetime renders a lifetime in Escalier surface syntax: 'static for the
// bottom of the lattice, a retained variable's assigned name (`'a`) when ltNames
// carries one, else the raw `'l{ID}` debug form — the lifetime-sort twin of
// printType's TypeVarType arm, which falls back to `t{ID}` for an un-named var.
func (p *namedPrinter) printLifetime(lt Lifetime) string {
	switch lt := lt.(type) {
	case *StaticLifetime:
		return "'static"
	case *AnonLifetime:
		return ""
	case *LifetimeVar:
		if p.ltNames != nil {
			if name, ok := p.ltNames[lt]; ok {
				return name
			}
		}
		return "'l" + strconv.Itoa(lt.ID)
	}
	panic(fmt.Sprintf("printLifetime: unhandled %T", lt))
}

// borrowLifetimeName returns the lifetime to print after a borrow's leading `&`, or
// "" when the lifetime is inferred and carries no load-bearing name. A LifetimeVar
// renders its assigned quantifier name `'a` when ltNames carries one. An un-named var
// is an inferred borrow and prints as a bare `&` with no lifetime, matching the display
// rule that names a lifetime only when it is load-bearing. 'static is always shown. The
// `&` itself is emitted by the caller whenever Lt is set, so a borrow is always
// distinguishable from an owned value.
func (p *namedPrinter) borrowLifetimeName(lt Lifetime) string {
	switch lt := lt.(type) {
	case *LifetimeVar:
		if p.ltNames != nil {
			if name, ok := p.ltNames[lt]; ok {
				return name
			}
		}
		if p.showIDs {
			return p.printLifetime(lt)
		}
		return ""
	case *StaticLifetime:
		return "'static"
	}
	return ""
}

// printTypeMinPrec prints a child type, wrapping it in parentheses when its
// precedence is below the required minimum, so e.g. a function inside a union renders as
// `(fn () -> number) | string`.
func (p *namedPrinter) printTypeMinPrec(t Type, minPrec int) string {
	result := p.printType(t)
	if typePrec(t) < minPrec {
		return "(" + result + ")"
	}
	return result
}

// isPrintLeaf reports whether printType renders t without descending into another type. A leaf
// costs nothing to render in full, so PrintElided keeps it at the depth boundary rather than
// replacing a bare `number` with an ellipsis that tells the reader less than the type itself would.
//
// An InferType renders as a name in both forms, `infer U` at the binder and a bare `U` at a
// reference, and a TypeofType renders as the identifier it names rather than the value's type, so
// both are leaves. A UniqueSymbolType renders as `typeof sym` or as `unique symbol#0`, and it
// carries no type beneath it, so it is one as well. A
// RecursiveVarType renders as its binder's name, so it is one too. A SelfType renders as the bare
// word `Self` and carries no argument list, so it is a leaf as well: eliding it would replace the
// spelling the source wrote with an ellipsis that says less. An alias or
// class reference is NOT one, even though one with no type arguments renders as a bare name: its
// argument list is exactly what a diagnostic needs bounded.
func isPrintLeaf(t Type) bool {
	switch t.(type) {
	case *TypeVarType, *PrimType, *LitType, *NeverType, *UnknownType, *ErrorType,
		*NullType, *UndefinedType, *MappedKeyType, *InferType, *TypeofType, *FunctionTopType,
		*UniqueSymbolType, *RegexType, *RecursiveVarType, *SelfType:
		return true
	}
	return false
}

// printedArgs renders a nominal reference's type arguments, dropping a trailing slot
// that carries nothing. `Promise<number, never>` renders as `Promise<number>`, the
// same suppression printThrowsClause applies to a signature that raises nothing.
//
// The slot has to be `never` and default to `never`. That pairing is what marks it as an
// absence rather than a value. It is the shape of an error or raise slot a declaration
// leaves empty, since no value has type `never`. A default carrying a real type is still
// shown, because `Box<T = number>` written bare resolves to `Box<number>` and a reader is
// owed that.
//
// Only a trailing run is dropped, since an argument is addressed by position and an
// earlier one cannot be left out. A reference whose instantiation site had no
// declaration in reach has no Defaults and keeps every argument.
//
// `.d.ts` emission drops every trailing argument that repeats its default, not only a
// `never` one, because the two have opposite audiences. A reader of a diagnostic wants
// the concrete type a reference resolved to, and a reader of a `.d.ts` wants a file
// that reads back the way its source was written. See typeArgs in
// internal/codegen/dts_soltype.go.
func (p *namedPrinter) printedArgs(typeArgs, defaults []Type) []string {
	args := make([]string, len(typeArgs))
	for i, a := range typeArgs {
		args[i] = p.printType(a)
	}
	for i := len(args) - 1; i >= 0 && i < len(defaults); i-- {
		if defaults[i] == nil || !isNever(defaults[i]) || !Equal(typeArgs[i], defaults[i]) {
			break
		}
		args = args[:i]
	}
	return args
}

// printType renders a coalesced type. Under the lazy deep-mut form (PR 14) the
// stored type already matches the surface annotation the user wrote, so the
// printer needs no special elision pass — `&mut {a: {x}}` is stored and printed
// verbatim.
func (p *namedPrinter) printType(t Type) string {
	if p.maxDepth > 0 {
		if p.depth >= p.maxDepth && !isPrintLeaf(t) {
			return ElisionMark
		}
		p.depth++
		defer func() { p.depth-- }()
	}
	switch t := t.(type) {
	case *TypeVarType:
		// A retained type parameter renders under its assigned name; otherwise a
		// raw, un-coalesced variable. Coalesced monotype output never contains one
		// (every variable is inlined to its bounds, m1-implementation-plan Delta #1),
		// but the M2 walk records raw, var-carrying types in Info and only coalesces
		// at binding boundaries — so a consumer printing an inner node's type
		// directly may hand Print a live variable. Render it as `t{ID}` (matching
		// solver's describe()) rather than panicking. See the M2 plan §7.
		if p.names != nil {
			if name, ok := p.names[t]; ok {
				return name
			}
		}
		return "t" + strconv.Itoa(t.ID)
	case *PrimType:
		return printPrim(t.Prim)
	case *LitType:
		return printLit(t.Lit)
	case *NeverType:
		return "never"
	case *UnknownType:
		return "unknown"
	case *FunctionTopType:
		return "function"
	case *ErrorType:
		return "error"
	case *NullType:
		return "null"
	case *UndefinedType:
		return "undefined"
	case *TupleType:
		elems := make([]string, 0, len(t.Elems)+1)
		for _, e := range t.Elems {
			elems = append(elems, p.printType(e))
		}
		if t.Inexact {
			elems = append(elems, "...")
		}
		return "[" + strings.Join(elems, ", ") + "]"
	case *RestSpreadType:
		// A `...P` spread element renders with a `...` prefix so `[...P, x]` round-trips. The
		// operand prints at precPrefix so a looser operand such as a union gets parenthesized under
		// the `...`. The enclosing TupleType arm renders each element through printType, so a spread
		// element reaches here in place.
		return "..." + p.printTypeMinPrec(t.Operand, precPrefix)
	case *TemplateLitType:
		// A template literal renders `q0${i0}q1${i1}…qn`, interleaving the fixed segments with
		// each interpolation, so `on${T}` round-trips. Quasis holds one more entry than
		// Interps. Each interpolation prints with no minimum since the `${…}` braces stop anything
		// from binding across it.
		var b strings.Builder
		b.WriteString("`")
		for i, quasi := range t.Quasis {
			b.WriteString(quasi)
			if i < len(t.Interps) {
				b.WriteString("${" + p.printType(t.Interps[i]) + "}")
			}
		}
		b.WriteString("`")
		return b.String()
	case *StringIntrinsicType:
		// `Uppercase<T>` and its three siblings render under the operator's name with the operand as
		// the sole argument, so `Capitalize<K>` round-trips. The operand prints with no minimum since
		// the `<…>` brackets stop anything from binding across it.
		return t.Kind.String() + "<" + p.printType(t.Operand) + ">"
	case *ExactnessType:
		// `Exact<T>` and `Inexact<T>` render under the operator's name with the operand as the sole
		// argument, so the annotation round-trips. The operand prints with no minimum since the
		// `<…>` brackets stop anything from binding across it.
		return t.Kind.String() + "<" + p.printType(t.Operand) + ">"
	case *ObjectType:
		elems := make([]string, 0, len(t.Elems)+1)
		for _, e := range t.Elems {
			elems = append(elems, p.printObjElem(e))
		}
		if t.Inexact {
			elems = append(elems, "...")
		}
		return "{" + strings.Join(elems, ", ") + "}"
	case *UniqueSymbolType:
		return p.printUniqueSymbol(t)
	case *RegexType:
		// A regex type renders as the source wrote it, delimiters and flags included.
		return t.Source
	case *SelfType:
		// A `Self` renders as the word the source wrote, not as the class it was declared in.
		// That is the whole point of keeping it a kind of its own: `me(&self) -> Self` on a
		// class A reads back as `-> Self` rather than `-> A`, so a reader can tell it means the
		// receiver's class. A substituted member carries the receiver's ClassType instead and
		// never reaches this arm.
		return "Self"
	case *ClassType:
		// A ClassType renders under its bare display name, with a `<...>` argument list
		// when it has arguments: `Point`, `Box<number>`, `Ref<'x, number>`. Lifetime
		// arguments render first, then type arguments, so a class holding borrowed data
		// shows its lifetime before its element type. The qualified Name carries a
		// namespace prefix for registry keying, stripped here for display. Lt and the
		// `mut` borrow forms come from a RefType wrapper, not this arm.
		name := classDisplayName(t.Name)
		if t.Variant {
			// An enum variant renders qualified by its enum, `Color.RGB`, so variants of
			// two enums sharing a name stay distinct; a plain class strips to its bare name.
			name = enumVariantDisplayName(t.Name)
		}
		if p.qualify {
			name = t.Name // full qualified name for a collision-free identity key
		}
		args := p.printedArgs(t.TypeArgs, t.Defaults)
		if len(args) == 0 && len(t.LifetimeArgs) == 0 {
			return name
		}
		parts := make([]string, 0, len(t.LifetimeArgs)+len(args))
		for _, la := range t.LifetimeArgs {
			parts = append(parts, p.printLifetime(la))
		}
		parts = append(parts, args...)
		return name + "<" + strings.Join(parts, ", ") + ">"
	case *AliasType:
		// An alias reference renders under its own name, with a `<...>` argument list when
		// a generic reference supplies arguments: `Point`, `Box<number>`, `Foo<'a>`. Lifetime
		// arguments render first, then type arguments, matching the ClassType order. The
		// qualified Name carries a namespace prefix for registry keying, stripped here for
		// display, the same way a class name is. Rendering the name rather than the expanded
		// body is the point of the alias, so `val p: Point = {x: 1}` shows `Point`.
		name := classDisplayName(t.Name)
		if p.qualify {
			name = t.Name // full qualified name for a collision-free identity key
		}
		args := p.printedArgs(t.TypeArgs, t.Defaults)
		if len(args) == 0 && len(t.LifetimeArgs) == 0 {
			return name
		}
		parts := make([]string, 0, len(t.LifetimeArgs)+len(args))
		for _, la := range t.LifetimeArgs {
			parts = append(parts, p.printLifetime(la))
		}
		parts = append(parts, args...)
		return name + "<" + strings.Join(parts, ", ") + ">"
	case *FuncType:
		return p.funcLifetimePrefix(t) + "fn " + p.printFuncTail(t)
	case *KeyofType:
		// `keyof T`. The operand prints at
		// precPrefix so a looser operand such as a union gets parenthesized: `keyof (A | B)`.
		return "keyof " + p.printTypeMinPrec(t.Operand, precPrefix)
	case *IndexType:
		// `T[K]`. The target prints at precAtom so a looser target such as a union or a
		// `keyof` gets parenthesized: `(A | B)["x"]`, `(keyof T)[K]`. The index sits inside
		// the brackets, where nothing can bind across it, so it prints with no minimum.
		return p.printTypeMinPrec(t.Target, precAtom) + "[" + p.printType(t.Index) + "]"
	case *TypeofType:
		// `typeof x`, the value reference the source wrote. The resolved value type is not
		// rendered — the query stays symbolic, so `keyof typeof x` prints as written.
		if p.showIDs && t.Ty != nil {
			return "typeof " + t.Ident + "#(" + p.printType(t.Ty) + ")"
		}
		return "typeof " + t.Ident
	case *CondType:
		// `if Check : Extends { Then } else { Else }`, the surface conditional-type syntax the
		// parser reads and the AST printer writes. Each operand prints with no minimum precedence:
		// the `:`, `{`, `}`, and `else` delimiters bound every position, so none can bind across a
		// neighbor and none needs parens.
		return "if " + p.printType(t.Check) + " : " + p.printType(t.Extends) +
			" { " + p.printType(t.Then) + " } else { " + p.printType(t.Else) + " }"
	case *InferType:
		// The binder renders `infer U`, the clause the source wrote in the Extends operand, and a
		// reference to that name renders as the bare `U`, so a stored conditional round-trips to
		// `if T : [infer U] { U } else { boolean }`.
		if t.IsWildcardInfer() {
			// An anonymous binder round-trips to the `_` the source wrote.
			return t.Name
		}
		if t.Binder {
			return "infer " + t.Name
		}
		return t.Name
	case *MappedKeyType:
		// A mapped type's key variable renders as the bare name the source bound it under, so a
		// stored mapped type round-trips to `{[K]: T[K] for K in keyof T}`.
		return t.Name
	case *RecursiveType:
		// `μX0.<body>`, the μ form for a recursive type. Escalier has no surface syntax for one, so
		// this is the standard notation rather than a mirror of a parser form.
		//
		// The body prints at precAtom, so it is parenthesized unless it is already self-delimiting.
		// A μ binder is greedy, meaning it extends to the end of the enclosing form, so a body that
		// could run on has to be bounded here or it would swallow whatever follows the knot:
		// `μX0.number | X0` beside a `| string` would read as one three-member union. An object,
		// tuple, or bare name carries its own delimiter and needs nothing, which is why the common
		// `μX0.{next: X0}` stays bare. Bounding the body here is also what makes the knot an atom,
		// so it never needs parens of its own at the use site.
		return "μ" + t.Binder.DisplayName() + "." + p.printTypeMinPrec(t.Body, precAtom)
	case *RecursiveVarType:
		// A reference to the enclosing knot's binder renders as that binder's bare name, so
		// `μX0.{next: X0}` names one binding twice.
		return t.DisplayName()
	case *GeneratorType:
		// A generator that can raise renders its raise type as a fourth argument,
		// `Generator<Y, R, N, E>`, the same shape `Promise<T, E>` takes. One that cannot
		// resolves its Throws to `never` and renders three arguments.
		slots := p.printType(t.Yield) + ", " + p.printType(t.Ret) + ", " + p.printType(t.Next)
		if t.Raises() {
			slots += ", " + p.printType(t.Throws)
		}
		return t.Name() + "<" + slots + ">"
	case *RefType:
		// A borrow leads with `&`, then the lifetime name when it is load-bearing, then
		// `mut`. The four forms are:
		//
		//	&{x}        &mut {x}        &'a {x}        &'a mut {x}
		//
		// The inner prints at precPrefix so a looser inner such as a union or function
		// gets parenthesized. Under the lazy deep-mut form (PR 14) the inner is the
		// bare shape the user wrote, so it prints verbatim with no elision pass.
		return p.refBorrowPrefix(t) + p.printTypeMinPrec(t.Inner, precPrefix)
	case *UnionType:
		parts := make([]string, 0, len(t.Types))
		for _, m := range t.Types {
			parts = append(parts, p.printTypeMinPrec(m, precUnion))
		}
		if p.sortMembers {
			sort.Strings(parts)
		}
		return strings.Join(parts, " | ")
	case *IntersectionType:
		parts := make([]string, len(t.Types))
		for i, m := range t.Types {
			parts[i] = p.printTypeMinPrec(m, precIntersection)
		}
		if p.sortMembers {
			sort.Strings(parts)
		}
		return strings.Join(parts, " & ")
	case *NegationType:
		// `~T`, the standard set-theoretic notation, matching the `~` surface syntax the parser
		// reads and the AST printer writes. The operand prints at precPrefix, so a union renders
		// `~(A | B)`, an intersection `~(A & B)`, a function `~(fn () -> number)`, and an atom
		// stays bare as `~number`.
		return "~" + p.printTypeMinPrec(t.Inner, precPrefix)
	case *SkolemType:
		// A skolem renders under its source parameter name. A diagnostic's operands and
		// a type parameter read inside its own function display one.
		if p.showIDs {
			return t.Name + "#" + strconv.Itoa(t.ID)
		}
		return t.Name
	}
	panic(fmt.Sprintf("printType: unhandled %T", t))
}

// printMapped renders a mapped member in the surface syntax the parser reads and the AST printer
// writes. The enclosing object supplies the braces and any trailing `...`, the same way it does for
// an ordinary member.
//
// A member that does not remap its keys renders in the shorthand, `readonly [Key: Keys]?: Value`.
// The brackets are free to hold the key variable and its constraint, so nothing needs a trailing
// `for Key in Keys`. `{[K]: T[K] for K in keyof T}` therefore renders `{[K: keyof T]: T[K]}`, and
// its `?`-adding twin renders `{[K: keyof T]?: T[K]}`. An `if Check : Extends` filter trails the
// value in either form.
//
// A member that remaps its keys renders long, `readonly [Name]+?: Value for Key in Keys`, because
// the remapping expression occupies the brackets the shorthand needs for the constraint.
//
// Every operand prints with no minimum precedence: the brackets, the `:`, and the `for`, `in`, and
// `if` keywords bound each position, so none can bind across a neighbor.
func (p *namedPrinter) printMapped(t *MappedElem) string {
	out := ""
	switch t.Readonly {
	case ModAdd:
		out += "readonly "
	case ModRemove:
		out += "-readonly "
	case ModNone:
	}
	if MappedShorthandForm(t) {
		out += "[" + t.Key.Name + ": " + p.printType(t.Keys) + "]"
		out += ShorthandOptionalMarker(t.Optional)
	} else {
		out += "[" + p.printType(t.Name) + "]"
		switch t.Optional {
		case ModAdd:
			out += "+?"
		case ModRemove:
			out += "-?"
		case ModNone:
		}
	}
	out += ": " + p.printType(t.Value)
	if !MappedShorthandForm(t) {
		out += " for " + t.Key.Name + " in " + p.printType(t.Keys)
	}
	if t.Check != nil && t.Extends != nil {
		out += " if " + p.printType(t.Check) + " : " + p.printType(t.Extends)
	}
	return out
}

// ShorthandOptionalMarker renders a mapped member's `?` marker as the shorthand spells it, `?` where
// the long form writes `+?`. Exported so the solver's renderer shares it rather than copying it.
func ShorthandOptionalMarker(mod MappedModifier) string {
	switch mod {
	case ModAdd:
		return "?"
	case ModRemove:
		return "-?"
	case ModNone:
		return ""
	}
	panic(fmt.Sprintf("indexSigOptional: unhandled MappedModifier %v", mod))
}

// printObjElem renders one object member in Escalier surface syntax. Each kind has
// its own form:
//
//   - a property renders `name: T` with the `readonly` and `?` markers;
//   - a method renders `name(params) -> ret` per overload arm, arms joined by "; "
//     so the arm boundary stays distinct from the outer ", " between members;
//   - a getter renders `get name(&self) -> T`, or `get name() -> T` when static;
//   - a setter renders `set name(&mut self, value: T)`, or `set name(value: T)` when static;
//   - a constructor renders `new (params) -> ret`, the unnamed call signature of a
//     class value.
//
// A getter's or setter's self receiver renders through the same shorthand as a
// method's. It panics on an unknown element kind, matching AsProperty.
func (p *namedPrinter) printObjElem(e ObjTypeElem) string {
	switch e := e.(type) {
	case *MappedElem:
		return p.printMapped(e)
	case *PropertyElem:
		opt := ""
		if e.Optional {
			opt = "?"
		}
		ro := ""
		if e.Readonly {
			ro = "readonly "
		}
		return ro + p.printObjectKey(e.Name) + opt + ": " + p.printType(e.Type)
	case *MethodElem:
		opt := ""
		if e.Optional {
			opt = "?"
		}
		arms := make([]string, len(e.Signatures))
		for i, sig := range e.Signatures {
			arms[i] = p.funcLifetimePrefix(sig) + p.printObjectKey(e.Name) + opt + p.printFuncTail(sig)
		}
		return strings.Join(arms, "; ")
	case *GetterElem:
		recv := ""
		if e.SelfParam != nil {
			recv = p.printSelfReceiver(e.SelfParam)
		}
		clause := p.printThrowsClause(e.ThrowsOrNever())
		if clause == "" {
			return "get " + p.printObjectKey(e.Name) + "(" + recv + ") -> " + p.printType(e.Type)
		}
		// `-> R` is greedy, so a function-typed return is parenthesized once a clause
		// follows it, the same bound printFuncBody puts on a signature's return.
		return "get " + p.printObjectKey(e.Name) + "(" + recv + ") -> " +
			p.printTypeMinPrec(e.Type, precUnion) + clause
	case *SetterElem:
		recv := ""
		if e.SelfParam != nil {
			recv = p.printSelfReceiver(e.SelfParam) + ", "
		}
		// A setter built without a source pattern names its parameter `value`, the name
		// TypeScript's lib files give a setter's parameter.
		name, ok := printPat(e.Param.Pattern)
		if !ok {
			name = "value"
		}
		// The value is a parameter, so a function type with no lifetime renders as it does in
		// a parameter list.
		p.inParams++
		param := p.printType(e.Param.Type)
		p.inParams--
		return "set " + p.printObjectKey(e.Name) + "(" + recv + name + ": " + param + ")" +
			p.printThrowsClause(e.ThrowsOrNever())
	case *ConstructorElem:
		// A class value's constructor renders as the unnamed call signature
		// `new (params) -> ret`, one per declared constructor. An overloaded constructor
		// renders its arms the way an overloaded method does, joined by `; `.
		arms := make([]string, len(e.Signatures))
		for i, sig := range e.Signatures {
			arms[i] = "new " + p.printFuncTail(sig)
		}
		return strings.Join(arms, "; ")
	case *CallableElem:
		// A call signature renders unnamed, `(params) -> ret`, the way the source writes it
		// among an object's members. An overloaded one renders its arms joined by `; `, as a
		// constructor and a method do.
		arms := make([]string, len(e.Signatures))
		for i, sig := range e.Signatures {
			arms[i] = p.printFuncTail(sig)
		}
		return strings.Join(arms, "; ")
	case *SpreadElem:
		// A `...A` spread renders inline among the object's fields, so `{...A, x: T}` round-trips
		// to the source. The operand prints at precPrefix, so a looser one such as a union gets
		// parenthesized.
		return "..." + p.printTypeMinPrec(e.Type, precPrefix)
	}
	panic(fmt.Sprintf("printObjElem: unhandled ObjTypeElem %T", e))
}

// classDisplayName strips the dep_graph namespace prefix off a qualified class
// name for display, so "Geometry.Point" renders as "Point". A bare name with no
// dot is returned unchanged.
func classDisplayName(qname string) string {
	if i := strings.LastIndex(qname, "."); i >= 0 {
		return qname[i+1:]
	}
	return qname
}

// enumVariantDisplayName renders an enum variant's qualified name as `Enum.Variant` —
// the last two dot-components — stripping any dep_graph namespace prefix while keeping
// the enum qualifier. A root-namespace `Color.RGB` and a namespaced `Geo.Color.RGB`
// both render `Color.RGB`. A name with fewer than two components is returned unchanged.
func enumVariantDisplayName(qname string) string {
	last := strings.LastIndex(qname, ".")
	if last < 0 {
		return qname
	}
	if prev := strings.LastIndex(qname[:last], "."); prev >= 0 {
		return qname[prev+1:]
	}
	return qname
}

// refBorrowPrefix renders the borrow prefix of a RefType: "&" or "&'a " for an
// immutable borrow, and "&mut " or "&'a mut " for a mutable borrow. The RefType arm and the
// method self-receiver share it so a borrow renders the same in both places.
func (p *namedPrinter) refBorrowPrefix(t *RefType) string {
	prefix := ""
	if t.Lt != nil {
		prefix = "&"
		if name := p.borrowLifetimeName(t.Lt); name != "" {
			prefix += name + " "
		}
	}
	if t.Mut {
		prefix += "mut "
	}
	return prefix
}

// funcLifetimePrefix renders the lifetime of a function type. It returns "'a " for
// `'a fn () -> R`, and the empty string when the lifetime elides. A function with no
// lifetime holds no borrow, so it renders "'static " inside a parameter list and the empty
// string elsewhere.
func (p *namedPrinter) funcLifetimePrefix(t *FuncType) string {
	if t.Lt == nil {
		if p.inParams > 0 {
			return "'static "
		}
		return ""
	}
	if name := p.borrowLifetimeName(t.Lt); name != "" {
		return name + " "
	}
	return ""
}

// printSelfReceiver renders a method's receiver as the Rust-style shorthand, reading
// it back from the desugared receiver type. An owned receiver `Self` renders `self`.
// The `&Self` and `&mut Self` receivers render `&self` and `&mut self` through the
// shared borrow prefix, so a named borrow lifetime renders `&'a self`. A `mut self`
// receiver has the type `Self`, since its `mut` belongs to the `self` binding, so it
// renders `self`.
func (p *namedPrinter) printSelfReceiver(sp *FuncParam) string {
	if ref, ok := sp.Type.(*RefType); ok {
		return p.refBorrowPrefix(ref) + "self"
	}
	return "self"
}

// printFuncTail renders the "(params) -> ret" portion of a function, without the
// leading "fn" keyword. Kept as a separate helper so PrintAsScheme can compose it
// with a <...> quantifier prefix without byte-slicing the "fn " back off.
//
// A method's self receiver renders first as its shorthand, so an instance method
// reads `(&self, x: T) -> R` or `(&mut self) -> R`. PR4 markers follow: an optional
// parameter renders as `x?: T`, and an INEXACT function renders a trailing `...`
// entry (`fn (x: T, ...) -> R`) so the exactness it carries round-trips to surface
// syntax. An exact function with no receiver renders with no marker.
func (p *namedPrinter) printFuncTail(t *FuncType) string {
	// The signature's own type parameters are in scope only inside it, so their names are
	// released on the way out and a sibling signature is free to reuse them.
	scoped := p.bindTypeParams(t.TypeParams)
	defer p.releaseNames(scoped)
	defer p.scopeLifetimeNames(t.LifetimeParams)()
	binders := append(p.typeParamBinders(t.TypeParams), p.lifetimeParamBinders(t.LifetimeParams)...)
	prefix := ""
	if len(binders) > 0 {
		prefix = "<" + strings.Join(binders, ", ") + ">"
	}
	return prefix + p.printFuncBody(t, p.whereClause(t.TypeParams))
}

// printFuncBody renders the "(receiver, params) -> ret" portion with NO quantifier
// prefix, so a caller that emits its own combined prefix — PrintAsSchemeWith merging
// scheme-bound variables with the function's own type parameters — does not render the
// type parameters twice. The body may reference the type parameters, so a caller must
// register their names with nameTypeParams first. where is the rendered `where` clause
// the caller built from the binders in scope, or the empty string, and it follows the
// throws clause.
func (p *namedPrinter) printFuncBody(t *FuncType, where string) string {
	ps := p.printParamList(t)
	if p.record == nil || p.record.fn != t {
		return p.printFuncBodyFrom(t, ps, where)
	}
	first := 0
	if t.SelfParam != nil {
		first = 1
	}
	p.record.ranges = paramRanges(ps, first, len(t.Params))
	p.record.body = p.printFuncBodyFrom(t, ps, where)
	return p.record.body
}

// paramRanges returns the byte range of each of the n entries ps[first:first+n] within
// "(" + strings.Join(ps, ", ") + ")", where ps is a rendered parameter list.
func paramRanges(ps []string, first, n int) [][2]int {
	ranges := make([][2]int, 0, n)
	off := len("(")
	for i, s := range ps {
		if i >= first && i < first+n {
			ranges = append(ranges, [2]int{off, off + len(s)})
		}
		off += len(s) + len(", ")
	}
	return ranges
}

// printFuncBodyFrom renders the "(params) -> ret" portion of t from ps, the entries of its
// rendered parameter list, and where, its rendered `where` clause.
func (p *namedPrinter) printFuncBodyFrom(t *FuncType, ps []string, where string) string {
	// A `throws T` clause renders after the return type, matching the surface syntax, and
	// a `where` clause after that.
	clause := p.printThrowsClause(t.ThrowsOrNever()) + where
	if clause == "" {
		return "(" + strings.Join(ps, ", ") + ") -> " + p.printType(t.Ret)
	}
	// `-> R` is greedy, so a function-typed return is parenthesized once a clause follows
	// it — `fn () -> (fn () -> number) throws string` — or the clause re-reads as the inner
	// function's. precUnion bounds a function type and nothing else, precFunc being the
	// only precedence below it.
	return "(" + strings.Join(ps, ", ") + ") -> " + p.printTypeMinPrec(t.Ret, precUnion) + clause
}

// printParamList renders the receiver and each parameter of t, with inParams raised while
// it does.
func (p *namedPrinter) printParamList(t *FuncType) []string {
	p.inParams++
	defer func() { p.inParams-- }()
	ps := make([]string, 0, len(t.Params)+2)
	if t.SelfParam != nil {
		ps = append(ps, p.printSelfReceiver(t.SelfParam))
	}
	for i, param := range t.Params {
		rest := ""
		if param.Rest {
			rest = "..." // a typed rest param renders `...xs: T`
		}
		opt := ""
		if param.Optional {
			opt = "?"
		}
		ps = append(ps, rest+paramName(param, i)+opt+": "+p.printType(param.Type))
	}
	if t.Inexact {
		ps = append(ps, "...")
	}
	return ps
}

// whereClause renders ` where L: P, …` with one relation per parameter of tps that has a
// declared lower bound, or the empty string when none has. Several lower bounds on one
// parameter are a union and join with ` | `. Every variable the bounds name must be bound
// to its name first, as for typeParamSuffix.
func (p *namedPrinter) whereClause(tps []*TypeParam) string {
	var relations []string
	for _, tp := range tps {
		if lowers := tp.DeclaredLowerBounds(); len(lowers) > 0 {
			relations = append(relations, p.joinTypes(lowers, " | ", precUnion)+": "+p.printType(tp.Var))
		}
	}
	if len(relations) == 0 {
		return ""
	}
	return " where " + strings.Join(relations, ", ")
}

// printThrowsClause renders a signature's ` throws T` suffix, or the empty string when
// there is nothing to raise. A member that raises nothing resolves to `never` and renders
// no clause, so `fn () -> number` and `get x(&self) -> number` stay the common forms. That
// covers a coalesced throws variable nothing reached as well as a signature minted with no
// clause at all. The clause needs no minimum precedence: it is last, so nothing can bind
// across its right edge.
func (p *namedPrinter) printThrowsClause(throws Type) string {
	if isNever(throws) {
		return ""
	}
	return " throws " + p.printType(throws)
}

// isNever reports whether t is the `never` type.
func isNever(t Type) bool {
	_, never := t.(*NeverType)
	return never
}

// typeParamBinders renders each type parameter as a binder string — `U`, `U: T` for an
// upper bound, `U = D` for a default, or `U: T = D` for both — without the surrounding
// `<>`. The upper bound is the parameter's DeclaredUpperBounds, and several render joined
// by ` & `. A lower bound renders in the `where` clause instead, through whereClause.
//
// The parameters must be bound first, through bindTypeParams. Each binder then renders
// under its own name, and a binder whose bound or default names a sibling parameter
// renders that name too. Callers that build a combined quantifier prefix, such as
// PrintAsSchemeWith, join these with the scheme's free variables and lifetimes into one
// list.
func (p *namedPrinter) typeParamBinders(tps []*TypeParam) []string {
	binders := make([]string, len(tps))
	for i, tp := range tps {
		// Reading the declared bound is what renders `pick<T: U>` on a `C<number>` as
		// `<T: number>`. printType gives the registered source name, else t{ID}.
		binders[i] = p.printType(tp.Var) + p.typeParamSuffix(tp.DeclaredUpperBounds(), tp.Default)
	}
	return binders
}

// typeParamSuffix renders what follows a binder's name, which is `: Bound` for an upper
// bound and ` = Default` for a default, in that order. A parameter with neither renders the
// empty string, so a caller joins it to the name unconditionally. Several upper bounds are
// an intersection and join with ` & `. A lower bound renders in the `where` clause after
// the signature, through whereClause.
//
// Every variable the bounds and the default name must be bound to its name first, since a
// bound naming a sibling parameter renders that sibling's name.
func (p *namedPrinter) typeParamSuffix(bounds []Type, dflt Type) string {
	var s string
	if len(bounds) > 0 {
		s += ": " + p.joinTypes(bounds, " & ", precIntersection)
	}
	if dflt != nil {
		s += " = " + p.printType(dflt)
	}
	return s
}

// joinTypes renders each type and joins the results with sep, the operator whose
// precedence is minPrec. When there are several, a type that binds more loosely than
// that operator is parenthesized, so the bounds `number | string` and `boolean` render
// `(number | string) & boolean`. A lone type is rendered bare.
func (p *namedPrinter) joinTypes(types []Type, sep string, minPrec int) string {
	if len(types) == 1 {
		return p.printType(types[0])
	}
	rendered := make([]string, len(types))
	for j, t := range types {
		rendered[j] = p.printTypeMinPrec(t, minPrec)
	}
	return strings.Join(rendered, sep)
}

// nameLifetimeParams registers each lifetime parameter's variable under its source name
// in the printer's ltNames map, so a use of the parameter inside the receiver, params,
// return, or another parameter's bound renders as that name rather than the raw `'l{ID}`
// debug form. It allocates the map lazily, since plain Print starts with none. It is the
// lifetime-sort twin of nameTypeParams.
func (p *namedPrinter) nameLifetimeParams(lps []*LifetimeParam) {
	if len(lps) == 0 {
		return
	}
	if p.ltNames == nil {
		p.ltNames = map[*LifetimeVar]string{}
	}
	for _, lp := range lps {
		if lp.Name != "" {
			p.ltNames[lp.Var] = lp.Name
		}
	}
}

// scopeLifetimeNames registers each parameter's name the way nameLifetimeParams does and
// returns the call that puts back whatever each variable was named before. A signature's own
// lifetime parameters are then in scope only inside it, the way releaseNames scopes its type
// parameters, and a variable an enclosing prefix named keeps that name afterwards.
//
// A parameter with no name is one the body inferred, and it takes the first of 'a, 'b, … that
// no name in scope and no named parameter of the same signature claims, so a method whose
// borrow the body tied to its return renders `t<'a>(q: &'a {x: number}) -> &'a {x: number}`.
func (p *namedPrinter) scopeLifetimeNames(lps []*LifetimeParam) func() {
	if len(lps) == 0 {
		return func() {}
	}
	type prior struct {
		name string
		had  bool
	}
	saved := make(map[*LifetimeVar]prior, len(lps))
	taken := set.NewSet[string]()
	for _, name := range p.ltNames {
		taken.Add(name)
	}
	for _, lp := range lps {
		if lp.Name != "" {
			taken.Add(lp.Name)
		}
	}
	if p.ltNames == nil {
		p.ltNames = map[*LifetimeVar]string{}
	}
	next := 0
	for _, lp := range lps {
		if _, done := saved[lp.Var]; !done {
			name, had := p.ltNames[lp.Var]
			saved[lp.Var] = prior{name: name, had: had}
		}
		name := lp.Name
		if name == "" {
			for name = lifetimeParamName(next); taken.Contains(name); name = lifetimeParamName(next) {
				next++
			}
			next++
			taken.Add(name)
		}
		p.ltNames[lp.Var] = name
	}
	return func() {
		for v, was := range saved {
			if was.had {
				p.ltNames[v] = was.name
			} else {
				delete(p.ltNames, v)
			}
		}
	}
}

// lifetimeParamBinders renders each lifetime parameter as a binder string — `'a`, or
// `'b: 'a` for an outlives bound and `'b: 'a & 'c` for several — without the surrounding
// `<>`. The bound is the parameter's declared outlives list. nameLifetimeParams must run
// first so a binder that references another parameter renders under its name. It is the
// lifetime-sort twin of typeParamBinders, joined into the same combined quantifier
// prefix so a method renders `fn <U, 'a>(...)`.
func (p *namedPrinter) lifetimeParamBinders(lps []*LifetimeParam) []string {
	return p.lifetimeParamBindersWith(lps, nil)
}

// lifetimeParamBindersWith renders each of lps as a binder string, as lifetimeParamBinders
// describes, with the bounds extra lists for the parameter's variable after the ones it
// declares. A bound already declared is not repeated. A nil extra adds nothing.
func (p *namedPrinter) lifetimeParamBindersWith(lps []*LifetimeParam, extra map[*LifetimeVar][]*LifetimeVar) []string {
	binders := make([]string, len(lps))
	for i, lp := range lps {
		var rendered []string
		seen := set.NewSet[string]()
		add := func(b Lifetime) {
			name := p.printLifetime(b)
			if !seen.Contains(name) {
				seen.Add(name)
				rendered = append(rendered, name)
			}
		}
		for _, b := range lp.Bounds {
			add(b)
		}
		for _, b := range extra[lp.Var] {
			add(b)
		}
		s := p.printLifetime(lp.Var)
		if len(rendered) > 0 {
			s += ": " + strings.Join(rendered, " & ")
		}
		binders[i] = s
	}
	return binders
}

// paramName renders p.Pattern. M1's only Pat concrete is IdentPat; a nil or
// otherwise-unknown pattern falls back to a positional name ("arg0", "arg1",
// ...). M2's destructuring Pat concretes add their own arms here. The optional
// `?` marker is appended by printFuncTail, not here, so callers that only want
// the bare name (none today) stay unaffected.
func paramName(p *FuncParam, i int) string {
	if s, ok := printPat(p.Pattern); ok {
		return s
	}
	return "arg" + strconv.Itoa(i)
}

// printPat renders a parameter pattern in Escalier surface syntax (M4 E1). A
// pattern carries only sub-patterns and literal values, never a Type, so it
// renders without the namedPrinter's type context. ok=false for a nil or unknown
// pattern, so paramName falls back to a positional name.
func printPat(pat Pat) (string, bool) {
	switch p := pat.(type) {
	case *IdentPat:
		return p.Name, true
	case *WildcardPat:
		return "_", true
	case *LitPat:
		return printLit(p.Lit), true
	case *NullPat:
		return "null", true
	case *UndefinedPat:
		return "undefined", true
	case *TuplePat:
		parts := make([]string, len(p.Elems))
		for i, e := range p.Elems {
			s, ok := printPat(e)
			if !ok {
				s = "_"
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	case *RestPat:
		s, ok := printPat(p.Pattern)
		if !ok {
			s = "_"
		}
		return "..." + s, true
	case *ObjectPat:
		parts := make([]string, 0, len(p.Fields)+1)
		for _, f := range p.Fields {
			// A shorthand `{x}` is a field whose value is the IdentPat `x`, so render
			// it as the bare key. Any other sub-pattern renders `name: subpat`.
			if ip, ok := f.Value.(*IdentPat); ok && ip.Name == f.Name {
				parts = append(parts, printObjectKeyName(f.Name))
				continue
			}
			s, ok := printPat(f.Value)
			if !ok {
				s = "_"
			}
			parts = append(parts, printObjectKeyName(f.Name)+": "+s)
		}
		// A rest renders after the named fields, the only position the source may
		// write it at.
		if p.Rest != nil {
			s, ok := printPat(p.Rest)
			if !ok {
				s = "_"
			}
			parts = append(parts, "..."+s)
		}
		return "{" + strings.Join(parts, ", ") + "}", true
	case *ExtractorPat:
		parts := make([]string, len(p.Args))
		for i, a := range p.Args {
			s, ok := printPat(a)
			if !ok {
				s = "_"
			}
			parts[i] = s
		}
		return p.Name + "(" + strings.Join(parts, ", ") + ")", true
	case *InstancePat:
		obj, ok := printPat(p.Object)
		if !ok {
			obj = "{}"
		}
		return p.ClassName + " " + obj, true
	}
	return "", false
}

// printObjectKeyName renders an object property name as Escalier surface syntax:
// a bare label when the name is a valid identifier, otherwise a quoted string
// key (e.g. "a-b", a key that came from a string-literal property). This keeps
// the rendered object parseable; an unquoted "a-b" would corrupt the type.
//
// A member keyed off a symbol is stored under a reserved name and rendered as a
// computed key through DisplayMemberName. `@@iterator` reads as `[Symbol.iterator]`,
// which re-parses as the same key where the quoted fallback would not. A member keyed
// off `declare val sym: unique symbol` reads as `[sym]`.
func printObjectKeyName(name string) string {
	if IsSymbolMemberName(name) {
		return DisplayMemberName(name)
	}
	if isIdent(name) {
		return name
	}
	return strconv.Quote(name)
}

// printObjectKey renders an object type's member name the way printObjectKeyName does,
// except that under symbolIDs a member keyed off a unique symbol reads as
// `[unique symbol#0]`, so two symbols that share a name render apart.
func (p *namedPrinter) printObjectKey(name string) string {
	if p.symbolIDs {
		if sym, isUnique := UniqueSymbolOfMemberName(name); isUnique {
			return "[" + p.printUniqueSymbol(sym) + "]"
		}
	}
	return printObjectKeyName(name)
}

// printUniqueSymbol renders a unique symbol's own type. A symbol a declaration names
// renders as the query TypeScript writes for it, so `declare val sym: unique symbol`
// gives `typeof sym`. A symbol with no name, or any symbol under symbolIDs, renders as
// the kind and the id that tells two apart, `unique symbol#0`.
func (p *namedPrinter) printUniqueSymbol(t *UniqueSymbolType) string {
	if t.Name != "" && !p.symbolIDs {
		return "typeof " + t.Name
	}
	return "unique symbol#" + strconv.Itoa(t.ID)
}

// isIdent reports whether name is a valid Escalier identifier: non-empty, with a
// leading letter or underscore and letter/underscore/digit runes thereafter.
func isIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' {
				return false
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

// printPrim maps a Prim to its Escalier surface name.
func printPrim(p Prim) string {
	switch p {
	case NumPrim:
		return "number"
	case StrPrim:
		return "string"
	case BoolPrim:
		return "boolean"
	case SymPrim:
		return "symbol"
	case BigIntPrim:
		return "bigint"
	}
	panic(fmt.Sprintf("printPrim: unhandled Prim %d", p))
}

// printLit renders a literal value in Escalier surface syntax.
func printLit(lit Lit) string {
	switch lit := lit.(type) {
	case *StrLit:
		return strconv.Quote(lit.Value)
	case *NumLit:
		// 64-bit precision, matching solver's describe() (see its comment):
		// NumLit.Value is a float64, so bitSize 32 would round-trip through
		// float32 and misrender values beyond float32's range/mantissa.
		return strconv.FormatFloat(lit.Value, 'f', -1, 64)
	case *BoolLit:
		return strconv.FormatBool(lit.Value)
	}
	panic(fmt.Sprintf("printLit: unhandled Lit %T", lit))
}
