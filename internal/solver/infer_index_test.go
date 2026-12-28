package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// indexCase is one row of the index, computed-key, and assignment tables below. `want`
// maps a top-level binding to its rendered type, and wantErrs lists every diagnostic
// with its span, in report order.
type indexCase struct {
	name     string
	src      string
	want     map[string]string
	wantErrs []string
	// locals are the types of closures the source binds inside a function body, which keep
	// their inferred return types.
	locals map[string]string
}

func runIndexCases(t *testing.T, tests []indexCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.wantErrs, messagesWithSpan(t, errs))
			for name, want := range tt.want {
				require.Equal(t, want, values[name], name)
			}
			for name, want := range tt.locals {
				got, _ := inferLocal(t, tt.src, name)
				require.Equal(t, want, got, name)
			}
		})
	}
}

// TestInferIndexRead covers `recv[k]` in value position. An array yields its element
// type or `undefined`, a tuple yields the element at a literal position, and an index signature yields
// its value for a key the object does not name. A key whose type is one string literal
// reads that property the way dot access does.
func TestInferIndexRead(t *testing.T) {
	runIndexCases(t, []indexCase{
		{
			name: "ArrayAtALiteral",
			src:  "declare val a: Array<number>\nval first = a[0]",
			want: map[string]string{"first": "number | undefined"},
		},
		{
			name: "ArrayAtANumber",
			src: `
				fn main() -> undefined {
					val f = fn (a: Array<string>, i: number) { return a[i] }
				}
			`,
			locals: map[string]string{"f": "fn (a: Array<string>, i: number) -> string | undefined"},
		},
		{
			name: "BorrowedArray",
			src: `
				fn main() -> undefined {
					val f = fn (a: &Array<string>) { return a[0] }
				}
			`,
			locals: map[string]string{"f": "fn (a: &Array<string>) -> string | undefined"},
		},
		{
			name: "TupleAtALiteral",
			src:  "declare val t: [number, string]\nval x = t[0]\nval y = t[1]",
			want: map[string]string{"x": "number", "y": "string"},
		},
		{
			name:     "TupleOutOfRange",
			src:      "declare val t: [number, string]\nval z = t[2]",
			wantErrs: []string{"2:9-2:13: index 2 is out of range for tuple [number, string]"},
		},
		{
			name: "IndexSignature",
			src: `
				declare val d: {[K: string]?: number}
				fn main() -> undefined {
					val f = fn (k: string) { return d[k] }
				}
			`,
			locals: map[string]string{"f": "fn (k: string) -> number | undefined"},
		},
		{
			name: "IndexSignatureBesideANamedProperty",
			src:  "declare val d: {a: string, [K: string]?: number}\nval a = d[\"a\"]\nval b = d[\"b\"]",
			want: map[string]string{"a": "string", "b": "number | undefined"},
		},
		{
			name: "KeyTypedByOneStringLiteral",
			src:  "val k = \"a\"\nval o = {a: 5}\nval r = o[k]",
			want: map[string]string{"r": "5"},
		},
		{
			// `k` holds "a" only until `g` reassigns it, so the key reads as `string` rather
			// than naming `a`.
			name:     "KeyFromAVarInitializedThroughABinding",
			src:      "val x = \"a\"\nvar k = x\nval o = {a: 5, b: true}\nval r = o[k]\nfn g() -> undefined { k = \"b\" }",
			wantErrs: []string{"4:9-4:13: object {a: 5, b: true} has no index signature to read a key of type string"},
		},
		{
			name:     "NoIndexSignature",
			src:      "declare val o: {a: number}\nfn f(k: string) { return o[k] }",
			wantErrs: []string{"2:26-2:30: object {a: number} has no index signature to read a key of type string"},
		},
		{
			// A receiver inferred from its uses has no lower bound to read an element
			// type off.
			name:     "ReceiverInferredFromUse",
			src:      "fn f(o) { return o[0] }",
			wantErrs: []string{"1:18-1:22: Unsupported: IndexExpr"},
		},
		{
			// A caller may pass any key, so the default does not decide which property the
			// read names.
			name:     "KeyIsAParameterWithADefault",
			src:      "val o = {a: 5, b: \"x\"}\nfn f(k = \"a\") { return o[k] }",
			wantErrs: []string{"2:24-2:28: Unsupported: IndexExpr"},
		},
		{
			name:     "KeyIsADestructuredParameterWithADefault",
			src:      "val o = {a: 5, b: \"x\"}\nfn f({k = \"a\"}) { return o[k] }",
			wantErrs: []string{"2:26-2:30: Unsupported: IndexExpr"},
		},
		{
			name:     "KeyIsADestructuredLocalWithADefault",
			src:      "val o = {a: 5, b: \"x\"}\nfn f(p) { val {k = \"a\"} = p\n return o[k] }",
			wantErrs: []string{"3:9-3:13: Unsupported: IndexExpr"},
		},
		{
			name: "NumberLiteralKeyOnAnObject",
			src:  "val o = {[1]: \"one\"}\nval r = o[1]",
			want: map[string]string{"r": `"one"`},
		},
		{
			name: "TypeParamByAKeyofKey",
			src:  "fn pick<T, K: keyof T>(item: T, key: K) { return item[key] }",
			want: map[string]string{"pick": "fn <T, K: keyof T>(item: T, key: K) -> T[K]"},
		},
		{
			name: "BoundedTypeParamByAKeyofKey",
			src:  "fn pick<T: {a: number}, K: keyof T>(item: T, key: K) { return item[key] }",
			want: map[string]string{"pick": "fn <T: {a: number}, K: keyof T>(item: T, key: K) -> T[K]"},
		},
		{
			// `string` is not within `keyof T`, so the read names no key T is known to have.
			name:     "TypeParamByAStringKey",
			src:      "fn f<T>(item: T, key: string) { return item[key] }",
			wantErrs: []string{"1:40-1:49: Unsupported: IndexExpr"},
		},
		{
			name:     "TypeParamByAnUnboundedTypeParamKey",
			src:      "fn f<T, K>(item: T, key: K) { return item[key] }",
			wantErrs: []string{"1:38-1:47: Unsupported: IndexExpr"},
		},
	})
}

