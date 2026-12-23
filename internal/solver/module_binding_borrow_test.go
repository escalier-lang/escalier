package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestModuleBindingMovesAndBorrows covers moves and borrows of a binding declared at a
// module's top level. A function's body tracks each module-level binding it reaches, and a
// call of a module function takes a loan of each module-level binding that function reaches.
func TestModuleBindingMovesAndBorrows(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		// Moving x out of the module-level binding would leave test callable only once, and an
		// exported test gives no way to tell whether it already ran. So the first move is an
		// error. The second reports only that x was already moved.
		"MovedTwiceInOneFunction": {
			src: `
				declare fn take(x: {v: number}) -> undefined
				val x = {v: 1}
				fn test() -> undefined {
					take(x)
					take(x)
				}
			`,
			want: []string{
				"5:11-5:12: cannot move module-level value 'x' inside a function. Borrow it with `&x`",
				"6:11-6:12: use of moved value 'x'",
			},
		},
		"CallReadsAfterTheMove": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				declare fn take(x: {v: number}) -> undefined
				val x = {v: 1}
				fn peek() -> undefined { readRead(&x, &x) }
				fn test() -> undefined {
					take(x)
					peek()
				}
			`,
			want: []string{
				"7:11-7:12: cannot move module-level value 'x' inside a function. Borrow it with `&x`",
				"8:6-8:10: this call runs 'peek', which reads 'x' after it was moved",
			},
		},
		"CallWritesWhileBorrowed": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn bump() -> undefined { x.v = 5 }
				fn test() -> undefined {
					val a = &x
					bump()
					readRead(a, a)
				}
			`,
			want: []string{"7:6-7:10: this call runs 'bump', which writes 'x' while it is borrowed as immutable"},
		},
		// The awaited call runs bump before test resumes, so a reads x across the write.
		"AwaitedCallWritesWhileBorrowed": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				async fn bump() -> Promise<undefined> { x.v = 5 }
				async fn test() -> Promise<undefined> {
					val a = &x
					await bump()
					readRead(a, a)
				}
			`,
			want: []string{"7:12-7:16: this call runs 'bump', which writes 'x' while it is borrowed as immutable"},
		},
		"CallReadsWhileBorrowed": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn look() -> undefined { readRead(&x, &x) }
				fn test() -> undefined {
					val a = &x
					look()
					readRead(a, a)
				}
			`,
			want: nil,
		},
		"CallWritesThroughAnotherModuleFunction": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn bump() -> undefined { x.v = 5 }
				fn bumpTwice() -> undefined {
					bump()
					bump()
				}
				fn test() -> undefined {
					val a = &x
					bumpTwice()
					readRead(a, a)
				}
			`,
			want: []string{"11:6-11:15: this call runs 'bumpTwice', which writes 'x' while it is borrowed as immutable"},
		},
		"ParameterShadowsAModuleBindingACalleeWrites": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn bump() -> undefined { x.v = 5 }
				fn test(x: {v: number}) -> undefined {
					val a = &x
					bump()
					readRead(a, a)
				}
			`,
			want: nil,
		},
		"ClosureCallsAModuleFunctionThatWrites": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn bump() -> undefined { x.v = 5 }
				fn test() -> undefined {
					val a = &x
					val g = fn () { bump() }
					g()
					readRead(a, a)
				}
			`,
			want: []string{"8:6-8:7: this call runs 'g', which writes 'x' while it is borrowed as immutable"},
		},
		"ClosureCallsAModuleFunctionBesideALocalOfTheSameName": {
			src: `
				declare fn readRead(a: &{v: number}, b: &{v: number}) -> undefined
				val mut x = {v: 1}
				fn bump() -> undefined { x.v = 5 }
				fn test() -> undefined {
					val mut x = {v: 2}
					val a = &x
					val g = fn () { bump() }
					g()
					readRead(a, a)
				}
			`,
			want: nil,
		},
		"ClassValueReadTwice": {
			src: `
				class Foo { v: number }
				fn test() -> undefined {
					val a = Foo
					val b = Foo
				}
			`,
			want: nil,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestModuleBindingMutBorrowStore covers stores into a module-level binding that holds a `&mut`
// borrow. The store copies the borrow, so the source stays usable, and the copy is `'static`.
func TestModuleBindingMutBorrowStore(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"UnionBinding": {
			src: `
				declare var sink: &mut {x: number} | null
				fn g(m: &'static mut {x: number}) -> undefined {
					sink = m
					m.x = 1
				}
			`,
		},
		"ConditionalSource": {
			src: `
				declare var sink: &mut {x: number}
				fn g(c: boolean, m: &'static mut {x: number}, n: &'static mut {x: number}) -> undefined {
					sink = if c { m } else { n }
					m.x = 1
					n.x = 2
				}
			`,
		},
		"FromAnotherModuleBinding": {
			src: `
				declare var sink: &mut {x: number}
				declare var other: &mut {x: number}
				fn g() -> undefined {
					sink = other
					other.x = 1
				}
			`,
		},
		// A write through the binding could store a string in a field m reads as a number.
		"FieldTypeIsInvariant": {
			src: `
				declare var sink: &mut {x: number | string}
				fn g(m: &'static mut {x: number}) -> undefined {
					sink = m
				}
			`,
			want: []string{"4:6-4:14: cannot constrain string <: number"},
		},
		"ParameterWithoutStatic": {
			src: `
				declare var sink: &mut {x: number}
				fn g(m: &mut {x: number}) -> undefined {
					sink = m
				}
			`,
			want: []string{"3:13-3:29: the body keeps 'm' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"BorrowNotWritten": {
			src: `
				declare var sink: &mut {x: number}
				fn g() -> undefined {
					val mut p = {x: 1}
					sink = p
				}
			`,
			want: []string{"5:13-5:14: this value is borrowed by its destination, so write the borrow: `&mut`"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}
