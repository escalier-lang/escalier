package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestArrayReadSignature asserts the signature inferred for a function that returns an element of
// its parameter. The `undefined` of an absent element stays outside a borrow of the element.
func TestArrayReadSignature(t *testing.T) {
	cases := map[string]struct {
		src  string
		want string
	}{
		"OwnedArray": {
			src:  "fn f(arr: Array<{x: number}>) { return arr[0] }",
			want: "fn (arr: Array<{x: number}>) -> {x: number} | undefined",
		},
		"ValueElement": {
			src:  "fn f(arr: &mut Array<number>) { return arr[0] }",
			want: "fn (arr: &mut Array<number>) -> number | undefined",
		},
		"BorrowElement": {
			src:  "fn f(arr: &Array<&{x: number}>) { return arr[0] }",
			want: "fn <'a>(arr: &Array<&'a {x: number}>) -> &'a {x: number} | undefined",
		},
		"BorrowOfAnElement": {
			src: `declare fn read(p: &{x: number} | undefined) -> number
fn f(arr: Array<{x: number}>) { return read(&arr[0]) }`,
			want: "fn (arr: Array<{x: number}>) -> number",
		},
		"VariadicTupleRest": {
			src:  "fn f(t: [{x: number}, ...Array<{y: number}>]) { return t[3] }",
			want: "fn (t: [{x: number}, ...Array<{y: number}>]) -> {y: number} | undefined",
		},
		// Position 1 always exists, and holds the suffix value when the middle is empty.
		"VariadicTupleSuffix": {
			src:  "fn f(t: [string, ...Array<number>, boolean]) { return t[1] }",
			want: "fn (t: [string, ...Array<number>, boolean]) -> number | boolean",
		},
		"VariadicTupleDynamicKey": {
			src:  "fn f(t: [string, ...Array<number>], i: number) { return t[i] }",
			want: "fn (t: [string, ...Array<number>], i: number) -> string | number | undefined",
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

// TestUncheckedArrayElement asserts that using an array element as though it is always present is
// rejected, since the array may be too short to hold it.
func TestUncheckedArrayElement(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"FieldWrite": {
			src:  "fn f(mut arr: Array<{x: number}>) { arr[0].x = 2 }",
			want: []string{"1:37-1:49: cannot constrain undefined <: object"},
		},
		"FieldRead": {
			src:  "fn f(arr: &Array<{x: number}>) -> number { return arr[0].x }",
			want: []string{"1:51-1:59: cannot constrain undefined <: object"},
		},
		"Return": {
			src:  "fn f(arr: &Array<number>, i: number) -> number { return arr[i] }",
			want: []string{"1:57-1:63: cannot constrain undefined <: number"},
		},
		"NestedRead": {
			src:  "fn f(arr: &Array<Array<number>>) { return arr[0][1] }",
			want: []string{"1:43-1:52: cannot constrain undefined <: object"},
		},
		"NestedStore": {
			src:  "fn f(arr: &mut Array<Array<number>>) { arr[0][1] = 2 }",
			want: []string{"1:40-1:49: cannot constrain undefined <: object"},
		},
		"BorrowOfAValueElement": {
			src:  "fn f(arr: &Array<number>) { val p = &arr[0] }",
			want: []string{"1:37-1:44: Unsupported: borrow of a non-borrowable type"},
		},
		"NullableReceiver": {
			src:  "fn f(arr: Array<number> | null) { return arr[0] }",
			want: []string{"1:42-1:48: cannot constrain null <: object"},
		},
		// A store fills the element, so its slot is the element type alone.
		"Store": {src: "fn f(arr: &mut Array<number>) { arr[0] = 1 }"},
		"StoreUndefined": {
			src:  "fn f(arr: &mut Array<number>) { arr[0] = undefined }",
			want: []string{"1:42-1:51: cannot constrain undefined <: number"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestCheckedArrayElement covers the forms that read and mutate an element of an owned array once
// it is known to be there.
func TestCheckedArrayElement(t *testing.T) {
	cases := map[string]struct {
		src  string
		want []string
	}{
		"IfVal":           {src: "fn f(mut arr: Array<{x: number}>) { if val p = &mut arr[0] { p.x = 2 } }"},
		"IfValDynamicKey": {src: "fn f(mut arr: Array<{x: number}>, i: number) { if val p = &mut arr[i] { p.x = 2 } }"},
		"ValElse": {
			src: `fn f(mut arr: Array<{x: number}>) {
	val p: &mut {x: number} = &mut arr[0] else { return }
	p.x = 2
}`,
		},
		"Match": {
			src: "fn f(mut arr: Array<{x: number}>) { match &mut arr[0] { undefined => {}, p => { p.x = 2 } } }",
		},
		"NestedArray": {
			src: `fn f(mut arr: Array<Array<{x: number}>>) {
	if val inner = &mut arr[0] {
		inner[1] = {x: 1}
	}
}`,
		},
		// The binding owns the array and its elements, so the binding's `mut` decides.
		"MutMethodCall": {
			src: `class P { x: number, bump(&mut self) -> undefined { self.x = 1 } }
fn f(mut arr: Array<P>) { arr[0]?.bump() }`,
		},
		"NestedPush": {src: "fn f(mut arr: Array<Array<number>>) { arr[0]?.push(1) }"},
		"ImmutableMethodCall": {
			src: `class P { x: number, bump(&mut self) -> undefined { self.x = 1 } }
fn f(arr: Array<P>) { arr[0]?.bump() }`,
			want: []string{"2:23-2:35: cannot mutate 'arr' because its binding is immutable; declare it as `mut arr`"},
		},
		"ImmutableBorrow": {
			src:  "fn f(arr: Array<{x: number}>) { if val p = &arr[0] { p.x = 2 } }",
			want: []string{"1:54-1:61: cannot constrain immutable object <: mutable object"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// TestArrayReadThroughOperators asserts that an array read may be `undefined` however the types
// of the array and the key are written.
func TestArrayReadThroughOperators(t *testing.T) {
	cases := map[string]struct {
		src  string
		want string
	}{
		"IndexedAccessTarget": {
			src: `type O = {items: Array<string>}
fn f(xs: O["items"], i: number) { return xs[i] }`,
			want: `fn (xs: O["items"], i: number) -> string | undefined`,
		},
		"IndexedAccessKey": {
			src: `type O = {i: number}
fn f(xs: Array<string>, i: O["i"]) { return xs[i] }`,
			want: `fn (xs: Array<string>, i: O["i"]) -> string | undefined`,
		},
		"UnionKey": {
			src:  "fn f(xs: Array<string>, i: 0 | 1) { return xs[i] }",
			want: "fn (xs: Array<string>, i: 0 | 1) -> string | undefined",
		},
		"UnionTarget": {
			src:  "fn f(xs: Array<string> | [number], i: 0) { return xs[i] }",
			want: "fn (xs: Array<string> | [number], i: 0) -> string | number | undefined",
		},
		"IntersectionTarget": {
			src:  "fn f(xs: Array<string> & {foo: number}, i: number) { return xs[i] }",
			want: "fn (xs: Array<string> & {foo: number}, i: number) -> string | undefined",
		},
		"TypeParamElement": {
			src:  "fn f<T>(xs: Array<T>, i: number) { return xs[i] }",
			want: "fn <T>(xs: Array<T>, i: number) -> T | undefined",
		},
		"OptionalChain": {
			src:  "fn f(xs: Array<{x: number}>) { return xs[0]?.x }",
			want: "fn (xs: Array<{x: number}>) -> number | undefined",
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

// TestNullableBorrowPattern asserts that a pattern leaf bound out of a borrow that may be
// `undefined` is itself a borrow, so a `match` cannot turn a borrowed value into an owned one.
func TestNullableBorrowPattern(t *testing.T) {
	cases := map[string]struct {
		src  string
		want string
	}{
		"WholeValue": {
			src:  "fn f(p: &{x: number} | undefined) { return match p { undefined => 1, q => q } }",
			want: "fn <'a>(p: &'a {x: number} | undefined) -> 1 | &'a {x: number}",
		},
		"MutWholeValue": {
			src:  "fn f(p: &mut {x: number} | undefined) { return match p { undefined => 1, q => q } }",
			want: "fn <'a>(p: &'a mut {x: number} | undefined) -> 1 | &'a mut {x: number}",
		},
		"Field": {
			src:  "fn f(p: &{a: {b: number}} | undefined) { return match p { undefined => 1, {a} => a, _ => 1 } }",
			want: "fn <'a>(p: &'a {a: {b: number}} | undefined) -> 1 | &'a {b: number}",
		},
		"ClassPatterns": {
			src: `class A { x: number }
class B { y: string }
fn f(p: &mut A | &mut B | undefined) { return match p { A {x} => x, B {y} => y, _ => 0 } }`,
			want: "fn (p: &mut A | &mut B | undefined) -> number | string",
		},
		"UnionWithoutUndefined": {
			src:  "fn f(p: &({x: number} | {y: number})) { return match p { q => q } }",
			want: "fn <'a>(p: &'a ({x: number} | {y: number})) -> &'a ({x: number} | {y: number})",
		},
		"MutCatchAll": {
			src:  "fn f(p: &mut {x: number} | null | undefined) { return match p { null => 1, q => q } }",
			want: "fn <'a>(p: &'a mut {x: number} | null | undefined) -> 1 | &'a mut {x: number} | undefined",
		},
		// The `undefined` a catch-all may still bind stays outside the borrow.
		"CatchAll": {
			src:  "fn f(p: &{x: number} | null | undefined) { return match p { null => 1, q => q } }",
			want: "fn <'a>(p: &'a {x: number} | null | undefined) -> 1 | &'a {x: number} | undefined",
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

// TestArrayElementBorrowConflict asserts that a borrow of a value that may be absent, an array
// element or an optional field, conflicts with a later use of its owner while the borrow is live.
func TestArrayElementBorrowConflict(t *testing.T) {
	const decls = `declare fn keep(p: &'static {x: number} | undefined) -> undefined
fn id<'a>(p: &'a {x: number} | undefined) -> &'a {x: number} | undefined { return p }
`
	cases := map[string]struct {
		src  string
		want []string
	}{
		"KeptDirectly": {
			src:  "fn f() { val mut xs: Array<{x: number}> = [{x: 1}]\n\tkeep(&xs[0])\n\tif val q = &mut xs[0] { q.x = 5 }\n}",
			want: []string{"5:13-5:23: cannot borrow 'xs[0]' as mutable while it is borrowed as immutable"},
		},
		"KeptThroughACall": {
			src:  "fn f() { val mut xs: Array<{x: number}> = [{x: 1}]\n\tkeep(id(&xs[0]))\n\tif val q = &mut xs[0] { q.x = 5 }\n}",
			want: []string{"5:13-5:23: cannot borrow 'xs[0]' as mutable while it is borrowed as immutable"},
		},
		"TupleThroughACall": {
			src:  "fn f() { val mut xs: [{x: number}] = [{x: 1}]\n\tkeep(id(&xs[0]))\n\tval q = &mut xs[0]\n\tq.x = 5\n}",
			want: []string{"5:10-5:20: cannot borrow 'xs[0]' as mutable while it is borrowed as immutable"},
		},
		"MovedWhileKept": {
			src:  "fn f() { val mut xs: Array<{x: number}> = [{x: 1}]\n\tkeep(id(&xs[0]))\n\tval mut ys = xs\n}",
			want: []string{"5:15-5:17: cannot move 'xs' while it is borrowed"},
		},
		// A borrow of an optional field is a union with `undefined` too.
		"OptionalFieldThroughACall": {src: "fn f() { val mut o: {p?: {x: number}} = {p: {x: 1}}\n\tkeep(id(&o.p))\n\tval mut moved = o\n}", want: []string{"5:18-5:19: cannot move 'o' while it is borrowed"}},
		"NotKept":                   {src: "fn f() { val mut xs: Array<{x: number}> = [{x: 1}]\n\tid(&xs[0])\n\tif val q = &mut xs[0] { q.x = 5 }\n}"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, decls+tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}