// TestKeyofIndexedCall covers calls of a callee whose return type indexes one type
// parameter by another bounded by its `keyof`. The call checks the key against the
// argument's keys and reduces the return type over the argument types.
func TestKeyofIndexedCall(t *testing.T) {
	const pick = "declare fn pick<T, K: keyof T>(item: T, key: K) -> T[K]\n"
	runIndexCases(t, []indexCase{
		{
			name: "LiteralKey",
			src:  pick + `val r = pick({name: "a", id: 1}, "name")`,
			want: map[string]string{"r": `"a"`},
		},
		{
			name: "KeyBeforeItem",
			src:  "declare fn pick<T, K: keyof T>(key: K, item: T) -> T[K]\n" + `val r = pick("name", {name: "a", id: 1})`,
			want: map[string]string{"r": `"a"`},
		},
		{
			name: "UnionKey",
			src:  pick + "declare val k: \"name\" | \"id\"\n" + `val r = pick({name: "a", id: 1}, k)`,
			want: map[string]string{"r": `"a" | 1`},
		},
		{
			name: "AnnotatedArgument",
			src:  "fn g(o: {a: number}) { return pick(o, \"a\") }\n" + pick,
			want: map[string]string{"g": "fn (o: {a: number}) -> number"},
		},
		{
			name:     "ResultChecksAgainstAnAnnotation",
			src:      pick + `val r: number = pick({name: "a", id: 1}, "name")`,
			wantErrs: []string{`2:29-2:32: cannot constrain "a" <: number`},
		},
		{
			// `keyof {a: number} <: keyof T0` holds for `T0 = {a: "x"}` although
			// `{a: "x"}` is not a subtype of `{a: number}`. The key set reduces to `"a"`, so
			// the call asks only that the argument has an `a`.
			name: "KeyofAnUnrelatedObject",
			src:  pick + "declare val k: keyof {a: number}\n" + `val r = pick({a: "x"}, k)`,
			want: map[string]string{"r": `"x"`},
		},
		{
			name:     "KeyNotOnTheArgument",
			src:      pick + `val r = pick({name: "a", id: 1}, "nope")`,
			wantErrs: []string{"2:14-2:32: object is missing property: nope"},
		},
		{
			// The caller's own `J: keyof U` key reaches the callee's `keyof T`, so the call
			// stays the access `U[J]`.
			name: "TypeParamArguments",
			src:  "fn g<U, J: keyof U>(u: U, j: J) { return pick(u, j) }\n" + pick,
			want: map[string]string{"g": "fn <U, J: keyof U>(u: U, j: J) -> U[J]"},
		},
	})
}

