package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An interface's lifetime parameter bounds the borrows a value of that interface holds, and each
// reference chooses it.
func TestAnInterfaceDeclaresALifetime(t *testing.T) {
	const holder = `
		class Holder<'a> {
			p: &'a {x: number},
			constructor(&mut self, p: &'a {x: number}) { self.p = p },
			m(&self) -> number { return self.p.x },
		}
		interface I<'a> { 'a m(&self) -> number }
	`
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AnInstancePassedForTheCall": {
			src: holder + `
				declare fn take<'a>(t: &I<'a>) -> number
				fn f(p: &{x: number}) -> number { return take(&Holder(p)) }
			`,
		},
		"AClosurePassedForTheCall": {
			src: holder + `
				declare fn take<'a>(t: &I<'a>) -> number
				fn f(p: &{x: number}) -> number { return take(&{m: fn () { return p.x }}) }
			`,
		},
		"StoredForTheWholeProgram": {
			src: holder + `
				declare var sink: I<'static>
				fn f(p: &{x: number}) -> undefined { sink = Holder(p) }
			`,
			want: []string{"10:13-10:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"ReturnedAtAnUnrelatedLifetime": {
			src: holder + `
				fn f<'a, 'b>(p: &'a {x: number}, q: &'b {x: number}) -> I<'a> { return Holder(q) }
			`,
			want: []string{"9:14-9:16: the body requires 'b to outlive 'a, but the signature does not declare it; add the bound 'b: 'a"},
		},
		"ThroughExtends": {
			src: holder + `
				interface J<'a> extends I<'a> {}
				declare fn take<'a>(t: &J<'a>) -> number
				fn f(p: &{x: number}) -> number { return take(&Holder(p)) }
			`,
		},
		"ThroughExtendsAtStatic": {
			src: holder + `
				interface J extends I<'static> {}
				declare fn take(t: &J) -> number
				fn f(p: &{x: number}) -> number { return take(&Holder(p)) }
			`,
			want: []string{"11:13-11:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"MergedDeclarations": {
			src: holder + `
				interface I<'a> { 'a n(&self) -> number }
				fn f<'a>(i: &I<'a>) -> number { return i.m() + i.n() }
			`,
		},
		"AMissingArgument": {
			src: holder + `
				declare fn take(t: &I) -> number
			`,
			want: []string{"9:25-9:26: interface `I` expects 1 lifetime arguments but got 0"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// `Self` in an interface's body carries the interface's own lifetime parameter.
func TestInferSelfInAnInterfaceWithALifetime(t *testing.T) {
	values, _, errs := inferSource(t, `
		interface I<'a> { 'a me(&self) -> Self }
		fn f<'a>(i: &I<'a>) { return i.me() }
	`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(i: &I<'a>) -> I<'a>", values["f"])
}

// Every lifetime an interface or a type alias writes has to be in its `<…>` list, wherever in
// the declaration it is written.
func TestAnUndeclaredLifetimeInATypeDeclaration(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"InterfaceMethod": {
			src:  "interface I { 'a m(&self) -> number }",
			want: "1:15-1:17: lifetime 'a is used but not declared; add `<'a>` to the enclosing interface declaration",
		},
		"InterfaceProperty": {
			src:  "interface I<'a> { p: &'b {x: number}, q: &'a {x: number} }",
			want: "1:23-1:25: lifetime 'b is used but not declared; did you mean 'a?",
		},
		"InterfaceWithNoSimilarName": {
			src:  "interface I<'xyz> { p: &'a {x: number}, q: &'xyz {x: number} }",
			want: "1:25-1:27: lifetime 'a is used but not declared; add `<'a>` to the interface declaration's lifetime list",
		},
		"InterfaceExtends": {
			src: `
				interface Get<T> { get(&self) -> T }
				interface J extends Get<&'a {x: number}> {}
			`,
			want: "3:30-3:32: lifetime 'a is used but not declared; add `<'a>` to the enclosing interface declaration",
		},
		"InterfaceTypeParamBound": {
			src:  "interface I<T: &'a {x: number}> { p: T }",
			want: "1:17-1:19: lifetime 'a is used but not declared; add `<'a>` to the enclosing interface declaration",
		},
		"AliasBody": {
			src:  "type R = &'a {x: number}",
			want: "1:11-1:13: lifetime 'a is used but not declared; add `<'a>` to the enclosing type alias declaration",
		},
		"AliasMethod": {
			src:  "type I = {'a m(&self) -> number}",
			want: "1:11-1:13: lifetime 'a is used but not declared; add `<'a>` to the enclosing type alias declaration",
		},
		"AliasLifetimeBound": {
			src:  "type R<'a: 'b> = &'a {x: number}",
			want: "1:12-1:14: lifetime 'b is used but not declared; did you mean 'a?",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, []string{tt.want}, messagesWithSpan(t, errs))
		})
	}
}

// An interface's declarations share one lifetime-parameter list, and a list binds each name once.
func TestInterfaceLifetimeParamListErrors(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"DifferentCount": {
			src: `
				interface I<'a> { 'a m(&self) -> number }
				interface I { n(&self) -> number }
			`,
			want: "3:5-3:39: declarations of interface I must agree on their lifetime parameters: they differ in how many it writes",
		},
		"DifferentName": {
			src: `
				interface I<'a> { 'a m(&self) -> number }
				interface I<'b> { 'b n(&self) -> number }
			`,
			want: "3:5-3:46: declarations of interface I must agree on their lifetime parameters: they differ in the names they write",
		},
		"ALaterBound": {
			src: `
				interface I<'a, 'b> { 'a m(&self) -> number, 'b n(&self) -> number }
				interface I<'a, 'b: 'a> { 'a o(&self) -> number }
			`,
			want: "3:5-3:54: declarations of interface I must agree on their lifetime parameters: only the first declaration may write a bound",
		},
		"ARepeatedName": {
			src:  "interface I<'a, 'a> { 'a m(&self) -> number }",
			want: "1:17-1:19: lifetime parameter 'a is declared more than once",
		},
		"ARepeatedNameInAnAlias": {
			src:  "type R<'a, 'a> = &'a {x: number}",
			want: "1:12-1:14: lifetime parameter 'a is declared more than once",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, []string{tt.want}, messagesWithSpan(t, errs))
		})
	}
}

