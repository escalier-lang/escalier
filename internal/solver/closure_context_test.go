package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// closureContextPrelude declares the receiver the closures below index. A dynamic read `p[k]`
// is supported only when `k` has a type while the body is checked, so each body that indexes
// `p` shows that its parameter took the context's `"x" | "y"`.
const closureContextPrelude = `
type Point = {x: number, y: number}
declare val p: Point
class Box { v: number }
`

// TestClosureParamTakesContextType covers an unannotated closure parameter in each context
// that gives it a type: a call argument, the initializer of an annotated binding, a store into
// a typed field or element, and the return of a function whose return type is written. Each
// body indexes `p` with the parameter, which is supported only when the parameter has its
// context's type while the body is checked.
func TestClosureParamTakesContextType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		src     string
		binding string
		want    string
	}{
		{
			name: "CallArgument",
			src: `
declare fn each(f: fn (k: "x" | "y") -> number) -> number
val got = each(fn (k) { return p[k] })`,
			binding: "got",
			want:    "number",
		},
		{
			name:    "AnnotatedBinding",
			src:     `val got: fn (k: "x" | "y") -> number = fn (k) { return p[k] }`,
			binding: "got",
			want:    `fn (k: "x" | "y") -> number`,
		},
		{
			name: "StoreIntoField",
			src: `
fn got() -> number {
  val mut o: {f: fn (k: "x" | "y") -> number} = {f: fn (k) { return 0 }}
  o.f = fn (k) { return p[k] }
  return o.f("x")
}`,
			binding: "got",
			want:    "fn () -> number",
		},
		{
			name: "StoreIntoElement",
			src: `
fn got() -> undefined {
  val mut fs: Array<fn (k: "x" | "y") -> number> = []
  fs[0] = fn (k) { return p[k] }
  return undefined
}`,
			binding: "got",
			want:    "fn () -> undefined",
		},
		{
			name: "StoreThroughConstantStringKey",
			src: `
fn got() -> undefined {
  val mut o: {f: fn (k: "x" | "y") -> number} = {f: fn (k) { return 0 }}
  o["f"] = fn (k) { return p[k] }
  return undefined
}`,
			binding: "got",
			want:    "fn () -> undefined",
		},
		{
			name: "StoreIntoNestedField",
			src: `
fn got() -> undefined {
  val mut o: {inner: {f: fn (k: "x" | "y") -> number}} = {inner: {f: fn (k) { return 0 }}}
  o.inner.f = fn (k) { return p[k] }
  return undefined
}`,
			binding: "got",
			want:    "fn () -> undefined",
		},
		{
			// `k` takes its type from the annotation, and `b` keeps a variable since its type
			// names the annotation's own `'a`.
			name:    "LifetimeGenericAnnotationTypesItsOtherParameters",
			src:     `val got: fn <'a>(b: &'a Box, k: "x" | "y") -> &'a Box = fn (b, k) { val n = p[k] return b }`,
			binding: "got",
			want:    "fn <'a>(b: &'a Box, k: \"x\" | \"y\") -> &'a Box",
		},
		{
			name:    "ReturnOfWrittenReturnType",
			src:     `fn got() -> fn (k: "x" | "y") -> number { return fn (k) { return p[k] } }`,
			binding: "got",
			want:    `fn () -> fn (k: "x" | "y") -> number`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			values, _, errs := inferSource(t, closureContextPrelude+tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values[tt.binding])
		})
	}
}

// TestClosureParamContextOwnership covers a closure whose context gives its parameter the
// borrow `&Box`. The body moves the parameter into an owned binding, which is reported at the
// moved parameter rather than at the closure.
func TestClosureParamContextOwnership(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "CallArgument",
			src: `
declare fn with(f: fn (b: &Box) -> number) -> number
val r = with(fn (b) {
  val owned: Box = b
  return 0
})`,
			want: []string{"8:20-8:21: cannot use borrowed &Box as owned Box"},
		},
		{
			name: "AnnotatedBinding",
			src: `
val f: fn (b: &Box) -> number = fn (b) {
  val owned: Box = b
  return 0
}`,
			want: []string{"7:20-7:21: cannot use borrowed &Box as owned Box"},
		},
		{
			name: "StoreIntoField",
			src: `
fn g() -> undefined {
  val mut o: {f: fn (b: &Box) -> number} = {f: fn (b) { return 0 }}
  o.f = fn (b) {
    val owned: Box = b
    return 0
  }
  return undefined
}`,
			want: []string{"9:22-9:23: cannot use borrowed &Box as owned Box"},
		},
		{
			name: "ReturnOfWrittenReturnType",
			src: `
fn mk() -> fn (b: &Box) -> number {
  return fn (b) {
    val owned: Box = b
    return 0
  }
}`,
			want: []string{"8:22-8:23: cannot use borrowed &Box as owned Box"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, errs := inferSource(t, closureContextPrelude+tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestClosureParamOverloadContext covers a closure passed to an overloaded callee. Arms that
// agree on the callback's parameter type give the parameter that type, so the body may index
// `p` with it. Arms that disagree leave the parameter a variable, which the arm the call
// selects constrains after the body is checked.
func TestClosureParamOverloadContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "ArmsAgree",
			src: `
fn on(key: string, cb: fn (k: "x" | "y") -> number) -> number { return 0 }
fn on(key: number, cb: fn (k: "x" | "y") -> number) -> string { return "" }
val r = on(1, fn (k) { return p[k] })`,
		},
		{
			name: "ArmsDisagree",
			src: `
fn on(key: string, cb: fn (k: "x" | "y") -> number) -> number { return 0 }
fn on(key: number, cb: fn (k: string) -> number) -> string { return "" }
val r = on(1, fn (k) { return p[k] })`,
			want: []string{"8:31-8:35: Unsupported: IndexExpr"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			values, _, errs := inferSource(t, closureContextPrelude+tt.src)
			if tt.want == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.want, messagesWithSpan(t, errs))
			}
			require.Equal(t, "string", values["r"])
		})
	}
}