// TestInferComputedKey covers a computed key `{[k]: v}` in an object literal. A key
// typed by one string or number literal names a property, and any other legal key adds
// to the literal's index signature.
func TestInferComputedKey(t *testing.T) {
	runIndexCases(t, []indexCase{
		{
			name: "StringLiteralKeyNamesAProperty",
			src:  "val k = \"x\"\nval o = {a: true, [k]: 5}\nval r = o[k]",
			want: map[string]string{"o": "{a: true, x: 5}", "r": "5"},
		},
		{
			// `k` holds "a" only until `g` reassigns it, so the key adds an index signature
			// rather than naming `a`.
			name: "KeyFromAVarInitializedThroughABinding",
			src:  "val x = \"a\"\nvar k = x\nval o = {[k]: 5}\nfn g() -> undefined { k = \"b\" }",
			want: map[string]string{"o": "{[K: string]?: 5}"},
		},
		{
			name: "NumberLiteralKeyNamesAProperty",
			src:  "val o = {[1]: \"one\"}",
			want: map[string]string{"o": `{"1": "one"}`},
		},
		{
			name: "StringKeyAddsAnIndexSignature",
			src:  "val k: string = \"x\"\nval o = {[k]: 5}\nval r = o[k]\nval s = o.other",
			want: map[string]string{
				"o": "{[K: string]?: 5}",
				"r": "5 | undefined",
				"s": "5 | undefined",
			},
		},
		{
			// JavaScript converts a number key to a string, so the two keys can name the same
			// property. With `s = "1"` and `n = 1`, the object is `{"1": "x"}` and `o[s]`
			// reads `"x"`. Separate signatures `{[K: string]?: 5, [K: number]?: "x"}` would
			// claim `5` there, so both keys share one signature whose value joins theirs.
			name: "SeveralKeysShareOneSignature",
			src:  "declare val s: string\ndeclare val n: number\nval o = {[s]: 5, [n]: \"x\"}",
			want: map[string]string{"o": `{[K: string | number]?: 5 | "x"}`},
		},
		{
			name: "UniqueSymbolKeyNamesAProperty",
			src:  "declare val sym: unique symbol\nval o = {[sym]: 1}\nval r = o[sym]",
			want: map[string]string{"o": "{[sym]: 1}", "r": "1"},
		},
		{
			name:     "KeyThatCannotKeyAProperty",
			src:      "val o = {[true]: 5}",
			want:     map[string]string{"o": "{}"},
			wantErrs: []string{"1:11-1:15: Invalid object key: true"},
		},
		{
			name: "ParameterKey",
			src:  "fn f(k: string) -> {[K: string]?: 1} { return {[k]: 1} }",
			want: map[string]string{"f": "fn (k: string) -> {[K: string]?: 1}"},
		},
		{
			// The key may replace the property written before it, so the property holds
			// either value.
			name: "KeyAfterAPropertyItMayReplace",
			src:  "fn f(s: string) -> \"x\" | 1 { val o = {a: \"x\", [s]: 1}\n return o.a }",
			want: map[string]string{"f": `fn (s: string) -> "x" | 1`},
		},
		{
			// A property written after the key replaces whatever the key stored there.
			name: "PropertyAfterAKey",
			src:  "fn f(s: string) -> \"x\" { val o = {[s]: 1, a: \"x\"}\n return o.a }",
			want: map[string]string{"f": `fn (s: string) -> "x"`},
		},
		{
			// A `number` key reaches only a property whose name spells a number.
			name: "NumberKeyAfterProperties",
			src:  "fn f(n: number) -> {a: \"x\", \"1\": true | 2, [K: number]?: 2} { return {a: \"x\", 1: true, [n]: 2} }",
			want: map[string]string{"f": `fn (n: number) -> {a: "x", "1": true | 2, [K: number]?: 2}`},
		},
		{
			// A parameter's default is one value it may hold, not the only one, so the key
			// names no single property.
			name:     "UnannotatedParameterWithADefault",
			src:      "fn f(k = \"a\") { return {[k]: 1} }",
			wantErrs: []string{"1:26-1:27: Unsupported: ComputedKey"},
		},
	})
}

