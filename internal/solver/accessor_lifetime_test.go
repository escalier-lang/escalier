package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An accessor written with no lifetime takes the lifetime of the declaration around it.
func TestInferAnAccessorsLifetime(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"AGetter": {
			src:  "interface I { get v(&self) -> number }",
			want: "{'a get v() -> number, ...}",
		},
		"ASetter": {
			src:  "interface I { set v(&mut self, v: number) }",
			want: "{'a set v(v: number), ...}",
		},
		"AWrittenLifetime": {
			src:  "interface I<'a, 'b> { 'a get v(&self) -> number, 'b set v(&mut self, v: number) }",
			want: "{'a get v() -> number, 'b set v(v: number), ...}",
		},
		"SeveralDeclaredLifetimes": {
			src:  "interface I<'a, 'b> { get v(&self) -> number, p: &'a {x: number}, q: &'b {x: number} }",
			want: "{get v() -> number, p: &'a {x: number}, q: &'b {x: number}, ...}",
		},
		"ATypeAlias": {
			src:  "type I = {get v(&self) -> number}",
			want: "{'a get v() -> number}",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, types, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, types["I"])
		})
	}
}

// A class instance keeps the borrow its accessor goes through when it is typed as an interface.
func TestAnAccessorKeepsTheInstancesBorrow(t *testing.T) {
	const getter = `
		interface I { get v(&self) -> number }
		class H<'a> {
			p: &'a {x: number},
			constructor(&mut self, p: &'a {x: number}) { self.p = p },
			get v(&self) -> number { return self.p.x },
		}
	`
	const setter = `
		interface I { set v(&mut self, v: number) }
		class H<'a> {
			p: &'a mut {x: number},
			constructor(&mut self, p: &'a mut {x: number}) { self.p = p },
			set v(&mut self, v: number) { self.p.x = v },
		}
	`
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AGetterInAStaticSlot": {
			src: getter + `
				declare var sink: I
				fn f(p: &{x: number}) -> undefined { sink = H(p) }
			`,
			want: []string{"10:13-10:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"ASetterInAStaticSlot": {
			src: setter + `
				declare var sink: I
				fn f(p: &mut {x: number}) -> undefined { sink = H(p) }
			`,
			want: []string{"10:13-10:29: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"AStaticBorrowInAStaticSlot": {
			src: getter + `
				declare var sink: I
				fn f(p: &'static {x: number}) -> undefined { sink = H(p) }
			`,
		},
		"AParameterKept": {
			src: `
				interface I { get v(&self) -> number }
				declare var sink: I
				fn f(i: I) -> undefined { sink = i }
			`,
			want: []string{
				"4:38-4:39: `i` may hold borrows that do not live for 'static, but `sink` keeps it for 'static; pass a function that borrows nothing",
				"4:13-4:14: the body keeps 'i' for the whole program, but the signature does not write its lifetime; write `I<'static>`",
			},
		},
		"AWriteWhileTheInterfaceIsInUse": {
			src: getter + `
				fn f() -> number {
					val mut o = {x: 1}
					val i: I = H(&o)
					o.x = 2
					return i.v
				}
			`,
			want: []string{"12:6-12:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AWriteWhileACallsResultIsInUse": {
			src: `
				interface I { get v(&self) -> number }
				declare fn mk(p: &{x: number}) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val i = mk(&o)
					o.x = 2
					return i.v
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AnArgumentForTheCall": {
			src: getter + `
				declare fn show(i: &I) -> undefined
				fn f(p: &{x: number}) -> undefined { show(&H(p)) }
			`,
		},
		"AReturnedInterface": {
			src: getter + `
				fn f(p: &{x: number}) -> I { return H(p) }
			`,
		},
		"AGetterThatExposesTheBorrow": {
			src: `
				interface I<'a> { 'static get v(&self) -> &'a {x: number} }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> &'a {x: number} { return self.p },
				}
				fn f<'a>(p: &'a {x: number}) -> I<'a> { return H(p) }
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