// TestClosureParamFromObjectKeys asserts that the key a `map` callback receives over
// `Object.keys(p)` has the type `"x" | "y"` while the callback's body is checked, so the body
// may read `p[k]`.
func TestClosureParamFromObjectKeys(t *testing.T) {
	t.Parallel()

	src := `import "std:object"
		type Point = {x: number, y: number}
		val p: Point = {x: 1, y: 2}
		val vals = object.Object.keys(p).map(fn (k, ...) { return p[k] })`
	res := InferModuleAgainstStdlib(parseModule(t, src), committedTree, Options{})
	require.Empty(t, errorMessagesOf(res.Errors))
	require.Equal(t, "Array<number>", soltype.Print(inferredValueType(t, res.Scope, "vals")))
}

// TestClosureParamContextLeftToTheCheck covers contexts that leave a parameter a variable, and
// one that types a parameter for an elided return. A variable parameter is related to its
// context by the check of the closure against the context after the body.
func TestClosureParamContextLeftToTheCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		src     string
		binding string
		want    string
		errs    []string
	}{
		{
			// The arguments `1` and `2` reach `T` only after the closure is inferred.
			name: "LaterArgumentFillsTheVariable",
			src: `
declare fn apply2<T>(a: T, f: fn (x: T) -> number, b: T) -> number
val got = apply2(1, fn (x) { return 0 }, 2)`,
			binding: "got",
			want:    "number",
		},
		{
			// The closure's result reaches `T`, so `T`'s lower bounds are not all it holds.
			name: "ClosureResultFillsTheVariable",
			src: `
declare fn apply<T>(a: T, f: fn (x: T) -> T) -> T
val got = apply(1, fn (x) { return "s" })`,
			binding: "got",
			want:    `1 | "s"`,
		},
		{
			// `n` takes `number` from the annotation, and `x` keeps a variable since its type
			// is the annotation's own `T`.
			name:    "GenericAnnotationTypesItsOtherParameters",
			src:     `val got: fn <T>(x: T, n: number) -> T = fn (x, n) { val m: string = n return x }`,
			binding: "got",
			want:    "fn <T>(x: T, n: number) -> T",
			errs:    []string{"5:69-5:70: cannot constrain number <: string"},
		},
		{
			// `o` is an unannotated parameter, so it declares no field `f` when the closure is
			// stored. Nothing types `o` or `k`, so the check reports both and gives `k` an
			// `unknown` lower bound beside its variable.
			name: "StoreIntoUnannotatedParameter",
			src: `
val got = fn (mut o) {
  o.f = fn (k) { return k }
  return undefined
}`,
			binding: "got",
			want:    "fn <T0>(o: {f: 'static fn (k: T0 | unknown) -> T0}) -> undefined",
			errs: []string{
				"6:15-6:20: parameter 'mut o' has no type, and nothing the closure flows into supplies one; write its type",
				"7:13-7:14: parameter 'k' has no type, and nothing the closure flows into supplies one; write its type",
			},
		},
		{
			// A call result names no declared place, so neither store gives `k` a type, and the
			// store's own check accepts each closure.
			name: "StoreIntoCallResult",
			src: `
declare fn mk() -> &mut {f: fn (k: "x" | "y") -> number}
declare fn mks() -> &mut Array<fn (k: "x" | "y") -> number>
fn got() -> undefined {
  mk().f = fn (k) { return 0 }
  mks()[0] = fn (k) { return 0 }
  return undefined
}`,
			binding: "got",
			want:    "fn () -> undefined",
		},
		{
			// The context's borrow binds `b` at a lifetime of its own, which the closure's
			// written `-> &Box` takes as its only input.
			name:    "BorrowParameterIsAnElisionInput",
			src:     `val got: fn (b: &Box) -> &Box = fn (b) -> &Box { return b }`,
			binding: "got",
			want:    "fn <'a>(b: &'a Box) -> &'a Box",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			values, _, errs := inferSource(t, closureContextPrelude+tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.errs, messagesWithSpan(t, errs))
			}
			require.Equal(t, tt.want, values[tt.binding])
		})
	}
}
