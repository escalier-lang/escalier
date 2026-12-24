package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBorrowDistributesOverUnion asserts that a borrow of a union renders as the union of its
// members' borrows, with each value-type member left bare, wherever the borrow comes from.
func TestBorrowDistributesOverUnion(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "MutBorrowOfAnObjectOrAString",
			src: `type Flat = {a: number}
				declare fn f(c: &mut (Flat | string)) -> undefined`,
			want: "fn (c: &mut Flat | string) -> undefined",
		},
		{
			name: "EachBorrowSharesTheWrittenLifetime",
			src:  `declare fn f<'a>(c: &'a ({x: number} | {y: number} | undefined)) -> &'a {x: number}`,
			want: "fn <'a>(c: &'a {x: number} | &'a {y: number} | undefined) -> &'a {x: number}",
		},
		{
			// The borrow keeps the name of a union it borrows through an alias.
			name: "AliasKeepsItsName",
			src: `type Shape = {x: number} | string
				declare fn f(c: &Shape) -> undefined`,
			want: "fn (c: &Shape) -> undefined",
		},
		{
			name: "TypeParameterInstantiatedAtAUnion",
			src: `declare fn borrow<'a, T>(c: &'a T) -> &'a T
				declare fn make() -> {x: number} | string
				fn f<'a>(c: &'a ({x: number} | string)) { return borrow(c) }`,
			want: "fn <'a>(c: &'a {x: number} | string) -> &'a {x: number} | string",
		},
		{
			name: "BorrowOfAUnionField",
			src:  `fn f(o: &{p: {x: number} | string}) { return &o.p }`,
			want: "fn <'a>(o: &'a {p: {x: number} | string}) -> &'a {x: number} | string",
		},
		{
			name: "MutBorrowOfAUnionField",
			src:  `fn f(o: &mut {p: {x: number} | string}) { return &mut o.p }`,
			want: "fn <'a>(o: &'a mut {p: {x: number} | string}) -> &'a mut {x: number} | string",
		},
		{
			name: "BorrowOfAFieldThroughAUnionReceiver",
			src: `fn f(q: &mut ({p: {x: number}} | {p: {x: number}, z: number})) {
					return &mut q.p
				}`,
			want: "fn <'a>(q: &'a mut {p: {x: number}} | &'a mut {p: {x: number}, z: number}) -> &'a mut {x: number}",
		},
		{
			name: "TypeParameterBesideAConcreteMember",
			src:  `fn f<T>(q: &({x: number} | T)) -> &({x: number} | T) { return q }`,
			want: "fn <T, 'a>(q: &'a {x: number} | &'a T) -> &'a {x: number} | &'a T",
		},
		{
			name: "TypeParameterBesideUndefined",
			src:  `fn f<T>(q: &(T | undefined)) -> &(T | undefined) { return q }`,
			want: "fn <T, 'a>(q: &'a T | undefined) -> &'a T | undefined",
		},
		{
			name: "RestPatternBesideAValueType",
			src: `fn f(q: &({p: {x: number}, r: {y: number}} | string)) {
					return match q { {p, ...rest} => rest, _ => 0 }
				}`,
			want: "fn <'a>(q: &'a {p: {x: number}, r: {y: number}} | string) -> &'a {r: {y: number}} | 0",
		},
		{
			// p ends with the function, so the result owns the value of the union it borrowed.
			name: "BorrowOfAUnionLocalIsReturnedOwned",
			src: `fn f() {
					val p: {x: number} | {y: string} = {x: 1}
					return &p
				}`,
			want: "fn () -> {x: number} | {y: string}",
		},
		{
			name: "BorrowOfALocalObjectOrStringIsReturnedOwned",
			src: `fn f() {
					val p: {x: number} | string = {x: 1}
					return &p
				}`,
			want: "fn () -> {x: number} | string",
		},
		{
			name: "BorrowOfAUnionLocalInsideAReturnedObject",
			src: `fn f() {
					val p: {x: number} | string = {x: 1}
					return {a: &p}
				}`,
			want: "fn () -> {a: {x: number} | string}",
		},
		{
			name: "BranchesBorrowingUnionLocalsAreReturnedOwned",
			src: `fn f(b: boolean) {
					val p: {x: number} | string = {x: 1}
					val q: {x: number} | string = "a"
					return if b { &p } else { &q }
				}`,
			want: "fn (b: boolean) -> {x: number} | string",
		},
		{
			// What `O["k"]` reduces to decides whether it is borrowed, so the borrow stays whole.
			name: "UnreducedMemberKeepsTheBorrowWhole",
			src: `type O = {k: {y: number}}
				declare fn f(c: &({x: number} | O["k"])) -> undefined`,
			want: `fn (c: &({x: number} | O["k"])) -> undefined`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values["f"])
		})
	}
}

