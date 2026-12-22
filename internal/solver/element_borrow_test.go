package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestElementBorrowSignature asserts the signature inferred for a function that returns an
// element of its container parameter. A borrow of an element of a borrowed container has the
// container's lifetime, and an owned container yields the element itself.
func TestElementBorrowSignature(t *testing.T) {
	cases := map[string]struct {
		src  string
		want string
	}{
		"MutArray": {
			src:  "fn f(arr: &mut Array<{x: number}>) { return &mut arr[0] }",
			want: "fn <'a>(arr: &'a mut Array<{x: number}>) -> &'a mut {x: number}",
		},
		"ImmutableArray": {
			src:  "fn f(arr: &Array<{x: number}>) { return &arr[0] }",
			want: "fn <'a>(arr: &'a Array<{x: number}>) -> &'a {x: number}",
		},
		"OwnedArray": {
			src:  "fn f(arr: Array<{x: number}>) { return arr[0] }",
			want: "fn (arr: Array<{x: number}>) -> {x: number}",
		},
		"ValueElement": {
			src:  "fn f(arr: &mut Array<number>) { return arr[0] }",
			want: "fn (arr: &mut Array<number>) -> number",
		},
		"Tuple": {
			src:  "fn f(t: &[{x: number}, string]) { return &t[0] }",
			want: "fn <'a>(t: &'a [{x: number}, string]) -> &'a {x: number}",
		},
		"VariadicTuplePrefix": {
			src:  "fn f(t: &[{x: number}, ...Array<{y: number}>]) { return &t[0] }",
			want: "fn <'a>(t: &'a [{x: number}, ...Array<{y: number}>]) -> &'a {x: number}",
		},
		"VariadicTupleRest": {
			src:  "fn f(t: &[{x: number}, ...Array<{y: number}>]) { return &t[3] }",
			want: "fn <'a>(t: &'a [{x: number}, ...Array<{y: number}>]) -> &'a {y: number} | undefined",
		},
		// Position 1 always exists, and holds the suffix value when the middle is empty.
		"VariadicTupleSuffix": {
			src:  "fn f(t: &[{x: number}, ...Array<{y: number}>, {z: number}]) { return &t[1] }",
			want: "fn <'a>(t: &'a [{x: number}, ...Array<{y: number}>, {z: number}]) -> &'a ({y: number} | {z: number})",
		},
		"VariadicTupleValueRest": {
			src:  "fn f(t: &[{x: number}, ...Array<number>]) { return t[1] }",
			want: "fn (t: &[{x: number}, ...Array<number>]) -> number | undefined",
		},
		"OwnedVariadicTupleRest": {
			src:  "fn f(t: [{x: number}, ...Array<{y: number}>]) { return t[3] }",
			want: "fn (t: [{x: number}, ...Array<{y: number}>]) -> {y: number} | undefined",
		},
		"VariadicTupleDynamicKey": {
			src:  "fn f(t: &[{x: number}, ...Array<{y: number}>], i: number) { return &t[i] }",
			want: "fn <'a>(t: &'a [{x: number}, ...Array<{y: number}>], i: number) -> &'a ({x: number} | {y: number})",
		},
		"IndexSignature": {
			src:  "fn f(d: &mut {[k: string]?: {x: number}}, k: string) { return &mut d[k] }",
			want: "fn <'a>(d: &'a mut {[k: string]?: {x: number}}, k: string) -> &'a mut {x: number} | undefined",
		},
		// An element that is a borrow is handed on at its own lifetime.
		"BorrowElement": {
			src:  "fn f(arr: &mut Array<&{x: number}>) { return arr[0] }",
			want: "fn <'a>(arr: &mut Array<&'a {x: number}>) -> &'a {x: number}",
		},
		"UnionElement": {
			src:  "fn f(arr: &mut Array<{x: number} | string>) { return &arr[0] }",
			want: "fn <'a>(arr: &'a mut Array<{x: number} | string>) -> &'a ({x: number} | string)",
		},
		// The borrow lasts as long as the borrow of whichever array it came from.
		"JoinedArrays": {
			src: `fn f(a: &mut Array<{x: number}>, b: &mut Array<{y: number}>, c: boolean) {
				val r = if c { a } else { b }
				return &mut r[0]
			}`,
			want: "fn <'a: 'c, 'b: 'c, 'c>(a: &'a mut Array<{x: number}>, b: &'b mut Array<{y: number}>, c: boolean) -> &'c mut ({x: number} | {y: number})",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tc.want, values["f"])
		})
	}
}

