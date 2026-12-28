package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A reference to an interface or a type alias that leaves the lifetime out takes one from where
// it is written, and the inferred signature shows it.
func TestInferALeftOutDeclLifetime(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"AParameter": {
			src: `
				interface I { m(&self) -> number }
				fn f(t: &I) { return t.m() }
			`,
			want: "fn <'a>(t: &I<'a>) -> number",
		},
		"AReturnTiedToTheInput": {
			src: `
				interface I { m(&self) -> number }
				fn f(p: &{x: number}) -> I { return {m: fn () { return p.x }} }
			`,
			want: "fn <'a>(p: &'a {x: number}) -> I<'a>",
		},
		"AReturnWithNoInput": {
			src: `
				interface I { m(&self) -> number }
				fn f() -> I { return {m: fn () { return 1 }} }
			`,
			want: "fn () -> I<'static>",
		},
		// The borrow around `I` decides the returned borrow's lifetime, though `I` has one too.
		"AReturnedBorrow": {
			src: `
				interface I { m(&self) -> number }
				fn f(t: &I) -> &I { return t }
			`,
			want: "fn <'a>(t: &'a I<'a>) -> &'a I<'a>",
		},
		"ATypeAlias": {
			src: `
				type Callback = fn () -> number
				fn f(cb: Callback) { return cb() }
			`,
			want: "fn <'a>(cb: Callback<'a>) -> number",
		},
		"MutualReferences": {
			src: `
				interface A { b: B }
				interface B { m(&self) -> number, a: A | undefined }
				fn f(a: A) { return a.b }
			`,
			want: "fn <'a>(a: A<'a>) -> B<'a>",
		},
		"AnExtendedInterface": {
			src: `
				interface Base { m(&self) -> number }
				interface I extends Base { n: number }
				fn f(t: I) -> Base { return t }
			`,
			want: "fn <'a>(t: I<'a>) -> Base<'a>",
		},
		"SeveralDeclaredLifetimes": {
			src: `
				interface I<'a, 'b> { p: &'a {x: number}, q: &'b {x: number} }
				fn f(t: I) { return t.p }
			`,
			want: "fn <'a, 'b>(t: I<'a, 'b>) -> &'a {x: number}",
		},
		"NothingThatHoldsABorrow": {
			src: `
				interface Point { x: number }
				fn f(p: Point) { return p }
			`,
			want: "fn (p: Point) -> Point",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values["f"])
		})
	}
}

// A lifetime left out of a module-level annotation or a class field is 'static, so a value that
// holds a shorter borrow is rejected there.
func TestALeftOutDeclLifetimeIsStaticWhereAValueIsKept(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AParameterKept": {
			src: `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(t: I) -> undefined { sink = t }
			`,
			want: []string{
				"4:38-4:39: `t` may hold borrows that do not live for 'static, but `sink` keeps it for 'static; pass a function that borrows nothing",
				"4:13-4:14: the body keeps 't' for the whole program, but the signature does not write its lifetime; write `I<'static>`",
			},
		},
		"AStaticParameterKept": {
			src: `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(t: I<'static>) -> undefined { sink = t }
			`,
		},
		"AClassField": {
			src: `
				interface I { m(&self) -> number }
				class C {
					i: I,
					constructor(&mut self, i: I<'static>) { self.i = i },
				}
				fn f(p: &{x: number}) -> C { return C({m: fn () { return p.x }}) }
			`,
			want: []string{"7:47-7:67: this closure borrows `p`, but `C` keeps it for 'static; pass a function that borrows nothing"},
		},
		"AClassThatPassesItsLifetime": {
			src: `
				interface I { m(&self) -> number }
				class C<'a> {
					i: I<'a>,
					constructor(&mut self, i: I<'a>) { self.i = i },
				}
				fn f(p: &{x: number}) -> number { return C({m: fn () { return p.x }}).i.m() }
			`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A result that leaves its lifetime out keeps the argument it is tied to borrowed.
func TestALeftOutDeclLifetimeKeepsTheArgumentBorrowed(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AMethod": {
			src: `
				interface I { m(&self) -> number }
				declare fn mk(p: &{x: number}) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val r = mk(&o)
					o.x = 2
					return r.m()
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ABorrowInAProperty": {
			src: `
				interface I { p: &{x: number} }
				declare fn mk(p: &{x: number}) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val r = mk(&o)
					o.x = 2
					return r.p.x
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ATypeParametersBound": {
			src: `
				class Holder<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					m(&self) -> number { return self.p.x },
				}
				interface I { m(&self) -> number }
				declare fn widen<T: I>(x: T) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val r = widen(Holder(&o))
					o.x = 2
					return r.m()
				}
			`,
			want: []string{"12:6-12:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ABorrowReturnedFromATypeParametersBound": {
			src: `
				interface J { p: &{x: number} }
				declare fn read<T: J>(x: T) -> &{x: number}
				fn f() -> number {
					val mut o = {x: 1}
					val r = read({p: &o})
					o.x = 2
					return r.x
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A borrow that a declaration with several lifetimes writes with none is 'static, so a shorter
// borrow does not fill it.
func TestALeftOutBorrowIsStaticUnderSeveralLifetimes(t *testing.T) {
	_, _, errs := inferSource(t, `
		interface I<'a, 'b> { p: &{x: number}, q: &'a {x: number}, r: &'b {x: number} }
		fn mk(p: &{x: number}) -> I<'static, 'static> { return {p, q: &{x: 1}, r: &{x: 1}} }
	`)
	require.Equal(t, []string{
		"3:12-3:24: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow",
	}, messagesWithSpan(t, errs))
}

// A return type may hold what a type parameter's bound allows.
func TestInferAReturnTiedToATypeParametersBound(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"AFunction": {
			src: `
				fn f<T: fn () -> number>(x: T) -> fn () -> number { return x }
			`,
			want: "fn <T: fn () -> number>(x: T) -> fn () -> number",
		},
		"ABorrow": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T) -> &{x: number} { return x.p }
			`,
			want: "fn <T: J<'a>, 'a>(x: T) -> &{x: number}",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values["f"])
		})
	}
}