// TestBorrowOfUnionArguments covers which values a parameter typed as a borrow of a union, or
// as a borrow of a type parameter, accepts.
func TestBorrowOfUnionArguments(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "MutBorrowOrString",
			src: `type Flat = {a: number}
declare fn f(c: &mut (Flat | string)) -> undefined
fn g() {
	val mut x: Flat = {a: 1}
	f(&mut x)
	f("s")
}`,
		},
		{
			name: "ImmutableBorrowIntoMutBorrow",
			src: `type Flat = {a: number}
declare fn f(c: &mut (Flat | string)) -> undefined
fn g() {
	val y: Flat = {a: 1}
	f(&y)
}`,
			want: []string{"5:4-5:6: cannot constrain Flat <: mut Flat | string"},
		},
		{
			name: "MutBorrowOfTypeParameterTakesAString",
			src: `declare fn h<T>(c: &mut T) -> undefined
fn k() { h("s") }`,
		},
		{
			name: "MutBorrowOfTypeParameterTakesAWholeUnion",
			src: `declare fn h<T>(c: &mut T) -> undefined
fn k(q: &mut ({x: number} | {y: number} | string)) { h(q) }`,
		},
		{
			name: "MutBorrowOfTypeParameterStillNeedsTheBorrowWritten",
			src: `declare fn h<T>(c: &mut T) -> undefined
fn k(mut p: {x: number}) { h(p) }`,
			want: []string{"2:30-2:31: this argument is borrowed by the callee, so write the borrow: `&mut`"},
		},
		{
			name: "BorrowOfAUnionLocal",
			src: `declare fn f(c: &({x: number} | string)) -> undefined
fn g(p: {x: number} | string) { f(&p) }`,
		},
		{
			// The names on the two sides differ, so neither side is checked by name alone.
			name: "AliasAndWrittenUnion",
			src: `type U = {x: number} | string
declare fn alias(c: &mut U) -> undefined
declare fn written(c: &mut ({x: number} | string)) -> undefined
fn f(p: &mut U, q: &mut ({x: number} | string), r: &mut {x: number}) {
	written(p)
	alias(q)
	alias(r)
	alias("s")
}`,
		},
		{
			name: "AliasOfAValueType",
			src: `type N = number
type F = fn () -> number
declare fn f(c: &({x: number} | N)) -> undefined
declare fn g(c: &mut ({x: number} | F)) -> undefined
fn k(n: N, h: F) {
	f(5)
	f(n)
	g(h)
}`,
		},
		{
			name: "OwnedUnionNeedsTheBorrowWritten",
			src: `declare fn f(c: &({x: number} | string)) -> undefined
fn g(p: {x: number} | string) { f(p) }
fn h(p: {x: number} | string) { val r: &({x: number} | string) = p }`,
			want: []string{
				"2:35-2:36: this argument is borrowed by the callee, so write the borrow: `&`",
				"3:66-3:67: this value is borrowed by its destination, so write the borrow: `&`",
			},
		},
		{
			name: "OwnedUnionReadFromAFieldNeedsTheBorrowWritten",
			src: `declare fn f(c: &({x: number} | string)) -> undefined
val p: {x: number} | string = {x: 1}
fn g(o: {p: {x: number} | string}) { f(o.p) }
fn h() { f(p) }`,
			want: []string{
				"3:40-3:43: this argument is borrowed by the callee, so write the borrow: `&`",
				"4:12-4:13: this argument is borrowed by the callee, so write the borrow: `&`",
			},
		},
		{
			// T is the element type alone, and the caller's `undefined` comes from the signature.
			name: "GenericMutBorrowIntoAnOptionalBorrow",
			src: `declare fn first<T>(xs: &mut Array<T>) -> &mut T | undefined
declare fn id<T>(c: &mut T) -> &mut T
fn f(xs: &mut Array<{x: number}>) -> &mut {x: number} | undefined { return first(xs) }
fn g(p: &mut {x: number}) -> &mut {x: number} | undefined { return id(p) }`,
		},
		{
			name: "GenericBorrowIntoTheWholeUnion",
			src: `declare fn id<T>(c: &mut T) -> &mut T
fn f(c: &mut ({x: number} | {y: number} | string)) -> &mut ({x: number} | {y: number} | string) {
	return id(c)
}`,
		},
		{
			name: "UnreducedMember",
			src: `type O = {k: {y: number}}
declare fn f(c: &({x: number} | O["k"])) -> undefined
fn g(p: {y: number}) { f(&p) }`,
		},
		{
			// The second element needs 'a to outlive 'b. The two elements differ only in which
			// member each lifetime belongs to.
			name: "EachMemberKeepsItsOwnLifetime",
			src: `type U = {f: number} | string
type P = {f: number}
type Q = {g: number}
fn f<'a, 'b>(u: &'a U) -> [&'a P | &'b Q | string, &'a Q | &'b P | string] { return [u, u] }`,
			want: []string{"4:6-4:8: the body requires 'a to outlive 'b, but the signature does not declare it; add the bound 'a: 'b"},
		},
		{
			name: "BoundedTypeParameter",
			src: `type P = {x: number}
type Q = {y: number}
fn f<T: P | Q>(t: &T) -> &(P | Q) { return t }`,
		},
		{
			name: "MutBorrowOfBoundedTypeParameter",
			src: `type P = {x: number}
type Q = {y: number}
fn f<T: P | Q>(t: &mut T) -> &mut (P | Q) { return t }`,
			want: []string{"3:52-3:53: cannot constrain mut T <: mut P | mut Q"},
		},
		{
			name: "WrittenBorrowOfAValueType",
			src: `fn a(x: &string) {}
fn b(x: &mut string) {}`,
			want: []string{
				"1:9-1:16: Unsupported: borrow of a non-borrowable type",
				"2:9-2:20: Unsupported: borrow of a non-borrowable type",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestRecursiveBorrowOfUnion asserts that a check between a borrow of a recursive union alias
// and a union written with the borrow inside it ends, both when it holds and when it fails.
func TestRecursiveBorrowOfUnion(t *testing.T) {
	const outside = "type M = {next: &M, x: number} | string\n"
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "NamedUnionIntoWrittenUnion",
			src: outside + `type K = {next: &K | string, x: number}
fn f(q: &M) { val c: &K | string = q }`,
		},
		{
			name: "WrittenUnionIntoNamedUnion",
			src: outside + `type K = {next: &K | string, x: number}
fn f(q: &K | string) { val c: &M = q }`,
		},
		{
			name: "MismatchedField",
			src: outside + `type K = {next: &K | string, x: string}
fn f(q: &M) { val c: &K | string = q }`,
			want: []string{"3:36-3:37: cannot constrain object <: K | string"},
		},
		{
			// The argument T receives grows with each step and never reaches the type.
			name: "GrowingArgument",
			src: `type W<T> = {next: &W<{b: T}>, x: number} | string
type V<T> = {next: &V<{c: T}> | string, x: number}
fn f(p: &W<number>) { val a: &V<number> | string = p }`,
			want: []string{
				"2:8-2:9: no argument passed to type parameter T can appear in the type, so V<number> and V<string> are the same type",
				"1:8-1:9: no argument passed to type parameter T can appear in the type, so W<number> and W<string> are the same type",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestBorrowOfUnionKeepsItsMutability covers mutation through a union of borrows. Each borrow in
// the union decides it, and the binding that holds the union does not.
func TestBorrowOfUnionKeepsItsMutability(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "WriteThroughMutBorrowInAnImmutableBinding",
			src:  `fn f(q: &mut ({x: number} | {x: number, y: number})) { q.x = 1 }`,
		},
		{
			name: "MutReborrowOfAnImmutableBorrow",
			src:  `fn f(q: &({x: number} | string)) { val r = &mut q }`,
			want: []string{"1:44-1:50: cannot constrain immutable object <: mutable object"},
		},
		{
			name: "MutReborrowOfAnImmutableBorrowInAMutBinding",
			src: `fn f(q: &({x: number} | string)) {
	val mut z = q
	val r = &mut z
}`,
			want: []string{"3:10-3:16: cannot constrain immutable object <: mutable object"},
		},
		{
			name: "WriteThroughAnImmutableBorrowInAMutBinding",
			src: `fn f(q: &({x: number} | {x: string})) {
	val mut z = q
	z.x = 1
}`,
			want: []string{"3:2-3:9: cannot constrain immutable object <: mutable object"},
		},
		{
			name: "MutLeafThroughAnImmutableBorrow",
			src: `fn f(q: &({p: {x: number}} | string)) {
	return match q { {mut p} => p, _ => 0 }
}`,
			want: []string{"2:20-2:25: cannot bind a `mut` leaf through an immutable borrow; the scrutinee must be owned or a `&mut` borrow"},
		},
		{
			name: "MoveWhileAFieldReadThroughAUnionIsHeld",
			src: `fn g(q: &({p: {x: number}} | {p: {x: number}, z: number})) { return &q.p }
fn f() {
	val a: {p: {x: number}} | {p: {x: number}, z: number} = {p: {x: 1}}
	val r = g(&a)
	val z = a
	return r.x
}`,
			want: []string{"5:10-5:11: cannot move 'a' while it is borrowed"},
		},
		{
			name: "StaticReturnOfAFieldReadThroughAUnion",
			src: `fn f(q: &({p: {x: number}} | {p: {x: number}, z: number})) -> &'static {x: number} {
	return &q.p
}`,
			want: []string{"1:9-1:57: the body keeps 'q' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		{
			name: "StoreThroughAUnionOfMutBorrows",
			src: `type P = {x: number}
declare fn put<'a>(c: &mut ({r: &'a P} | {s: &'a P}), p: &'a P) -> undefined
fn f() {
	val mut c: {r: &P} | {s: &P} = {r: &{x: 1}}
	val p: P = {x: 1}
	put(&mut c, &p)
	val z = p
	return c
}`,
			want: []string{"7:10-7:11: cannot move 'p' while it is borrowed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestMatchOverUnionOfBorrows asserts that a `match` over a union read through a borrow needs a
// branch for each member and no more.
func TestMatchOverUnionOfBorrows(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "EveryMember",
			src:  "fn f(o: &mut {f: {x: number} | {y: string}}) { return match o.f { {x} => x, {y} => y } }",
		},
		{
			name: "MissingMember",
			src:  "fn f(o: &mut {f: {x: number} | {y: string}}) { return match o.f { {x} => x } }",
			want: []string{"1:55-1:77: match is not exhaustive; add a branch for `{y: string}`"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestBorrowOfUnionTellsApartSameNamedTypes asserts that a check of a borrow of a union alias
// is decided by its own type arguments when an earlier check read the same way in source.
func TestBorrowOfUnionTellsApartSameNamedTypes(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "TypeParameters",
			src: `type Box<T> = {v: T} | string
val f: fn <T: {n: number}>(q: &'static Box<T>) -> &{v: {n: number}} | string = fn (q) { return q }
val g: fn <T: {s: string}>(q: &'static Box<T>) -> &{v: {n: number}} | string = fn (q) { return q }`,
			want: []string{"3:80-3:99: cannot constrain object <: object | string"},
		},
		{
			name: "TypeofValues",
			src: `type Box<T> = {v: T} | string
fn f() {
	val x = {n: 1}
	val inner = fn (q: &'static Box<typeof x>) -> &{v: {n: number}} | string { return q }
}
fn g() {
	val x = {s: "a"}
	val inner = fn (q: &'static Box<typeof x>) -> &{v: {n: number}} | string { return q }
}`,
			want: []string{"8:84-8:85: cannot constrain object <: object | string"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}
