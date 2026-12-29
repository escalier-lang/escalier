package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const callbackBorrowPrelude = `class Box<T> {
  v: T,
  map<U>(&self, f: fn (x: &T) -> U) -> Box<U> { return Box(f(&self.v)) },
  lend<U, 'a>(&'a self, f: fn (x: &'a T) -> U) -> Box<U> { return Box(f(&self.v)) },
}
declare fn read<T, U>(b: &T, f: fn (x: &T) -> U) -> U
declare fn readNamed<T, U>(b: &T, f: fn <'x>(x: &'x T) -> U) -> U
declare fn lend<T, U, 'a>(b: &'a T, f: fn (x: &'a T) -> U) -> U
declare fn edit<T, U>(b: &mut T, f: fn (x: &mut T) -> U) -> U
declare fn fold<T, U>(b: &T, z: U, f: fn (acc: U, x: &T) -> U) -> U
declare fn pick<U>(b: &{n: number}, f: fn (x: &{n: number}) -> U) -> U
declare fn pick(s: string) -> string
fn id<A>(x: A) -> A { return x }
`

// TestCallbackReturnsItsBorrow asserts what a call reports when its callback may return the
// borrow it is given. A callback type that leaves the borrow's lifetime out has to work for any
// lifetime, so the borrow cannot be part of `U`. One that names the enclosing signature's
// lifetime ties the result to the argument.
func TestCallbackReturnsItsBorrow(t *testing.T) {
	const escape = "this function keeps a borrow of its argument after it returns, but the type it is checked against does not say how long that borrow lives"
	tests := []struct {
		name string
		src  string
		want string
		errs []string
	}{
		{
			name: "MethodElided",
			src:  `fn got(b: &Box<{n: number}>) { return b.map(id) }`,
			want: "fn (b: &Box<{n: number}>) -> Box<&{n: number}>",
			errs: []string{"14:45-14:47: " + escape},
		},
		{
			name: "MethodNamed",
			src:  `fn got(b: &Box<{n: number}>) { return b.lend(id) }`,
			want: "fn <'a>(b: &'a Box<{n: number}>) -> Box<&'a {n: number}>",
		},
		{
			name: "FunctionElided",
			src:  `fn got(b: &{n: number}) { return read(b, id) }`,
			want: "fn (b: &{n: number}) -> &{n: number}",
			errs: []string{"14:42-14:44: " + escape},
		},
		{
			name: "FunctionNamed",
			src:  `fn got(b: &{n: number}) { return lend(b, id) }`,
			want: "fn <'a>(b: &'a {n: number}) -> &'a {n: number}",
		},
		{
			// The callback type binds the lifetime itself, which means the same as leaving it out.
			name: "CallbackBindsTheLifetime",
			src:  `fn got(b: &{n: number}) { return readNamed(b, id) }`,
			want: "fn (b: &{n: number}) -> &{n: number}",
			errs: []string{"14:47-14:49: " + escape},
		},
		{
			name: "MutableBorrow",
			src:  `fn got(b: &mut {n: number}) { return edit(b, fn (x) { return x }) }`,
			want: "fn (b: &mut {n: number}) -> &mut {n: number}",
			errs: []string{"14:46-14:65: " + escape},
		},
		{
			name: "BorrowInsideATuple",
			src:  `fn got(b: &{n: number}) { return read(b, fn (x) { return [x, 1] }) }`,
			want: "fn (b: &{n: number}) -> [&{n: number}, 1]",
			errs: []string{"14:42-14:66: " + escape},
		},
		{
			name: "RecursiveCallback",
			src: `fn loop(x) { return if x.n > 0 { loop(x) } else { x } }
fn got(b: &{n: number}) { return read(b, loop) }`,
			want: "fn (b: &{n: number}) -> &{n: number}",
			errs: []string{"15:42-15:46: " + escape},
		},
		{
			name: "CallbackInAUnion",
			src: `declare fn alt<U>(b: &{n: number}, f: (fn (x: &{n: number}) -> U) | string) -> U
fn got(b: &{n: number}) { return alt(b, id) }`,
			want: "fn (b: &{n: number}) -> &{n: number}",
			errs: []string{"15:41-15:43: " + escape},
		},
		{
			name: "OverloadedCallee",
			src:  `fn got(b: &{n: number}) { return pick(b, id) }`,
			want: "fn (b: &{n: number}) -> &{n: number}",
			errs: []string{"14:34-14:45: " + escape},
		},
		{
			name: "AccumulatorReplacedByTheBorrow",
			src:  `fn got(b: &{n: number}, z: &{n: number}) { return fold(b, z, fn (acc, x) { return x }) }`,
			want: "fn <'a>(b: &{n: number}, z: &'a {n: number}) -> &'a {n: number} | &{n: number}",
			errs: []string{"14:62-14:86: " + escape},
		},
		{
			name: "AccumulatorReturned",
			src:  `fn got(b: &{n: number}, z: &{n: number}) { return fold(b, z, fn (acc, x) { return acc }) }`,
			want: "fn <'a>(b: &{n: number}, z: &'a {n: number}) -> &'a {n: number}",
		},
		{
			name: "CopiedField",
			src:  `fn got(b: &Box<{n: number}>) { return b.map(fn (x) { return x.n }) }`,
			want: "fn (b: &Box<{n: number}>) -> Box<number>",
		},
		{
			name: "ValueTypeElement",
			src:  `fn got(b: &Box<number>) { return b.map(id) }`,
			want: "fn (b: &Box<number>) -> Box<number>",
		},
		{
			// A borrow of a value type is copied when it is read.
			name: "ValueTypeUnionElement",
			src:  `fn got(b: &Box<number | string>) { return b.map(id) }`,
			want: "fn (b: &Box<number | string>) -> Box<&(number | string)>",
		},
		{
			// The borrow the box holds outlives the call, and reading it copies it.
			name: "ElementIsABorrow",
			src:  `fn got(b: &Box<&{n: number}>) { return b.map(id) }`,
			want: "fn <'a>(b: &Box<&'a {n: number}>) -> Box<&'a {n: number}>",
		},
		{
			name: "CapturedBorrowReturned",
			src:  `fn got(b: &{n: number}, s: &{n: number}) { return read(b, fn (x) { return s }) }`,
			want: "fn <'a>(b: &{n: number}, s: &'a {n: number}) -> &'a {n: number}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, callbackBorrowPrelude+tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.errs, messagesWithSpan(t, errs))
			}
			require.Equal(t, tt.want, values["got"])
		})
	}
}