// TestInferClassComputedKey covers a class member keyed by `[k]` where k's type is one
// string or number literal. The member takes that name, so it is read back through
// `obj[k]` and initialized through `self[k]`.
func TestInferClassComputedKey(t *testing.T) {
	runIndexCases(t, []indexCase{
		{
			name: "FieldAndMethod",
			src: `val bar = "bar"
val baz = "baz"
class Foo {
    [bar]: number,
    [baz](&self) { return self[bar] },
    constructor(&mut self, v: number) { self[bar] = v }
}
val foo = Foo(5)
val fooBar = foo[bar]
val fooBaz = foo[baz]()`,
			want: map[string]string{"fooBar": "number", "fooBaz": "number"},
		},
		{
			name: "FieldLeftUninitialized",
			src: `val bar = "bar"
class Foo {
    [bar]: number,
    constructor(&mut self) {}
}`,
			wantErrs: []string{"4:28-4:30: Field 'bar' is not initialized on every path through the constructor."},
		},
		{
			name: "FieldReadBeforeItIsInitialized",
			src: `val bar = "bar"
class Foo {
    [bar]: number,
    constructor(&mut self) { self[bar] = self[bar] }
}`,
			wantErrs: []string{"4:42-4:51: Field 'self.bar' is read before it has been initialized."},
		},
		{
			name: "NumberLiteralKey",
			src: `val k = 0
class Foo {
    [k]: number,
    constructor(&mut self, v: number) { self[k] = v }
}
val foo = Foo(5)
val r = foo[k]`,
			want: map[string]string{"r": "number"},
		},
		{
			name:     "KeyOfAWideType",
			src:      "declare val k: string\nclass Foo { [k]: number }",
			wantErrs: []string{"2:14-2:15: Unsupported: ComputedKey"},
		},
	})
}

// uniqueSymbolDecls declares the two unique symbols TestInferUniqueSymbolKey keys
// members off. Every case below references `sym`. A key off either one renders as the
// name of its declaration, `[sym]` or `[other]`.
const uniqueSymbolDecls = "declare val sym: unique symbol\ndeclare val other: unique symbol\n"