// TestElementMutationThroughBorrow covers writes, `&mut` borrows and `&mut self` calls on an
// element. Each is accepted through a `&mut` container and rejected through a `&` one.
func TestElementMutationThroughBorrow(t *testing.T) {
	const immutableObject = "cannot constrain immutable object <: mutable object"
	cases := map[string]struct {
		src  string
		want []string
	}{
		"MutArray": {src: "fn f(arr: &mut Array<{x: number}>) { arr[0].x = 2 }"},
		"MutArrayDynamicKey": {
			src: "fn f(arr: &mut Array<{x: number}>, i: number) { arr[i].x = 2 }",
		},
		"MutArrayAlias": {
			src: `type Points = Array<{x: number}>
fn f(arr: &mut Points) { arr[0].x = 2 }`,
		},
		"MutNestedArray":    {src: "fn f(arr: &mut Array<Array<{x: number}>>) { arr[0][1].x = 2 }"},
		"MutNestedStore":    {src: "fn f(arr: &mut Array<Array<number>>) { arr[0][1] = 2 }"},
		"MutFieldOfElement": {src: "fn f(arr: &mut Array<{f: {x: number}}>) { arr[0].f.x = 2 }"},
		"MutElementOfField": {src: "fn f(o: &mut {a: Array<{x: number}>}) { o.a[0].x = 2 }"},
		"MutTuple":          {src: "fn f(t: &mut [{x: number}, string]) { t[0].x = 2 }"},
		"MutBorrowElement":  {src: "fn f(arr: &mut Array<{x: number}>) { val p = &mut arr[0]\n p.x = 2 }"},
		"MutMethodCall": {
			src: `class P { x: number, bump(&mut self) -> undefined { self.x = 1 } }
fn f(arr: &mut Array<P>) { arr[0].bump() }`,
		},
		"ImmutableArray": {
			src:  "fn f(arr: &Array<{x: number}>) { arr[0].x = 2 }",
			want: []string{"1:34-1:46: " + immutableObject},
		},
		"ImmutableTuple": {
			src:  "fn f(t: &[{x: number}, string]) { t[0].x = 2 }",
			want: []string{"1:35-1:45: " + immutableObject},
		},
		"ImmutableBorrowElement": {
			src:  "fn f(arr: &Array<{x: number}>) { val p = &mut arr[0] }",
			want: []string{"1:42-1:53: " + immutableObject},
		},
		"ImmutableMethodCall": {
			src: `class P { x: number, bump(&mut self) -> undefined { self.x = 1 } }
fn f(arr: &Array<P>) { arr[0].bump() }`,
			want: []string{"2:24-2:35: cannot constrain immutable P <: mutable P"},
		},
		"ImmutableElementBinding": {
			src: "fn f(arr: &Array<{x: number}>) { val mut p = arr[0]\n p.x = 2 }",
			want: []string{
				"1:46-1:52: this value is borrowed by its destination, so write the borrow: `&`",
				"2:2-2:9: " + immutableObject,
			},
		},
		// A `&` element keeps its own mutability under a `&mut` array.
		"ImmutableElementInMutArray": {
			src:  "fn f(arr: &mut Array<&{x: number}>) { arr[0].x = 2 }",
			want: []string{"1:22-1:34: " + immutableObject},
		},
		"JoinedMutAndImmutable": {
			src: `fn f(a: &mut Array<{x: number}>, b: &Array<{x: number}>, c: boolean) {
	val r = if c { a } else { b }
	r[0].x = 2
}`,
			want: []string{"3:2-3:12: " + immutableObject},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestBorrowedElementIntoOwnedSlot asserts that an element read through a borrow does not
// fill an owned destination, so the container and the destination never both own it.
func TestBorrowedElementIntoOwnedSlot(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"PushFromImmutableArray": {
			src: `type Flat = {x: number}
fn f(arr: &Array<Flat>, mut keep: Array<Flat>) -> undefined { keep.push(arr[0]) }`,
			want: []string{"1:13-1:24: cannot use borrowed &Flat as owned object"},
		},
		"PushFromMutArray": {
			src: `type Flat = {x: number}
fn f(arr: &mut Array<Flat>, mut keep: Array<Flat>) -> undefined { keep.push(arr[0]) }`,
			want: []string{"1:13-1:24: cannot use borrowed &mut Flat as owned object"},
		},
		"PushFromTuple": {
			src: `type Flat = {x: number}
fn f(t: &[Flat, Flat], mut keep: Array<Flat>) -> undefined { keep.push(t[0]) }`,
			want: []string{"1:13-1:24: cannot use borrowed &Flat as owned object"},
		},
		"OwnedReturn": {
			src:  "fn f(arr: &Array<{x: number}>) -> {x: number} { return arr[0] }",
			want: []string{"1:35-1:46: cannot use borrowed &object as owned object"},
		},
		"ValueElement": {
			src: "fn f(arr: &Array<number>, mut keep: Array<number>) -> undefined { keep.push(arr[0]) }",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestMatchBorrowedUnionMembers covers exhaustiveness over a union whose members are borrows,
// which is what a read of a union-typed element or field through a borrow yields.
func TestMatchBorrowedUnionMembers(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"Element": {
			src: "fn f(arr: &Array<{x: number} | {y: string}>) { return match arr[0] { {x} => x, {y} => y } }",
		},
		"Field": {
			src: "fn f(o: &mut {f: {x: number} | {y: string}}) { return match o.f { {x} => x, {y} => y } }",
		},
		"ClassMembers": {
			src: `class A { x: number }
class B { y: string }
fn f(arr: &mut Array<A | B>) { return match arr[0] { A {x} => x, B {y} => y } }`,
		},
		"EnumOrUndefined": {
			src: `enum O { S(v: number), N() }
fn f(arr: &Array<O | undefined>) { return match arr[0] { O.S(v) => v, O.N() => 0, undefined => 1 } }`,
		},
		"MutAnnotations": {
			src: `class A { x: number }
class B { y: string }
fn f(arr: &mut Array<A | B>) { return match arr[0] { a: &mut A => 1, b: &mut B => 2 } }`,
		},
		"MissingVariant": {
			src: `enum O { S(v: number), N() }
fn f(arr: &Array<O | undefined>) { return match arr[0] { O.S(v) => v, undefined => 1 } }`,
			want: []string{"2:43-2:87: match is not exhaustive; add a branch for `O.N`"},
		},
		"MissingObject": {
			src:  "fn f(arr: &Array<{x: number} | {y: string}>) { return match arr[0] { {x} => x } }",
			want: []string{"1:55-1:80: match is not exhaustive; add a branch for `{y: string}`"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestElementBorrowIsWritten asserts that an element read through a borrow needs its `&` or
// `&mut` written wherever it is borrowed, as F4 states. An element that is copied, and one that
// is itself a borrow, needs nothing written.
func TestElementBorrowIsWritten(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"Binding": {
			src:  "fn f(arr: &Array<{x: number}>) { val p = arr[0] }",
			want: []string{"1:42-1:48: this value is borrowed by its destination, so write the borrow: `&`"},
		},
		"MutBinding": {
			src:  "fn f(arr: &mut Array<{x: number}>) { val p = arr[0] }",
			want: []string{"1:46-1:52: this value is borrowed by its destination, so write the borrow: `&mut`"},
		},
		"Argument": {
			src: `declare fn h(a: &{x: number}) -> undefined
fn f(arr: &Array<{x: number}>, i: number) { h(arr[i]) }`,
			want: []string{"2:47-2:53: this argument is borrowed by the callee, so write the borrow: `&`"},
		},
		"Return": {
			src:  "fn f(arr: &Array<{x: number}>) { return arr[0] }",
			want: []string{"1:41-1:47: this value is borrowed by its destination, so write the borrow: `&`"},
		},
		"WrittenArgument": {
			src: `declare fn h(a: &{x: number}) -> undefined
fn f(arr: &Array<{x: number}>, i: number) { h(&arr[i]) }`,
		},
		"ValueElement":  {src: "fn f(arr: &Array<number>) { val p = arr[0] }"},
		"BorrowElement": {src: "fn f(arr: &Array<&{x: number}>) { val p = arr[0] }"},
		"OptionalBorrowElement": {
			src: "fn f(arr: &Array<&{x: number} | undefined>) { val p = arr[0] }",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestElementReadCopiesValueAlias covers an element or a field whose type is an alias of a
// value type or a function. A read through a borrow copies it.
func TestElementReadCopiesValueAlias(t *testing.T) {
	cases := map[string]struct {
		src  string
		want string
	}{
		"Primitive": {
			src: `type Id = number
fn f(arr: &Array<Id>) -> Id { return arr[0] }`,
			want: "fn (arr: &Array<Id>) -> Id",
		},
		"Function": {
			src: `type F = fn (x: number) -> number
fn f(arr: &Array<F>) { return arr[0](1) }`,
			want: "fn (arr: &Array<F>) -> number",
		},
		"Union": {
			src: `type U = number | string
fn f(arr: &mut Array<U>) -> U { return arr[0] }`,
			want: "fn (arr: &mut Array<U>) -> U",
		},
		"MutField": {
			src: `type Id = number
fn f(o: &mut {a: Id}) -> Id { return o.a }`,
			want: "fn (o: &mut {a: Id}) -> Id",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tc.want, values["f"])
		})
	}
}

// TestGetterReadByUnionKey asserts that a getter reached by a union key yields the value it
// returns, since the receiver does not hold that value.
func TestGetterReadByUnionKey(t *testing.T) {
	_, _, errs := inferSource(t, `class C {
	get a(&self) -> {x: number} { return {x: 1} },
	get b(&self) -> {x: number} { return {x: 2} },
}
fn f(c: &C, k: "a" | "b") -> {x: number} { return c[k] }`)
	require.Empty(t, messagesWithSpan(t, errs))
}

// TestSpreadBorrowedObject covers an object spread whose operand is a borrow. The spread copies
// fields of value types. It is rejected when a field is reference-shaped, since the literal
// would own a value the borrowed object still owns.
func TestSpreadBorrowedObject(t *testing.T) {
	cases := map[string]struct {
		src     string
		want    string
		wantErr []string
	}{
		"Element": {
			src:  "fn f(arr: &Array<{x: number}>) { return {...arr[0], y: 1} }",
			want: "fn (arr: &Array<{x: number}>) -> {x: number, y: 1}",
		},
		"Parameter": {
			src:  "fn f(o: &{x: number}) { return {...o, y: 1} }",
			want: "fn (o: &{x: number}) -> {x: number, y: 1}",
		},
		"ReferenceField": {
			src:     "fn f(arr: &Array<{x: {z: number}}>) { return {...arr[0], y: 1} }",
			want:    "fn (arr: &Array<{x: {z: number}}>) -> {y: 1}",
			wantErr: []string{"1:47-1:56: cannot spread object into an object"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.wantErr, messagesWithSpan(t, errs))
			require.Equal(t, tc.want, values["f"])
		})
	}
}