// A function type in a conditional type's pattern or in a bound matches one with any lifetime.
func TestAFunctionPatternMatchesAnyLifetime(t *testing.T) {
	_, _, errs := inferSource(t, `
		type Result<F: fn () -> _> = if F : fn () -> infer R { R } else { never }
		type Callback = fn () -> number
		fn f(cb: Callback) -> number {
			val n: Result<Callback> = cb()
			return n
		}
	`)
	require.Empty(t, messagesWithSpan(t, errs))
}

// A call that writes a value of type T into one argument from another stores the borrow that T
// stands for. The borrow is among T's lower bounds, since T has no bound of its own.
func TestATypeVariableCarriesABorrowIntoAStore(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"OneTypeParameter": {
			src: `
				declare fn put<T>(a: &mut {v: T}, b: &{v: T}) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					val b = {v: &o}
					put(&mut a, &b)
					o.x = 2
					return a.v.x
				}
			`,
			want: []string{"9:6-9:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"UnrelatedTypeParameters": {
			src: `
				declare fn two<T, U>(a: &mut {v: T}, b: &U) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val r = &s
					val mut a = {v: r}
					val b = {v: r, w: &o}
					two(&mut a, &b)
					o.x = 2
					return a.v.x
				}
			`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A call's result keeps an argument borrowed when a type variable carries the argument's borrow
// into it.
func TestATypeVariableCarriesABorrowIntoAResult(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AnInterfaceBound": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T) { return x.p }
				fn g() -> number {
					val mut o = {x: 1}
					val r = f({p: &o})
					o.x = 2
					return r.x
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ATypeParameterInAProperty": {
			src: `
				declare fn f<T>(x: {p: T}) -> T
				fn g() -> number {
					val mut o = {x: 1}
					val r = f({p: &o})
					o.x = 2
					return r.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AResultThatHoldsNoBorrow": {
			src: `
				fn f<T: {p: &{x: number}}>(x: T) { return x.p.x }
				fn g() -> number {
					val mut o = {x: 1}
					val r = f({p: &o})
					o.x = 2
					return r
				}
			`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A function with no return annotation returns the borrow its type parameter's bound holds.
func TestInferAReturnFromATypeParametersBound(t *testing.T) {
	values, _, errs := inferSource(t, `
		interface J { p: &{x: number} }
		fn f<T: J>(x: T) { return x.p }
	`)
	require.Empty(t, messagesWithSpan(t, errs))
	require.Equal(t, "fn <T: J<'a>, 'a>(x: T) -> &{x: number}", values["f"])
}

// A call's result keeps an argument borrowed when the argument is a borrow that a type variable
// stands for.
func TestATypeVariableStandsForABorrowedArgument(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"ABorrowBound": {
			src: `
				fn f<T: &{x: number}>(x: T) -> &{x: number} { return x }
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o)
					o.x = 2
					return r.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ADeclaredFunction": {
			src: `
				declare fn f<T: &{x: number}>(x: T) -> &{x: number}
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o)
					o.x = 2
					return r.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"NoBound": {
			src: `
				declare fn f<T>(x: T) -> T
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o)
					o.x = 2
					return r.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AResultThatWrapsTheArgument": {
			src: `
				declare fn f<T>(x: T) -> {v: T}
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o)
					o.x = 2
					return r.v.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AGenericClass": {
			src: `
				class Box<T> { v: T, constructor(&mut self, v: T) { self.v = v } }
				fn g() -> number {
					val mut o = {x: 1}
					val r = Box(&o)
					o.x = 2
					return r.v.x
				}
			`,
			want: []string{"6:6-6:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AfterTheLastUse": {
			src: `
				declare fn f<T>(x: T) -> T
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o).x
					o.x = 2
					return r
				}
			`,
		},
		"AnUnrelatedTypeParameter": {
			src: `
				declare fn f<T, U>(x: T, y: U) -> U
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(&o, 5)
					o.x = 2
					return r
				}
			`,
		},
		"ACopiedField": {
			src: `
				declare fn f<T>(x: T) -> T
				fn g() -> number {
					val mut o = {x: 1}
					val r = f(o.x)
					o.x = 2
					return r
				}
			`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}
