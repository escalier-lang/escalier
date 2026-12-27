package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTypeArgumentLoan covers a call whose result holds an argument's borrow through a type
// argument, such as `C(&o)` for a `class C<T>` whose constructor takes a `T`. The result keeps
// the loan of `o` while it is used, so a write to `o` before a later use is rejected.
//
// Each case is the body of a function that owns `o`. `want` holds the full messages, and nil
// means the body checks clean.
func TestTypeArgumentLoan(t *testing.T) {
	const decls = `
		class C<T> {
			v: T,
			constructor(&mut self, v: T) { self.v = v },
			get(&self) -> T { return self.v },
		}
		enum E<T> { Some(v: T), None() }
		declare class Maker { wrap<T>(&self, v: T) -> {a: T} }
		declare val maker: Maker
		declare fn id<T>(x: T) -> T
		declare fn wrap<T>(x: T) -> {a: T, b: number}
		declare fn optional<T>(x: T | null) -> {a: T | null}
		declare fn list<T>(x: T) -> Array<T>
		declare fn collect<T>(...xs: Array<T>) -> Array<T>
		declare fn clone<T>(x: &T) -> T
		declare fn first<T, U>(x: T, y: U) -> T
		declare fn count<T>(x: T) -> number
		declare fn apply<T, U>(x: T, f: fn (x: T) -> U) -> {a: U}
		class P<A, B> {
			a: A,
			b: B,
			constructor(&mut self, a: A, b: B) { self.a = a
				self.b = b },
			second(&self) -> B { return self.b },
		}
		type GList<T> = {head: T, tail: GList<T> | null}
		type GTree<T> = {v: T, left: GTree<T> | null, right: GTree<T> | null}
		declare fn numbers() -> GList<number>
		declare fn tree<T>(x: T) -> GTree<T>
		declare fn measure<T>(x: T) -> GTree<number>
		declare fn second<T, U>(p: {a: T, b: U}) -> U
		declare fn cloneOptional<T>(x: &T | null) -> T
		declare fn cloneField<T>(x: {a: &T}) -> T
		declare fn fold<T, U>(x: T, init: U, f: fn (acc: U, x: T) -> U) -> U
		declare fn eat(x: {x: number}) -> undefined
	`
	assign := []string{"cannot assign to 'o.x' while it is borrowed as immutable"}

	tests := map[string]struct {
		body string
		want []string
	}{
		"InferredInstance": {
			body: `
				val r = C(&o)
				o.x = 2
				return r.get().x
			`,
			want: assign,
		},
		"AnnotatedInstance": {
			body: `
				val r: C<&{x: number}> = C(&o)
				o.x = 2
				return r.get().x
			`,
			want: assign,
		},
		"InstanceLastUsedBeforeTheWrite": {
			body: `
				val r = C(&o)
				val n = r.get().x
				o.x = 2
				return n
			`,
		},
		"InstanceOfAnInstance": {
			body: `
				val r = C(C(&o))
				o.x = 2
				return r.get().get().x
			`,
			want: assign,
		},
		"BorrowReadOutOfTheInstance": {
			body: `
				val r = C(&o)
				val g = r.get()
				o.x = 2
				return g.x
			`,
			want: assign,
		},
		"InstanceMovedToAnotherBinding": {
			body: `
				val r = C(&o)
				val s = r
				o.x = 2
				return s.get().x
			`,
			want: assign,
		},
		"InstanceOfAMutableBorrow": {
			body: `
				val r = C(&mut o)
				val q = &o
				r.v.x = 5
				return q.x
			`,
			want: []string{"cannot borrow 'o' as immutable while it is borrowed as mutable"},
		},
		"MoveOfTheBorrowedObject": {
			body: `
				val r = C(&o)
				eat(o)
				return r.get().x
			`,
			want: []string{"cannot move 'o' while it is borrowed"},
		},
		"InstanceOfAnOwnedValue": {
			body: `
				val r = C({x: 5})
				o.x = 2
				return r.get().x
			`,
		},
		"InstanceOfACopiedNumber": {
			body: `
				val r = C(o.x)
				o.x = 2
				return r.get()
			`,
		},
		"EnumVariant": {
			body: `
				val r = E.Some(&o)
				o.x = 2
				val s = r
				return 1
			`,
			want: assign,
		},
		"GenericMethod": {
			body: `
				val r = maker.wrap(&o)
				o.x = 2
				return r.a.x
			`,
			want: assign,
		},
		"BareTypeParameter": {
			body: `
				val r = id(&o)
				o.x = 2
				return r.x
			`,
			want: assign,
		},
		"FieldOfTheResult": {
			body: `
				val r = wrap(&o)
				o.x = 2
				return r.a.x
			`,
			want: assign,
		},
		"UnionWithNull": {
			body: `
				val r = optional(&o)
				o.x = 2
				return if r.a == null { 0 } else { 1 }
			`,
			want: assign,
		},
		"ArrayElement": {
			body: `
				val r = list(&o)
				o.x = 2
				return r.length
			`,
			want: assign,
		},
		"RestParameter": {
			body: `
				val r = collect(&o)
				o.x = 2
				return r.length
			`,
			want: assign,
		},
		// `T` sits inside the parameter's borrow, so the result holds what the referent holds and
		// not the borrow of the referent.
		"ReferentThatHoldsNoBorrow": {
			body: `
				val r = clone(&o)
				o.x = 2
				return r.x
			`,
		},
		"ReferentThatHoldsABorrow": {
			body: `
				val h = {a: &o}
				val r = clone(&h)
				o.x = 2
				return r.a.x
			`,
			want: assign,
		},
		"ArgumentTheResultDoesNotMention": {
			body: `
				val p = {x: 1}
				val r = first(&p, &o)
				o.x = 2
				return r.x
			`,
		},
		"ResultWithNoTypeVariable": {
			body: `
				val r = count(&o)
				o.x = 2
				return r
			`,
		},
		"CallbackReturnsTheBorrowInAnObject": {
			body: `
				val r = apply(&o, fn (y) { return {b: y} })
				o.x = 2
				return r.a.b.x
			`,
			want: assign,
		},
		"FoldStoresTheBorrowInItsResult": {
			body: `
				val none: {best: &{x: number} | null} = {best: null}
				val r = fold(&o, none, fn (acc, y) { return {best: y} })
				o.x = 2
				return if r.best == null { 0 } else { 1 }
			`,
			want: assign,
		},
		// The argument passes only what its own type variable can hold, and a number holds no
		// borrow.
		"NumberReadOutOfAnInstanceThatHoldsABorrow": {
			body: `
				val p = P(&o, 5)
				val n = p.second()
				o.x = 2
				return n
			`,
		},
		"NumberFieldOfAnObjectThatHoldsABorrow": {
			body: `
				val n = second({a: &o, b: 5})
				o.x = 2
				return n
			`,
		},
		"OptionalReferentThatHoldsNoBorrow": {
			body: `
				val r = cloneOptional(&o)
				o.x = 2
				return r.x
			`,
		},
		// `r` holds what `h` holds and not the borrow of `h`, so `h` can move.
		"OptionalReferentThatHoldsABorrow": {
			body: `
				val h = {a: &o}
				val r = cloneOptional(&h)
				val k = h
				return r.a.x
			`,
		},
		"ReferentOfAFieldThatHoldsNoBorrow": {
			body: `
				val r = cloneField({a: &o})
				o.x = 2
				return r.x
			`,
		},
		// The walk of a recursive alias stops at its allowance. That does not tie the result to an
		// argument whose type variable it never names.
		"RecursiveArgumentBesideAnUnrelatedBorrow": {
			body: `
				val l = numbers()
				val r = first(l, &o)
				o.x = 2
				return r.head
			`,
		},
		"RecursiveResultThatNamesNoTypeVariable": {
			body: `
				val r = measure(&o)
				o.x = 2
				return r.v
			`,
		},
		"RecursiveResultThatHoldsTheBorrow": {
			body: `
				val r = tree(&o)
				o.x = 2
				return r.v.x
			`,
			want: assign,
		},
		"CallbackReturnsANumber": {
			body: `
				val r = apply(&o, fn (y) { return y.x })
				o.x = 2
				return r.a
			`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			src := decls + "fn go() -> number {\n val mut o = {x: 1}\n" + tc.body + "}"
			_, _, errs := inferSource(t, src)
			require.Equal(t, tc.want, errorMessagesOrNil(errs))
		})
	}
}