// A call's result keeps an argument borrowed when the result's type writes the argument's
// lifetime on a method or a function type.
func TestAResultWithAFunctionLifetimeKeepsTheArgumentBorrowed(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AnInterfaceMethod": {
			src: `
			interface I<'a> { 'a m(&self) -> number }
			declare fn mk<'a>(p: &'a {x: number}) -> I<'a>
			fn f() -> number {
				val mut o = {x: 1}
				val r = mk(&o)
				o.x = 2
				return r.m()
			}
			`,
			want: []string{"7:5-7:8: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AnInlineMethod": {
			src: `
			declare fn mk<'a>(p: &'a {x: number}) -> {'a m(&self) -> number}
			fn f() -> number {
				val mut o = {x: 1}
				val r = mk(&o)
				o.x = 2
				return r.m()
			}
			`,
			want: []string{"6:5-6:8: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AFunctionProperty": {
			src: `
			interface I<'a> { m: 'a fn () -> number }
			declare fn mk<'a>(p: &'a {x: number}) -> I<'a>
			fn f() -> number {
				val mut o = {x: 1}
				val r = mk(&o)
				o.x = 2
				return r.m()
			}
			`,
			want: []string{"7:5-7:8: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AWriteAfterTheLastUse": {
			src: `
			interface I<'a> { 'a m(&self) -> number }
			declare fn mk<'a>(p: &'a {x: number}) -> I<'a>
			fn f() -> number {
				val mut o = {x: 1}
				val r = mk(&o)
				val n = r.m()
				o.x = 2
				return n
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

// The program cannot edit a standard library interface, so the error does not suggest it.
func TestAStdlibInterfaceIsNotSuggestedALifetime(t *testing.T) {
	_, errs := inferAgainstTree(t, `
		declare fn take(t: PromiseLike<number>) -> number
		fn f(p: &{x: number}) -> number { return take({then: fn (a, b) { return p.x }}) }
	`)
	require.Contains(t, errs, "this closure borrows `p`, but method `then` of `PromiseLike` has no lifetime, which means 'static there; pass a function that borrows nothing")
}