// TestInferUniqueSymbolKey covers a member keyed off a declared `unique symbol`. The
// key names one member, so it is checked the way a string-literal key naming a property
// is: a read or write at `sym` reaches that member, a read at another unique symbol
// does not, and a `symbol` key reaches it only through an index signature over
// `symbol`. The cases cover object literals, reads, writes, and class members.
func TestInferUniqueSymbolKey(t *testing.T) {
	tests := []indexCase{
		{
			name: "ReadAtTheSameSymbol",
			src:  "val o = {a: \"x\", [sym]: 1}\nval r = o[sym]",
			want: map[string]string{"o": `{a: "x", [sym]: 1}`, "r": "1"},
		},
		{
			name:     "ReadAtADifferentSymbol",
			src:      "val o = {[sym]: 1}\nval r = o[other]",
			wantErrs: []string{"4:11-4:16: object is missing property: [other]"},
		},
		{
			name:     "ReadAtSymbolWithNoIndexSignature",
			src:      "val o = {[sym]: 1}\nfn f(s: symbol) { return o[s] }",
			wantErrs: []string{"4:26-4:30: object {[sym]: 1} has no index signature to read a key of type symbol"},
		},
		{
			// `s` may be `sym`, so the value written under `s` may replace the one under
			// `sym`.
			name: "SymbolKeyAfterIt",
			src:  "fn f(s: symbol) { val o = {[sym]: 1, [s]: \"x\"}\n return o }",
			want: map[string]string{"f": `fn (s: symbol) -> {[sym]: 1 | "x", [K: symbol]?: "x"}`},
		},
		{
			// A string never equals a symbol, so a `string` key cannot replace it.
			name: "StringKeyAfterIt",
			src:  "fn f(k: string) { val o = {[sym]: 1, [k]: \"x\"}\n return o[sym] }",
			want: map[string]string{"f": "fn (k: string) -> 1"},
		},
		{
			name: "SymbolIndexSignatureCoversIt",
			src:  "declare val o: {a: string, [K: symbol]?: number}\nval r = o[sym]",
			want: map[string]string{"r": "number | undefined"},
		},
		{
			// `keyof typeof o` holds `sym` itself rather than a string, so `o[k]` reads
			// both members.
			name: "KeyofIncludesIt",
			src:  "val o = {[sym]: 1, a: \"x\"}\ndeclare val k: keyof typeof o\nval r = o[k]",
			want: map[string]string{"r": `1 | "x"`},
		},
		{
			// The string spelling the symbol's internal member name is a different key.
			name:     "ReadAtAStringSpellingItsInternalName",
			src:      "val o = {[sym]: 1}\nval r = o[\"@@#0:sym\"]",
			wantErrs: []string{`4:9-4:22: object {[sym]: 1} has no index signature to read a key of type "@@#0:sym"`},
		},
		{
			// `Symbol.iterator` is a unique symbol the prelude declares, so a key typed by it
			// names the member the written key `[Symbol.iterator]` names.
			name: "WellKnownSymbolThroughABinding",
			src:  "val it = Symbol.iterator\nval o = {[it]: 1}\nval r = o[Symbol.iterator]\nval p = {[Symbol.iterator]: \"x\"}\nval q = p[it]",
			want: map[string]string{"o": "{[Symbol.iterator]: 1}", "r": "1", "q": `"x"`},
		},
		{
			name: "ClassField",
			src:  "class C { [sym]: number }\nfn go(c: &mut C) { c[sym] = 5 }\nval r = C(1)[sym]",
			want: map[string]string{
				"C":  "{new (_field1: number) -> C}",
				"go": "fn (c: &mut C) -> undefined",
				"r":  "number",
			},
		},
		{
			name: "ClassMethodAndGetter",
			src: `class C {
    [sym](&self) -> string { return "a" },
    get [other](&self) -> number { return 1 },
}
val m = C()[sym]()
val g = C()[other]`,
			want: map[string]string{"m": "string", "g": "number"},
		},
		{
			name:     "WriteOfTheWrongType",
			src:      "class C { [sym]: number }\nfn go(c: &mut C) { c[sym] = \"x\" }",
			wantErrs: []string{`4:29-4:32: cannot constrain "x" <: number`},
		},
		{
			name:     "WriteAtADifferentSymbol",
			src:      "class C { [sym]: number }\nfn go(c: &mut C) { c[other] = 5 }",
			wantErrs: []string{"4:20-4:32: object is missing property: [other]"},
		},
		{
			name:     "WriteAtSymbolWithNoIndexSignature",
			src:      "class C { [sym]: number }\nval go = fn (c: &mut C, s: symbol) -> undefined { c[s] = 5 }",
			wantErrs: []string{"4:51-4:55: object {[sym]: number, ...} has no index signature to read a key of type symbol"},
		},
		{
			name:     "WriteThroughAnImmutableReceiver",
			src:      "class C { [sym]: number }\nfn go(c: &C) { c[sym] = 5 }",
			wantErrs: []string{"4:10-4:12: cannot constrain immutable C <: mutable object"},
		},
		{
			name:     "FieldWithAnInitializer",
			src:      "class C { [sym]: number = 5 }",
			wantErrs: []string{"3:11-3:28: Field '[sym]' cannot have a `= expr` initializer; only static fields may use this form. Initialize instance fields in the constructor body."},
		},
		{
			name: "OverrideOfAnIncompatibleType",
			src: `class A { [sym]: number }
class B extends A {
    [sym]: string,
    constructor(&mut self) { super(1)
        self[sym] = "x" },
}`,
			wantErrs: []string{"5:5-5:18: class `B` redeclares inherited member `[sym]` with type `string`, which is not compatible with `number` declared by `A`"},
		},
		{
			name:     "FieldLeftUninitialized",
			src:      "class C { [sym]: number, constructor(&mut self) {} }",
			wantErrs: []string{"3:49-3:51: Field '[sym]' is not initialized on every path through the constructor."},
		},
		{
			name:     "FieldReadBeforeItIsInitialized",
			src:      "class C { [sym]: number, constructor(&mut self) { self[sym] = self[sym] } }",
			wantErrs: []string{"3:63-3:72: Field 'self[sym]' is read before it has been initialized."},
		},
	}
	for i := range tests {
		tests[i].src = uniqueSymbolDecls + tests[i].src
	}
	runIndexCases(t, tests)
}