// TestInferredReturnLoan covers a call of a function with no return annotation. Each case
// gives the signature the function infers, and then checks a caller that writes `o` while the
// result is still used. The caller needs the inferred callee, since the return type of an
// annotated one is not a variable.
func TestInferredReturnLoan(t *testing.T) {
	assign := []string{"cannot assign to 'o.x' while it is borrowed as immutable"}

	tests := map[string]struct {
		decl string
		sig  string
		use  string
		want []string
	}{
		"ClassInstance": {
			decl: `
				class C<T> { v: T, constructor(&mut self, v: T) { self.v = v } }
				fn make(x) { return C(x) }
			`,
			sig:  "fn <T0>(x: T0) -> C<T0>",
			use:  "r.v.x",
			want: assign,
		},
		"ObjectLiteral": {
			decl: `fn make(x) { return {a: x} }`,
			sig:  "fn <T0>(x: T0) -> {a: T0}",
			use:  "r.a.x",
			want: assign,
		},
		"Parameter": {
			decl: `fn make(x) { return x }`,
			sig:  "fn <T0>(x: T0) -> T0",
			use:  "r.x",
			want: assign,
		},
		"UnrelatedLiteral": {
			decl: `fn make(x) { return {a: 1} }`,
			sig:  "fn (x: unknown) -> {a: 1}",
			use:  "r.a",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.decl)
			require.Empty(t, errs)
			require.Equal(t, tc.sig, values["make"])

			src := tc.decl + "\nfn go() -> number {\n val mut o = {x: 1}\n val r = make(&o)\n o.x = 2\n return " + tc.use + "\n}"
			_, _, errs = inferSource(t, src)
			require.Equal(t, tc.want, errorMessagesOrNil(errs))
		})
	}
}
