package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A method signature written with no lifetime takes the one a `fn` type takes in the same
// position, and a written one bounds the borrows the method holds.
func TestInferMethodLifetime(t *testing.T) {
	tests := map[string]struct {
		src, want string
	}{
		"AReturnTypeIsTiedToTheInput": {
			src:  "fn f(p: &{x: number}) -> {m(&self) -> number} { return {m: fn () { return p.x }} }",
			want: "fn <'a>(p: &'a {x: number}) -> {'a m() -> number}",
		},
		"AWrittenLifetime": {
			src:  "fn f<'a>(p: &'a {x: number}, q: &{x: number}) -> {'a m(&self) -> number} { return {m: fn () { return p.x }} }",
			want: "fn <'a>(p: &'a {x: number}, q: &{x: number}) -> {'a m() -> number}",
		},
		"ReadingAMethodKeepsItsLifetime": {
			src:  "fn f(t: {m(&self) -> number}) { return t.m }",
			want: "fn <'a>(t: {'a m() -> number}) -> 'a fn () -> number",
		},
		"TheArmsOfAnOverloadShareOne": {
			src:  "fn f(t: {m(&self, a: number) -> number, m(&self, a: string) -> string}) { return t }",
			want: "fn <'a>(t: {'a m(a: number) -> number; 'a m(a: string) -> string}) -> {'a m(a: number) -> number; 'a m(a: string) -> string}",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, errs)
			require.Equal(t, tt.want, values["f"])
		})
	}
}

// A closure that borrows fills a method whose lifetime its borrow outlives, and nothing longer.
func TestAMethodLifetimeBoundsItsBorrows(t *testing.T) {
	const body = "\nfn f(p: &{x: number}) -> number { return take(&{m: fn () { return p.x }}) }"
	const keep = "declare fn keep(g: 'static fn () -> number) -> number\n"
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AParameter": {
			src: "declare fn take(t: &{m(&self) -> number}) -> number" + body,
		},
		"AnInterface": {
			src:  "interface I { m(&self) -> number }\ndeclare fn take(t: &I) -> number" + body,
			want: []string{"this closure borrows `p`, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter, as in `interface I<'a> {'a m(…) -> …}`"},
		},
		"AnAliasWithALifetimeParameter": {
			src: "type I<'a> = {'a m(&self) -> number}\ndeclare fn take<'a>(t: &I<'a>) -> number" + body,
		},
		"AStaticReturn": {
			src:  "fn f(p: &{x: number}) -> {'static m(&self) -> number} { return {m: fn () { return p.x }} }",
			want: []string{"this closure borrows `p`, but its destination keeps it for 'static; pass a function that borrows nothing"},
		},
		"AnUndeclaredLifetime": {
			src:  "fn f(p: &{x: number}) -> {'b m(&self) -> number} { return {m: fn () { return p.x }} }",
			want: []string{"lifetime 'b is used but not declared; add `<'b>` to the enclosing function signature"},
		},
		"KeepingAParametersMethod": {
			src:  keep + "fn f(t: {m(&self) -> number}) -> number { return keep(t.m) }",
			want: []string{"this function may hold borrows that do not live for 'static, but `keep` keeps it for 'static; pass a function that borrows nothing"},
		},
		"KeepingAMethodThatHoldsABorrow": {
			src: keep + `
				fn f(p: &{x: number}) -> number {
					val o: {m(&self) -> number} = {m: fn () { return p.x }}
					return keep(o.m)
				}
			`,
			want: []string{"this function borrows `p`, but `keep` keeps it for 'static; pass a function that borrows nothing"},
		},
		// The interface's method holds no short borrow, and the parameter's may.
		"AParameterIntoAnInterface": {
			src:  "interface I { m(&self) -> number }\ndeclare fn take(t: &I) -> number\nfn f(t: &{m(&self) -> number}) -> number { return take(t) }",
			want: []string{"`t` may hold borrows that do not live for 'static, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter, as in `interface I<'a> {'a m(…) -> …}`"},
		},
		"AStaticParameterIntoAnInterface": {
			src: "interface I { m(&self) -> number }\ndeclare fn take(t: &I) -> number\nfn f(t: &{'static m(&self) -> number}) -> number { return take(t) }",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, append([]string{}, tt.want...), errorMessagesOf(errs))
		})
	}
}

// A call that keeps a closure through a method is tracked like one that keeps it through a
// property, so a later borrow of what the closure writes is a conflict.
func TestAMethodThatRetainsAClosure(t *testing.T) {
	const body = `
		declare fn render(c: &{n: number}) -> undefined
		fn setup() {
			val mut count = {n: 0}
			val b = mk({m: fn () { count.n = count.n + 1 }})
			render(&count)
			b.m()
		}
	`
	want := []string{"this call may run the 'o' that 'mk' retains, which writes 'count' while it is borrowed as immutable"}
	tests := map[string]string{
		"MethodIntoProperty": "declare fn mk<'a>(o: {'a m(&self) -> undefined}) -> {m: 'a fn () -> undefined}",
		"PropertyIntoMethod": "declare fn mk<'a>(o: {m: 'a fn () -> undefined}) -> {'a m(&self) -> undefined}",
	}
	for name, decl := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, decl+body)
			require.Equal(t, want, errorMessagesOf(errs))
		})
	}
}

// A function type or a method with no lifetime in an interface or a type alias is 'static, so
// the error names that declaration. A written 'static names what receives the function.
func TestAnElidedLifetimeIsReportedAtItsDeclaration(t *testing.T) {
	const object = "\ndeclare fn take(t: &I) -> number\nfn f(p: &{x: number}) -> number { return take(&{m: fn () { return p.x }}) }"
	const callback = "\ndeclare fn take(t: I) -> number\nfn f(p: &{x: number}) -> number { return take(fn () { return p.x }) }"
	const generic = "\ndeclare fn take(t: &I<number>) -> number\nfn f(p: &{x: number}) -> number { return take(&{m: fn () { return p.x }}) }"
	tests := map[string]struct {
		src  string
		want string
	}{
		"InterfaceProperty": {
			src:  "interface I { m: fn () -> number }" + object,
			want: "this closure borrows `p`, but a function type in `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter `'a` and write `'a fn (…) -> …`",
		},
		"InheritedMethod": {
			src:  "interface Base { m(&self) -> number }\ninterface I extends Base {}" + object,
			want: "this closure borrows `p`, but method `m` of `Base` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `Base` a lifetime parameter, as in `interface Base<'a> {'a m(…) -> …}`",
		},
		"GenericInterfaceMethod": {
			src:  "interface I<T> { m(&self) -> T }" + generic,
			want: "this closure borrows `p`, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter, as in `interface I<'a> {'a m(…) -> …}`",
		},
		"WrittenStatic": {
			src:  "interface I { 'static m(&self) -> number }" + object,
			want: "this closure borrows `p`, but `take` keeps it for 'static; pass a function that borrows nothing",
		},
		"AliasMethod": {
			src:  "type I = {m(&self) -> number}" + object,
			want: "this closure borrows `p`, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter, as in `type I<'a> = {'a m(…) -> …}`",
		},
		"AliasOfAFunctionType": {
			src:  "type I = fn () -> number" + callback,
			want: "this closure borrows `p`, but a function type in `I` has no lifetime, which means 'static there; pass a function that borrows nothing, or give `I` a lifetime parameter `'a` and write `'a fn (…) -> …`",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, []string{tt.want}, errorMessagesOf(errs))
		})
	}
}