// TestNamedCallbackLifetimeKeepsTheSourceBorrowed asserts that a value stays borrowed while a
// result a callback returned from it is live, when the callback type names the borrow's lifetime.
func TestNamedCallbackLifetimeKeepsTheSourceBorrowed(t *testing.T) {
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "Method",
			src: `fn got() -> number {
  val mut b = Box({n: 1})
  val r = b.lend(id)
  b.v.n = 2
  return r.v.n
}`,
			errs: []string{"17:3-17:8: cannot assign to 'b.v.n' while it is borrowed as immutable"},
		},
		{
			name: "Function",
			src: `fn got() -> number {
  val mut b = {n: 1}
  val r = lend(&b, id)
  b.n = 2
  return r.n
}`,
			errs: []string{"17:3-17:6: cannot assign to 'b.n' while it is borrowed as immutable"},
		},
		{
			name: "ReturnOfACallbackParameter",
			src: `fn got(f: fn (x: &{n: number}) -> &{n: number}) -> number {
  val mut b = {n: 1}
  val r = f(&b)
  b.n = 2
  return r.n
}`,
			errs: []string{"17:3-17:6: cannot assign to 'b.n' while it is borrowed as immutable"},
		},
		{
			// A returned function may hold either argument.
			name: "FunctionReturnedFromTwoInputs",
			src: `fn got(f: fn (a: &{n: number}, b: &{n: number}) -> fn () -> number) -> number {
  val a = {n: 1}
  val mut b = {n: 1}
  val r = f(&a, &b)
  b.n = 2
  return r()
}`,
			errs: []string{"18:3-18:6: cannot assign to 'b.n' while it is borrowed as immutable"},
		},
		{
			// The returned function may hold the input the callback type names as well.
			name: "FunctionReturnedFromANamedInput",
			src: `fn got(f: fn <'x>(a: &'x {n: number}, b: &{n: number}) -> fn () -> number) -> number {
  val a = {n: 1}
  val mut b = {n: 1}
  val r = f(&b, &a)
  b.n = 2
  return r()
}`,
			errs: []string{"18:3-18:6: cannot assign to 'b.n' while it is borrowed as immutable"},
		},
		{
			name: "FunctionReturnedAtADeclaredLowerLifetime",
			src: `fn got(f: fn <'a: 'r, 'b: 'r, 'r>(a: &'a {n: number}, b: &'b {n: number}) -> 'r fn () -> number) -> number {
  val a = {n: 1}
  val mut b = {n: 1}
  val r = f(&a, &b)
  b.n = 2
  return r()
}`,
			errs: []string{"18:3-18:6: cannot assign to 'b.n' while it is borrowed as immutable"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, callbackBorrowPrelude+tt.src)
			require.Equal(t, tt.errs, messagesWithSpan(t, errs))
		})
	}
}