// TestInferAssignToMemberOrIndex covers `o.x = v` and `a[i] = v`. Both need a mutable
// receiver and a slot that is not `readonly`, and the stored value has to fit the slot.
func TestInferAssignToMemberOrIndex(t *testing.T) {
	runIndexCases(t, []indexCase{
		{
			name: "MemberOnAMutableReceiver",
			src:  "val f = fn (o: &mut {x: number}) -> undefined { o.x = 5 }",
			want: map[string]string{"f": "fn (o: &mut {x: number}) -> undefined"},
		},
		{
			name:     "MemberOnAnImmutableReceiver",
			src:      "val f = fn (o: &{x: number}) -> undefined { o.x = 5 }",
			wantErrs: []string{"1:16-1:28: cannot constrain immutable object <: mutable object"},
		},
		{
			name: "ArrayElementOnAMutableReceiver",
			src:  "val f = fn (a: &mut Array<number>) -> undefined { a[0] = 5 }",
			want: map[string]string{"f": "fn (a: &mut Array<number>) -> undefined"},
		},
		{
			name:     "ArrayElementOnAnImmutableReceiver",
			src:      "val f = fn (a: &Array<number>) -> undefined { a[0] = 5 }",
			wantErrs: []string{"1:16-1:30: cannot constrain immutable Array<number> <: mutable Array<number>"},
		},
		{
			name:     "ArrayElementOfTheWrongType",
			src:      "val f = fn (a: &mut Array<number>) -> undefined { a[0] = \"x\" }",
			wantErrs: []string{`1:58-1:61: cannot constrain "x" <: number`},
		},
		{
			name: "AssignmentEvaluatesToTheStoredValue",
			src:  "val f = fn (a: &mut Array<number>, i: number) -> number { val r = (a[i] = 3)\n return r }",
			want: map[string]string{"f": "fn (a: &mut Array<number>, i: number) -> number"},
		},
		{
			name: "TupleElementAtALiteral",
			src:  "val f = fn (t: &mut [number, string]) -> undefined { t[1] = \"x\"\n t[0] = 1 }",
			want: map[string]string{"f": "fn (t: &mut [number, string]) -> undefined"},
		},
		{
			name:     "TupleElementOutOfRange",
			src:      "val f = fn (t: &mut [number, string]) -> undefined { t[2] = \"x\" }",
			wantErrs: []string{"1:54-1:58: index 2 is out of range for tuple [number, string]"},
		},
		{
			// A `number` key may land on either position, so the value has to fit both.
			name:     "TupleElementAtANumber",
			src:      "val f = fn (t: &mut [number, string], i: number) -> undefined { t[i] = 1 }",
			wantErrs: []string{"1:72-1:73: cannot constrain 1 <: string"},
		},
		{
			name: "IndexSignatureSlot",
			src:  "val f = fn (d: &mut {[K: string]?: number}, k: string) -> undefined { d[k] = 1 }",
			want: map[string]string{"f": "fn (d: &mut {[K: string]?: number}, k: string) -> undefined"},
		},
		{
			name:     "IndexSignatureSlotOfTheWrongType",
			src:      "val f = fn (d: &mut {[K: string]?: number}, k: string) -> undefined { d[k] = \"s\" }",
			wantErrs: []string{`1:78-1:81: cannot constrain "s" <: number`},
		},
		{
			// A `string` key may name `a` as well as a key the signature covers.
			name:     "IndexSignatureKeyThatMayNameAProperty",
			src:      "val f = fn (o: &mut {[K: string]?: number, a: string}, k: string) -> undefined { o[k] = 1 }",
			wantErrs: []string{"1:89-1:90: cannot constrain 1 <: string"},
		},
		{
			name:     "ReadonlyIndexSignature",
			src:      "val f = fn (d: &mut {readonly [K: string]?: number}, k: string) -> undefined { d[k] = 1 }",
			wantErrs: []string{"1:80-1:84: cannot assign to '[string]' because it is a readonly property"},
		},
		{
			name: "KeyTypedByOneStringLiteralWritesTheField",
			src:  "val k = \"x\"\nval f = fn (o: &mut {x: number}) -> undefined { o[k] = 1 }",
			want: map[string]string{"f": "fn (o: &mut {x: number}) -> undefined"},
		},
		{
			name:     "KeyTypedByOneStringLiteralOnAnImmutableReceiver",
			src:      "val k = \"x\"\nval f = fn (o: &{x: number}) -> undefined { o[k] = 1 }",
			wantErrs: []string{"2:16-2:28: cannot constrain immutable object <: mutable object"},
		},
		{
			name:     "ReadonlyFieldThroughABracket",
			src:      "val f = fn (o: &mut {readonly x: number}) -> undefined { o[\"x\"] = 1 }",
			wantErrs: []string{"1:58-1:64: cannot assign to 'x' because it is a readonly property"},
		},
		{
			name:     "ReceiverInferredFromUse",
			src:      "fn f(o) { o[0] = 1 }",
			wantErrs: []string{"1:11-1:15: Unsupported: assignment to a member or index"},
		},
	})
}

