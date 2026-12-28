package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWrittenLifetimeWidened covers bodies that relate the lifetimes of a written signature
// more tightly than the signature states.
func TestWrittenLifetimeWidened(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"KeepsAnUnnamedInputForTheWholeProgram": {
			src:  "var sink = &{x: 0}\nfn cache(p: &{x: number}) -> undefined {\n  sink = p\n}",
			want: []string{"2:13-2:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"KeepsAStaticInputForTheWholeProgram": {
			src: "var sink = &{x: 0}\nfn cache(p: &'static {x: number}) -> undefined {\n  sink = p\n}",
		},
		"ReturnsTheNamedInput": {
			src: `
				type Flat = {x: number}
				fn pick<'x>(a: &'x Flat, b: &Flat) -> &'x Flat { return a }
			`,
		},
		"ReturnsTheUnnamedInput": {
			src: `
				type Flat = {x: number}
				fn pick<'x>(a: &'x Flat, b: &Flat) -> &'x Flat { return b }
			`,
			want: []string{"3:43-3:51: 'b' flows into the return type, but the return type borrows only from 'x; write 'x on 'b'"},
		},
		// The body returns a into the member that names 'a, so it relates 'a to no other
		// lifetime of the signature.
		"ReturnsIntoTheUnionMemberThatNamesIt": {
			src: `
				type Flat = {x: number}
				class Box {
					inner: Flat,
					pick<'a>(&self, a: &'a Flat, c: boolean) -> &Flat | &'a Flat {
						if c { return &self.inner } else { return a }
					}
				}
			`,
		},
		"ThrowsTheUnnamedInput": {
			src: `
				type Flat = {x: number}
				fn pick<'x>(a: &'x Flat, b: &Flat) -> never throws &'x Flat { throw b }
			`,
			want: []string{"3:56-3:64: 'b' flows into the thrown type, but the thrown type borrows only from 'x; write 'x on 'b'"},
		},
		"StoresAnInputIntoAnother": {
			src: `
				type Flat = {x: number}
				fn put(out: &mut {r: &Flat}, q: &Flat) -> undefined { out.r = q }
			`,
			want: []string{"3:37-3:42: 'q' flows into 'out', but the signature does not relate their lifetimes; name a lifetime on each and add a bound"},
		},
		"StoresAnInputIntoAnotherWithABound": {
			src: `
				type Flat = {x: number}
				fn put<'b>(out: &mut {r: &'b Flat}, q: &'b Flat) -> undefined { out.r = q }
			`,
		},
		"MethodReturnsTheReceiver": {
			src: `
				class Box {
					inner: {x: number},
					peek(&self, other: &{x: number}) -> &{x: number} { return &self.inner }
				}
			`,
		},
		"MethodReturnsAnotherParam": {
			src: `
				class Box {
					inner: {x: number},
					peek(&self, other: &{x: number}) -> &{x: number} { return other }
				}
			`,
			want: []string{"4:42-4:54: 'other' flows into the return type, but the return type borrows only from the receiver; name a lifetime and write it on 'other', on the receiver and on the return type"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// A borrow that a type parameter's bound holds is an input of the signature, so a body that
// passes it to an output tied to another input is reported.
func TestABoundsBorrowFlowsIntoAnotherLifetime(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AnInterfaceBound": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T, q: &{x: number}) -> &{x: number} { return x.p }
			`,
			want: []string{"3:42-3:54: the bound of 'T' flows into the return type, but the return type borrows only from 'q'; name a lifetime and write it on the bound of 'T', on 'q' and on the return type"},
		},
		"ABorrowBound": {
			src: `
				fn f<T: &{x: number}>(x: T, q: &{x: number}) -> &{x: number} { return x }
			`,
			want: []string{"2:53-2:65: the bound of 'T' flows into the return type, but the return type borrows only from 'q'; name a lifetime and write it on the bound of 'T', on 'q' and on the return type"},
		},
		"AStoreIntoAParameter": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T, out: &mut {p: &{x: number}}) -> undefined { out.p = x.p }
			`,
			want: []string{"3:13-3:14: the bound of 'T' flows into 'out', but the signature does not relate their lifetimes; name a lifetime on each and add a bound"},
		},
		"AStoreIntoAStaticSlot": {
			src: `
				interface J { p: &{x: number} }
				declare var sink: &'static {x: number}
				fn f<T: J>(x: T) -> undefined { sink = x.p }
			`,
			want: []string{"4:13-4:14: the body keeps the bound of 'T' for the whole program, but the signature does not write its lifetime; write `J<'static>`"},
		},
		"TheLifetimeIsWritten": {
			src: `
				interface J { p: &{x: number} }
				fn f<'a, T: J<'a>>(x: T, q: &'a {x: number}) -> &'a {x: number} { return x.p }
			`,
		},
		"TheOtherInputIsReturned": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T, q: &{x: number}) -> &{x: number} { return q }
			`,
		},
		"TheBoundIsTheOnlyInput": {
			src: `
				interface J { p: &{x: number} }
				fn f<T: J>(x: T) -> &{x: number} { return x.p }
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