// TestCallbackMustAcceptAnyLifetime asserts what a value reports when it is checked against a
// function type that leaves a lifetime out and the value works only for some lifetimes.
func TestCallbackMustAcceptAnyLifetime(t *testing.T) {
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "RequiresStatic",
			src: `declare fn ap(f: fn (a: &{n: number}) -> number) -> number
val r = ap(fn (a: &'static {n: number}) { return a.n })`,
			errs: []string{"2:12-2:55: the caller of this signature chooses the lifetime of `a`, but the value requires the lifetime of `a` to be 'static"},
		},
		{
			name: "ReturnsACapturedBorrow",
			src: `declare fn ap(f: fn (a: &{n: number}) -> &{n: number}) -> number
fn g(s: &{n: number}) { return ap(fn (a) { return s }) }`,
			errs: []string{"2:35-2:54: the caller of this signature chooses the lifetime of `a`, but the value requires the lifetime of `a` to be outlived by a lifetime the signature does not quantify"},
		},
		{
			name: "ReturnsAFunctionHoldingEitherInput",
			src: `declare fn ap(f: fn (a: &{n: number}, b: &{n: number}) -> fn () -> number) -> number
val r = ap(fn (a, b) { return fn () { return a.n + b.n } })`,
		},
		{
			// The callback type does not bind 'x, so no bound of its own relates 'x to the result.
			name: "AmbiguousReturnedFunction",
			src:  `declare fn ap<'x>(p: &'x {n: number}, f: fn (a: &'x {n: number}, b: &{n: number}) -> fn () -> number) -> number`,
			errs: []string{"1:86-1:101: the return type borrows from 'a' or 'b', and elision cannot tell which; write a lifetime"},
		},
		{
			name: "AmbiguousReturn",
			src:  `declare fn ap(f: fn (a: &{n: number}, b: &{n: number}) -> &{n: number}) -> number`,
			errs: []string{"1:59-1:71: the return type borrows from 'a' or 'b', and elision cannot tell which; write a lifetime, as in `fn <'x>(a: &'x { n: number }, b: &{ n: number }) -> &'x { n: number }`"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.errs, messagesWithSpan(t, errs))
			}
		})
	}
}

// TestClosureCallsItsFunctionParameter asserts that an unannotated closure may call, pass on or
// capture a function its context gives it.
func TestClosureCallsItsFunctionParameter(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "Argument",
			src: `declare fn ap(f: fn (k: fn () -> undefined) -> undefined) -> undefined
val r = ap(fn (k) { k() })`,
		},
		{
			name: "AnnotatedBinding",
			src:  `val r: fn (k: fn () -> undefined) -> undefined = fn (k) { k() }`,
		},
		{
			name: "PassedOnAndCaptured",
			src: `declare fn ap(f: fn (k: fn () -> undefined) -> undefined) -> undefined
declare fn run(k: fn () -> undefined) -> undefined
val r = ap(fn (k) {
  run(k)
  run(fn () { k() })
})`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
		})
	}
}

