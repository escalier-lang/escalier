package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A class instance that fills a method holds its fields' borrows for the method's lifetime. An
// interface's method is 'static, and one written in a parameter or a return type is not.
func TestAClassInstanceKeepsItsBorrowsInAnObjectType(t *testing.T) {
	const holder = `
		class Holder<'a> {
			p: &'a {x: number},
			constructor(&mut self, p: &'a {x: number}) { self.p = p },
			m(&self) -> number { return self.p.x },
		}
	`
	const box = `
		class Box<T> {
			v: T,
			constructor(&mut self, v: T) { self.v = v },
			m(&self) -> number { return 1 },
		}
	`
	const exposed = `
		interface Get<T> { get(&self) -> T }
		class Cell<T> {
			v: T,
			constructor(&mut self, v: T) { self.v = v },
			get(&self) -> T { return self.v },
		}
		class Pair<T, U> {
			v: T,
			u: U,
			constructor(&mut self, v: T, u: U) {
				self.v = v
				self.u = u
			},
			get(&self) -> T { return self.v },
		}
	`
	const peeker = exposed + `
		class Peeker<'a> {
			p: &'a {x: number},
			constructor(&mut self, p: &'a {x: number}) { self.p = p },
			peek(&self) -> &'a {x: number} { return self.p },
			wrap(&self) -> Cell<&'a {x: number}> { return Cell(self.p) },
			n(&self) -> number { return self.p.x },
		}
	`
	tests := map[string]struct {
		src  string
		want []string
	}{
		"StoredThroughAnInterface": {
			src: holder + `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(p: &{x: number}) -> undefined { sink = Holder(p) }
			`,
			want: []string{"10:13-10:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"AStaticBorrow": {
			src: holder + `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(p: &'static {x: number}) -> undefined { sink = Holder(p) }
			`,
		},
		"ReturnedAsAnInterface": {
			src: holder + `
				interface I { m(&self) -> number }
				fn f(p: &{x: number}) -> I { return Holder(p) }
			`,
			want: []string{"9:13-9:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"PassedAsAnInterface": {
			src: holder + `
				interface I { m(&self) -> number }
				declare fn take(t: &I) -> number
				fn f(p: &{x: number}) -> number { return take(&Holder(p)) }
			`,
			want: []string{"10:13-10:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"PassedAsAnInlineType": {
			src: holder + `
				declare fn take(t: &{m(&self) -> number, ...}) -> number
				fn f(p: &{x: number}) -> number { return take(&Holder(p)) }
			`,
		},
		"ALocalWrittenAfterTheStore": {
			src: holder + `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f() -> number {
					val mut o = {x: 1}
					sink = Holder(&o)
					o.x = 2
					return sink.m()
				}
			`,
			want: []string{"13:6-13:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ABorrowInATypeArgument": {
			src: box + `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(p: &{x: number}) -> undefined { sink = Box(p) }
			`,
			want: []string{"10:13-10:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		// The interface's type argument exposes the borrow, so the call does not hide it.
		"ABorrowTheInterfaceExposes": {
			src: exposed + `
				declare fn take(t: Get<&{x: number}>) -> number
				fn f(p: &{x: number}) -> number { return take(Cell(p)) }
			`,
		},
		"ABorrowAGenericCalleeExposes": {
			src: exposed + `
				declare fn take<T>(t: Get<T>) -> number
				fn f(p: &{x: number}) -> number { return take(Cell(p)) }
			`,
		},
		"OneBorrowExposedAndOneHidden": {
			src: exposed + `
				declare fn take(t: Get<&{x: number}>) -> number
				fn f(p: &{x: number}, q: &{x: number}) -> number { return take(Pair(q, p)) }
			`,
			want: []string{"19:13-19:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		// The lifetime of the borrow `peek` returns belongs to the interface's body, so the type
		// of `sink` does not expose it.
		"AMethodThatReturnsTheBorrow": {
			src: peeker + `
				interface P { peek(&self) -> &{x: number}, n(&self) -> number }
				declare var sink: P
				fn f(p: &{x: number}) -> undefined { sink = Peeker(p) }
			`,
			want: []string{"28:13-28:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"AMethodThatReturnsTheBorrowInAClass": {
			src: peeker + `
				interface P { wrap(&self) -> Cell<&{x: number}>, n(&self) -> number }
				declare var sink: P
				fn f(p: &{x: number}) -> undefined { sink = Peeker(p) }
			`,
			want: []string{"28:13-28:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"AnOwnedTypeArgument": {
			src: box + `
				interface I { m(&self) -> number }
				declare var sink: I
				fn f(n: number) -> undefined { sink = Box(n) }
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

// Returning an instance as an inline object type ties the result to the borrow it holds.
func TestInferAClassInstanceReturnedAsAnObjectType(t *testing.T) {
	values, _, errs := inferSource(t, `
		class Holder<'a> {
			p: &'a {x: number},
			constructor(&mut self, p: &'a {x: number}) { self.p = p },
			m(&self) -> number { return self.p.x },
		}
		fn f(p: &{x: number}) -> {m(&self) -> number, ...} { return Holder(p) }
	`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a {x: number}) -> {'a m() -> number, ...}", values["f"])
}

// An array of borrows fills an iterable whose element type writes the borrow.
func TestAnArrayOfBorrowsFillsAnIterable(t *testing.T) {
	tests := map[string]string{
		"WrittenElement": `
			declare fn eat(t: Iterable<&{x: number}>) -> number
			fn f(ps: Array<&{x: number}>) -> number { return eat(ps) }
		`,
		"GenericElement": `
			declare fn eat<T>(t: Iterable<T>) -> number
			fn f(ps: Array<&{x: number}>) -> number { return eat(ps) }
		`,
	}
	for name, src := range tests {
		t.Run(name, func(t *testing.T) {
			_, errs := inferAgainstTree(t, src)
			require.Empty(t, errs)
		})
	}
}