// TestInferParamDefault covers a parameter written `x = value`. The default makes the
// parameter optional and has to fit the parameter's type.
func TestInferParamDefault(t *testing.T) {
	runIndexCases(t, []indexCase{
		{
			name: "AnnotatedParameter",
			src:  "val g = fn (v: number = 4) -> number { return v }\nval r = g()",
			want: map[string]string{"g": "fn (v?: number) -> number", "r": "number"},
		},
		{
			// The caller may pass any value, and the body sees either that value or the default.
			name: "UnannotatedParameter",
			src:  "fn g(v = 4) { return v }",
			want: map[string]string{"g": "fn <T0>(v?: T0) -> T0 | 4"},
		},
		{
			name:     "DefaultOfTheWrongType",
			src:      "val g = fn (v: number = \"x\") -> number { return v }",
			wantErrs: []string{`1:25-1:28: cannot constrain "x" <: number`},
		},
		{
			name: "DefaultReadsAnEarlierParameter",
			src:  "val g = fn (a: number, b: number = a) -> number { return b }",
			want: map[string]string{"g": "fn (a: number, b?: number) -> number"},
		},
		{
			name:     "DefaultDoesNotSeeALaterParameter",
			src:      "val g = fn (a: number, b: number = c, c: number = 1) -> number { return b }",
			wantErrs: []string{"1:36-1:37: Unknown identifier: c"},
		},
		{
			// The default runs when `g` is called, so its raise is one of `g`'s.
			name: "DefaultRaisesThroughTheFunction",
			src:  "declare fn boom() -> number throws string\nfn g(v: number = boom()) -> number throws string { return v }",
			want: map[string]string{"g": "fn (v?: number) -> number throws string"},
		},
		{
			name:     "DefaultRaisesFromAFunctionThatDeclaresNone",
			src:      "declare fn boom() -> number throws string\nfn g(v: number = boom()) -> number { return v }",
			wantErrs: []string{"2:18-2:24: `g` can throw `string`, but it doesn't declare it; add `throws string` to `g`'s signature"},
		},
	})
}