// TestBodyPassesBorrowToNamedCallback asserts that a body may pass a callback only a borrow the
// signature says lives as long as the lifetime the callback's type names.
func TestBodyPassesBorrowToNamedCallback(t *testing.T) {
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "SameLifetime",
			src:  `fn f<U, 'a>(b: &'a {n: number}, g: fn (x: &'a {n: number}) -> U) -> U { return g(b) }`,
		},
		{
			name: "UnnamedLifetime",
			src:  `fn f<U, 'a>(b: &'a {n: number}, c: &{n: number}, g: fn (x: &'a {n: number}) -> U) -> U { return g(c) }`,
			errs: []string{"1:36-1:48: 'c' flows into 'g', but the signature does not relate their lifetimes; name a lifetime on each and add a bound"},
		},
		{
			name: "NamedLifetimeWithoutABound",
			src:  `fn f<U, 'a, 'c>(b: &'a {n: number}, c: &'c {n: number}, g: fn (x: &'a {n: number}) -> U) -> U { return g(c) }`,
			errs: []string{"1:13-1:15: the body requires 'c to outlive 'a, but the signature does not declare it; add the bound 'c: 'a"},
		},
		{
			name: "Receiver",
			src: `class Box<T> {
  v: T,
  map<U, 'a>(&self, b: &'a T, g: fn (x: &'a T) -> U) -> U { return g(&self.v) },
}`,
			errs: []string{"3:14-3:19: the receiver flows into 'g', but the signature does not relate their lifetimes; name a lifetime on each and add a bound"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.errs, messagesWithSpan(t, errs))
			}
		})
	}
}

// TestNamedCallbackLifetimeRenders asserts that a method's lifetime written only in a callback's
// type keeps its name, since a bare `&` there would mean any lifetime.
func TestNamedCallbackLifetimeRenders(t *testing.T) {
	values, _, errs := inferSource(t, `class Box {
  v: number,
  map<U, 'a>(&self, f: fn (x: &'a {n: number}) -> U) -> number { return 1 },
}
val got = Box(1).map`)
	require.Empty(t, messagesWithSpan(t, errs))
	require.Equal(t, "fn <U, 'a>(f: fn (x: &'a {n: number}) -> U) -> number", values["got"])
}

// TestElidedCallbackTypeReadsBack asserts how a callback type with elided lifetimes renders, and
// that reading the rendering back gives a type each side of which is assignable to
// the other. Elision derives the same relations from the rendering as from the source.
func TestElidedCallbackTypeReadsBack(t *testing.T) {
	tests := []struct {
		name string
		typ  string
		want string
	}{
		{
			name: "ReturnedBorrow",
			typ:  "fn (a: &{n: number}) -> &{n: number}",
			want: "fn (a: &{n: number}) -> &{n: number}",
		},
		{
			name: "ReturnedFunction",
			typ:  "fn (a: &{n: number}, b: &{n: number}) -> fn () -> number",
			want: "fn (a: &{n: number}, b: &{n: number}) -> fn () -> number",
		},
		{
			// The returned function may hold either input, whether or not 'x is written.
			name: "ReturnedFunctionAndNamedInput",
			typ:  "fn <'x>(a: &'x {n: number}, b: &{n: number}) -> fn () -> number",
			want: "fn (a: &{n: number}, b: &{n: number}) -> fn () -> number",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, "declare val got: "+tt.typ)
			require.Empty(t, messagesWithSpan(t, errs))
			_, _, errs = inferSource(t, "declare val a: "+tt.typ+"\ndeclare val b: "+values["got"]+"\nval c: "+tt.typ+" = b\nval d: "+values["got"]+" = a")
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values["got"])
		})
	}
}
