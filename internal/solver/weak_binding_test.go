package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// TestWeakModuleBinding covers a module-level binding whose initializer is not a syntactic
// value. Such a binding does not generalize, so every function that uses it constrains the
// same variables. Its type settles once the module is inferred, with the literals in each
// slot the binding can write widened.
func TestWeakModuleBinding(t *testing.T) {
	tests := []struct {
		name string
		src  string
		// values maps a top-level binding to its rendered type. Bindings the map leaves
		// out are not checked.
		values map[string]string
		// want lists every diagnostic the program reports, each with its span.
		want []string
	}{
		{
			name: "WritesFromTwoFunctionsReachOneMap",
			src: `import "std:map"
val mut seen = map.Map()
fn a() -> undefined { seen.set("k", 1) }
fn b() -> undefined { seen.set("j", "s") }
`,
			values: map[string]string{"seen": "Map<string, number | string>"},
		},
		{
			name: "AReadSeesTheWritesOfALaterFunction",
			src: `import "std:map"
val mut seen = map.Map()
fn get() -> number | undefined { return seen.get("k") }
fn put() -> undefined { seen.set("k", 1) }
`,
			values: map[string]string{
				"seen": "Map<string, number>",
				"get":  "fn () -> number | undefined",
			},
		},
		{
			// A read sees the widened value type, so it cannot claim the literal a write
			// stored.
			name: "AReadCannotNarrowAWidenedSlot",
			src: `import "std:map"
val mut seen = map.Map()
fn put() -> undefined { seen.set("k", 1) }
fn get() -> number | undefined { return seen.get("k") }
fn read() -> undefined {
	val one: 1 | undefined = seen.get("k")
}
`,
			values: map[string]string{
				"seen": "Map<string, number>",
				"get":  "fn () -> number | undefined",
			},
			want: []string{
				"6:27-6:40: cannot constrain number <: 1 | undefined",
			},
		},
		{
			// The module checks `one` before `put`, so the read's annotation is already a
			// bound on the map's value type when the write reaches it, and the write is the
			// site of the error.
			name: "AWriteCannotWidenPastAnEarlierRead",
			src: `import "std:map"
val mut seen = map.Map()
fn put() -> undefined { seen.set("k", 1) }
val one: 1 | undefined = seen.get("k")
`,
			want: []string{
				"3:39-3:40: cannot constrain number <: 1 | undefined",
			},
		},
		{
			// The `5` the initializer stored in `b` widens before any function reads it. `c`
			// cannot write its box, so a read keeps the literal.
			name: "AReadOfAnInitializerLiteralSeesTheWidenedSlot",
			src: `
class Box<T> { value: T }
val mut b = Box(5)
val c = Box(5)
fn f() -> undefined {
	val n: 5 = b.value
	val m: 5 = c.value
}
`,
			values: map[string]string{"b": "Box<number>", "c": "Box<5>"},
			want: []string{
				"6:13-6:20: cannot constrain number <: 5",
			},
		},
		{
			// A body-level binding widens the same way, so the read later in the body sees
			// `number`.
			name: "AReadOfALocalContainerSeesTheWidenedSlot",
			src: `import "std:map"
fn f() -> undefined {
	val mut m = map.Map()
	m.set("k", 1)
	val one: 1 | undefined = m.get("k")
}
`,
			want: []string{
				"5:27-5:37: cannot constrain number <: 1 | undefined",
			},
		},
		{
			// put's parameter flows into the map's value type, so the checker asks for a
			// written type on `seen`, and put's calls do not decide it. With `put(1)`, the
			// map's element stays `never` and put's parameter keeps the literal it was called
			// with. The `number` annotation on `n`
			// makes x a value type, so storing `[x]` copies x and the return can read it.
			name: "AStoredParameterLeavesTheMapUndecided",
			src: `import "std:map"
val mut seen = map.Map()
fn put(x) {
	val n: number = x
	seen.set("k", [x])
	return x
}
val one = put(1)
`,
			values: map[string]string{
				"seen": "Map<string, [never]>",
				"one":  "1",
			},
			want: []string{
				"5:2-5:6: a parameter of 'put' flows into 'seen', whose type is not known yet. Write the type of 'seen', as in `val mut seen: Map<string, [number]> = map.Map()`.",
			},
		},
		{
			// Without the annotation, x's type is a variable that may stand for an object, so
			// storing `[x]` moves x and the return reads a moved value.
			name: "AStoredParameterOfUnknownTypeMoves",
			src: `import "std:map"
val mut seen = map.Map()
fn put(x) {
	seen.set("k", [x])
	return x
}
val one = put(1)
`,
			want: []string{
				"4:2-4:6: a parameter of 'put' flows into 'seen', whose type is not known yet. Write the type of 'seen', as in `val mut seen: Map<string, [number]> = map.Map()`.",
				"5:9-5:10: use of moved value 'x'",
			},
		},
		{
			// f's result holds `{next: f()}`, so the variable for it reaches itself through
			// the field. Storing it in the map widens that variable as a slot, and the
			// widened copy is one knot that holds itself.
			name: "ARecursiveValueStoredInAMapStaysOneKnot",
			src: `import "std:map"
fn f() { return {next: f()} }
val mut seen = map.Map()
fn put() { seen.set("k", f()) }
`,
			values: map[string]string{"seen": "Map<string, {next: μX0.{next: X0}}>"},
			want: []string{
				"2:4-2:5: `f` has type `fn () -> {next: μX0.{next: X0}}`, and no finite value inhabits its return type, so a call to it never returns; give the recursion a base case, make the recursive property optional, or defer the recursive call behind a function or a Promise",
			},
		},
		{
			// `b` is not `mut`, so it keeps the literal its sibling's `mut` widens.
			name: "ADestructuredLeafWidensOnlyWhenItIsMutable",
			src: `
declare fn id<T>(x: T) -> T
val {mut a, b} = id({a: {x: 1}, b: {x: 2}})
`,
			values: map[string]string{"a": "{x: number}", "b": "{x: 2}"},
		},
		{
			name: "AnOwnedValueAndABorrowInOneMap",
			src: `import "std:map"
val mut seen = map.Map()
val x: {a: number} = {a: 1}
fn a() -> undefined { seen.set("k", &x) }
fn b() -> undefined { seen.set("k", {a: 2}) }
`,
			want: []string{
				"2:5-2:13: a union or intersection mixes owned and borrowed members. Make ownership uniform first. Clone the borrowed member to own it, or borrow the owned member.",
			},
		},
		{
			// remember's parameter flows into the map's value type, so the checker asks for a
			// written type on `seen`. The map's value type settles at `never` and the
			// parameter at `unknown`.
			name: "AStoreOfAParameterNothingCalls",
			src: `import "std:map"
val mut seen = map.Map()
fn remember(value) { seen.set("last", value) }
`,
			values: map[string]string{
				"seen":     "Map<string, never>",
				"remember": "fn (value: unknown) -> undefined",
			},
			want: []string{
				"3:22-3:26: a parameter of 'remember' flows into 'seen', whose type is not known yet. Write the type of 'seen', as in `val mut seen: Map<string, number> = map.Map()`.",
			},
		},
		{
			// #2305 warns on the `mut` of seen, since nothing writes it.
			name: "AMutableContainerNothingWrites",
			src: `import "std:map"
val mut seen = map.Map()
`,
			values: map[string]string{"seen": "Map<never, never>"},
		},
		{
			name: "AnImmutableContainerNothingCanWrite",
			src: `import "std:map"
val seen = map.Map()
`,
			values: map[string]string{"seen": "Map<never, never>"},
		},
		{
			// No use decides the map's types, and an importer sees them as `never`. #2354
			// decides whether this reports an error or a warning asking for an annotation.
			name: "AnExportedContainer",
			src: `import "std:map"
export val seen = map.Map()
`,
			values: map[string]string{"seen": "Map<never, never>"},
		},
		{
			name: "AnExportedMutableContainerItsFunctionsWrite",
			src: `import "std:map"
export val mut seen = map.Map()
fn a() -> undefined { seen.set("k", 1) }
`,
			values: map[string]string{"seen": "Map<string, number>"},
		},
		{
			// #2305 warns on the `mut` of b, since nothing in the module writes it, unless it
			// exempts an exported binding an importer can write.
			name: "AnExportedMutableClassInstance",
			src: `
class Box<T> { value: T }
export val mut b = Box(5)
`,
			values: map[string]string{"b": "Box<number>"},
		},
		{
			// An immutable binding keeps its literals, so `five` is `5` the way
			// `val five = 5` is.
			name: "AnExportedValueACallDecides",
			src: `
fn id(x) { return x }
export val five = id(5)
`,
			values: map[string]string{"five": "5"},
		},
		{
			name: "AnAnnotatedContainer",
			src: `import "std:map"
val seen: map.Map<string, number> = map.Map()
`,
			values: map[string]string{"seen": "Map<string, number>"},
		},
		{
			name: "AFunctionExpressionStaysPolymorphic",
			src: `
val f = fn (x) { return x }
val a = f(1)
val b = f("s")
`,
			values: map[string]string{
				"f": "fn <T0>(x: T0) -> T0",
				"a": "1",
				"b": `"s"`,
			},
		},
		{
			// #2349 quantifies the closure makeId returns on the closure itself, so g
			// becomes `fn <T0>(x: T0) -> T0`.
			name: "AFunctionACallReturnsIsSettledByItsUse",
			src: `
fn makeId<T0>() -> fn (x: T0) -> T0 { return fn (x) { return x } }
val g = makeId()
val use = fn () -> 1 { return g(1) }
`,
			values: map[string]string{
				"g":   "fn (x: 1) -> 1",
				"use": "fn () -> 1",
			},
		},
		{
			// #2349 quantifies the closure makeId returns on the closure itself, so g
			// becomes `fn <T0>(x: T0) -> T0`.
			name: "AFunctionACallReturnsThatNothingCalls",
			src: `
fn makeId<T0>() -> fn (x: T0) -> T0 { return fn (x) { return x } }
val g = makeId()
`,
			values: map[string]string{"g": "fn (x: never) -> never"},
		},
		{
			// An importer sees the same type, so it cannot call g with a value the module
			// never settled g on. #2349 quantifies the closure makeId returns on the closure
			// itself, so g becomes `fn <T0>(x: T0) -> T0`.
			name: "AnExportedFunctionACallReturnsThatNothingCalls",
			src: `
fn makeId<T0>() -> fn (x: T0) -> T0 { return fn (x) { return x } }
export val g = makeId()
`,
			values: map[string]string{"g": "fn (x: never) -> never"},
		},
		{
			// The parameter and the result are one variable, so both show every value the
			// module passed. #2349 quantifies the closure makeId returns on the closure itself,
			// so g becomes `fn <T0>(x: T0) -> T0`.
			name: "AnExportedFunctionACallReturnsCalledTwice",
			src: `
fn makeId<T0>() -> fn (x: T0) -> T0 { return fn (x) { return x } }
export val g = makeId()
val n = g(5)
val s = g("a")
`,
			values: map[string]string{"g": `fn (x: 5 | "a") -> 5 | "a"`},
		},
		{
			// No value but `never` flows into T, so its type is what its uses require. Each
			// call needs a different object, and g settles to their intersection.
			name: "AWeakVariableOnlyUsesDecideIsTheirIntersection",
			src: `
declare fn mk<T>() -> fn (x: T) -> T
val g = mk()
declare val z: never
fn u() -> undefined {
	val a: {x: number} = g(z)
	val b: {y: string} = g(z)
}
`,
			values: map[string]string{"g": "fn (x: {x: number} & {y: string}) -> {x: number} & {y: string}"},
		},
		{
			// T appears only where h produces a value, so coalescing drops it before its uses
			// are read. #2351 keeps it, so h becomes `fn () -> {x: number} & {y: string}`.
			name: "AWeakVariableInOnePositionOnlyUsesDecide",
			src: `
declare fn mk<T>() -> fn () -> T
val h = mk()
fn u() -> undefined {
	val a: {x: number} = h()
	val b: {y: string} = h()
}
`,
			values: map[string]string{"h": "fn () -> never"},
		},
		{
			// make's type comes from the bounds the checker uses for m, which hold the
			// widened values.
			name: "ALocalContainerGeneralizesWithItsFunction",
			src: `import "std:map"
fn make() -> map.Map<string, number | string> {
	val mut m = map.Map()
	m.set("k", 1)
	m.set("k", "s")
	return m
}
`,
			values: map[string]string{"make": `fn () -> Map<string, number | string>`},
		},
		{
			name: "AGenericFunctionKeepsItsOwnTypeParameter",
			src: `
var id = fn <T>(x: T) -> T { return x }
declare fn mk() -> fn <T>(x: T) -> T
val made = mk()
`,
			values: map[string]string{
				"id":   "fn <T>(x: T) -> T",
				"made": "fn <T>(x: T) -> T",
			},
		},
		{
			name: "AnExportedFunctionACallSettles",
			src: `
declare fn twice<T>(f: fn (x: T) -> T) -> fn (x: T) -> T
export val inc2 = twice(fn (x: number) -> number { return x + 1 })
`,
			values: map[string]string{"inc2": "fn (x: number) -> number"},
		},
		{
			// The `6` the pattern tests is not part of `o`'s type, which keeps the `5` it
			// was built from. Box's field is writable, so `o`'s argument is weak and every
			// read of `o` shares it.
			// #2355 reports `6` as a pattern that cannot match `5`, so this case then needs
			// `val mut o`, which makes the argument `number`.
			name: "APatternTestLeavesASharedElementAlone",
			src: `
class Box<T> { value: T }
val o = Box(5)
fn f() -> "six" | "other" { return match o.value { 6 => "six", _ => "other" } }
`,
			values: map[string]string{"o": "Box<5>"},
		},
		{
			// An immutable binding keeps its literals whether its initializer is a call or
			// the literal itself.
			name: "AnImmutableCallResultKeepsItsLiterals",
			src: `
declare fn id<T>(x: T) -> T
val a = [5, 10]
val c = id([5, 10])
`,
			values: map[string]string{"a": "[5, 10]", "c": "[5, 10]"},
		},
		{
			// Nothing can write the value inside a promise, so a `mut` binding keeps its
			// literal. A `var` binding can be rebound to any promise, so it widens. #2304 warns
			// on the `mut` of p, since a promise has no writable slot.
			name: "APromiseWidensOnlyWhenItsBindingIsReassignable",
			src: `
async fn fetchNum() -> Promise<5> { return 5 }
val mut p = fetchNum()
var q = fetchNum()
`,
			values: map[string]string{"p": "Promise<5>", "q": "Promise<number>"},
		},
		{
			// A `mut` binding can write `Box`'s field, so `T` widens. `Frozen`'s field is
			// `readonly`, so its literal stays unless the binding can be rebound. #2304 warns on
			// the `mut` of `f`, since `f` has no writable slot. #2305 warns on the `mut` of b,
			// since nothing writes it.
			name: "AClassArgumentWidensWhenAMutableOwnerCanWriteIt",
			src: `
class Box<T> { value: T }
class Frozen<T> { readonly value: T }
val mut b = Box(5)
val mut f = Frozen(5)
var g = Frozen(5)
`,
			values: map[string]string{"b": "Box<number>", "f": "Frozen<5>", "g": "Frozen<number>"},
		},
		{
			// A write to the element or field replaces the promise in it, so the promise's
			// argument widens too. #2305 warns on the `mut` of a and o, since nothing writes them.
			name: "APromiseInsideAWritableSlotWidens",
			src: `
declare fn id<T>(x: T) -> T
async fn fetchNum() -> Promise<5> { return 5 }
val mut a = id([fetchNum()])
val mut o = id({x: 1, y: fetchNum()})
`,
			values: map[string]string{"a": "[Promise<number>]", "o": "{x: number, y: Promise<number>}"},
		},
		{
			// `T` appears only in a parameter of `put`, so it is contravariant, and widening
			// it would claim `s` accepts every number. #2304 warns on the `mut` of s, since
			// `Sink` has no writable slot.
			name: "AContravariantClassArgumentKeepsItsLiteral",
			src: `
class Sink<T> { put(&self, x: T) -> undefined { return undefined } }
declare fn mkSink<T>(x: T) -> Sink<T>
val mut s = mkSink(5)
`,
			values: map[string]string{"s": "Sink<5>"},
		},
		{
			// An immutable binding of a borrow keeps its literals.
			name: "AnImmutableBorrowKeepsItsLiterals",
			src: `
val p = {x: 1}
fn borrow(q: &{x: 1}) -> &{x: 1} { return q }
val r = borrow(&p)
`,
			values: map[string]string{"r": "&{x: 1}"},
		},
		{
			// The literal belongs to p, so widening r to `&mut {x: number}` would let r write
			// a value the type of p rejects.
			name: "AnImmutableMutableBorrowKeepsItsLiterals",
			src: `
val mut p: {x: 1} = {x: 1}
fn borrowMut(q: &mut {x: 1}) -> &mut {x: 1} { return q }
val r = borrowMut(&mut p)
`,
			values: map[string]string{"r": "&mut {x: 1}"},
		},
		{
			// The map's values are writable slots, so a write can store a borrow of any
			// `{x: number}`, and `&` accepts it.
			name: "AnImmutableBorrowInAWritableSlotWidens",
			src: `import "std:map"
val p = {x: 1}
val mut seen = map.Map()
fn f() -> undefined { seen.set("k", &p) }
`,
			values: map[string]string{"seen": "Map<string, &{x: number}>"},
		},
		{
			// A read of the map sees the borrow its writable slot holds, with the referent's
			// literals widened in the checked type as well as in the display.
			name: "AReadOfAnImmutableBorrowInAWritableSlotSeesItWidened",
			src: `import "std:map"
val p = {x: 1}
val mut seen = map.Map()
fn f() -> undefined { seen.set("k", &p) }
fn g() -> &{x: number} | undefined { return seen.get("k") }
`,
			values: map[string]string{"g": "fn () -> &{x: number} | undefined"},
		},
		{
			// A `var` binding can be rebound to a borrow of any `{x: number}`. A `val` binding
			// of the same borrow cannot, so it keeps the literal that belongs to p.
			name: "AnImmutableBorrowInAReassignableBindingWidens",
			src: `
val p = {x: 1}
fn borrow(q: &{x: 1}) -> &{x: 1} { return q }
var r = borrow(&p)
val s = borrow(&p)
`,
			values: map[string]string{"r": "&{x: number}", "s": "&{x: 1}"},
		},
		{
			// The map holds `&mut p`, and a write through a `&mut` lands in p. p is declared
			// `{x: 1}`, so the referent has to keep that type exactly. `&mut` is invariant, so
			// the map can only hold `&mut {x: 1}`. Widening it to `&mut {x: number}` would let
			// anything that reads the map write `x = 2` into p. The literals therefore stay
			// even though the map's values are writable slots. Only the borrow in the slot
			// could be replaced, and only by another `&mut {x: 1}`.
			name: "AMutableBorrowInAWritableSlotKeepsItsLiterals",
			src: `import "std:map"
val mut p: {x: 1} = {x: 1}
val mut seen = map.Map()
fn f() -> undefined { seen.set("k", &mut p) }
`,
			values: map[string]string{"seen": "Map<string, &mut {x: 1}>"},
		},
		{
			// setX can write any number to x. Passing it the borrow the map holds would write
			// through to p, whose x is declared 1, so the call is rejected.
			name: "AMutableBorrowFromAWritableSlotRejectsAWiderWrite",
			src: `import "std:map"
val mut p: {x: 1} = {x: 1}
val mut seen = map.Map()
fn f() -> undefined { seen.set("k", &mut p) }
fn setX(r: &mut {x: number} | undefined) -> undefined {}
fn g() -> undefined { setX(seen.get("k")) }
`,
			values: map[string]string{"seen": "Map<string, &mut {x: 1}>"},
			want: []string{
				"6:28-6:41: cannot constrain mut object <: mut object | undefined",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, errs := inferAgainstTreeWithSpans(t, tt.src)
			require.Equal(t, tt.want, errs)
			for name, want := range tt.values {
				require.Contains(t, values, name)
				require.Equal(t, want, values[name], name)
			}
		})
	}
}

// makeCellSrc declares makeCell, whose closure writes the map it captures, so a value the
// closure is called with can come back from a later call.
const makeCellSrc = `import "std:map"
fn makeCell() {
	val mut m = map.Map()
	return fn (x) {
		val prev = m.get("k")
		m.set("k", x)
		return prev
	}
}
`

// TestRelaxedValueRestriction covers a `val` whose initializer is a call. Each variable of
// the call result's type that nothing in the result can store generalizes, and every other
// one is weak. A function whose parameter flows into a weak variable reports an error that
// asks for a written type on the weak binding.
func TestRelaxedValueRestriction(t *testing.T) {
	tests := []struct {
		name string
		src  string
		// values maps a top-level binding to its rendered type. Bindings the map leaves
		// out are not checked.
		values map[string]string
		// want lists every diagnostic the program reports, each with its span.
		want []string
	}{
		{
			name: "AClosureThatCapturesNothingGeneralizes",
			src: `
fn makeId() { return fn (x) { return x } }
val g = makeId()
fn h(y) { return g(y) }
`,
			values: map[string]string{
				"g": "fn <T0>(x: T0) -> T0",
				"h": "fn <T0>(y: T0) -> T0",
			},
		},
		{
			// h's parameter would decide the type of the map g writes, so the checker asks
			// for a written type on g. h's calls then leave g undecided.
			name: "AClosureThatWritesACapturedMapStaysWeak",
			src: makeCellSrc + `
val g = makeCell()
fn h(y) { return g(y) }
val a = h(1)
`,
			values: map[string]string{
				"makeCell": "fn <T0>() -> fn (x: T0) -> T0 | undefined",
				"g":        "fn (x: undefined) -> undefined",
			},
			want: []string{
				"12:18-12:19: a parameter of 'h' flows into 'g', whose type is not known yet. Write the type of 'g', as in `val g: fn (x: number) -> number | undefined = makeCell()`.",
			},
		},
		{
			name: "AWrittenTypeOnTheCallResultLetsAFunctionPassItsParameter",
			src: makeCellSrc + `
val g: fn (x: number) -> number | undefined = makeCell()
fn h(y) { return g(y) }
`,
			values: map[string]string{"h": "fn (y: number) -> number | undefined"},
		},
		{
			// A use of the weak binding itself, with no parameter in between, decides its
			// type. The settled type shows the weak variable as one type in every position,
			// so the parameter shows the `undefined` the result adds as well.
			name: "AUseOfAWeakBindingDecidesItsType",
			src: makeCellSrc + `
val g = makeCell()
fn h() { return g(1) }
`,
			values: map[string]string{
				"g": "fn (x: 1 | undefined) -> 1 | undefined",
				"h": "fn () -> 1 | undefined",
			},
		},
		{
			name: "AWriteToAWeakContainerDecidesItsType",
			src: `import "std:map"
val mut seen = map.Map()
fn put() { seen.set("k", 1) }
`,
			values: map[string]string{"seen": "Map<string, number>"},
		},
		{
			// A declared function has no body to read, so the function it returns may hold
			// state.
			name: "ADeclaredCalleeStaysWeak",
			src: `
declare fn mk<T>() -> fn (x: T) -> T
val g = mk()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "fn (x: 1) -> 1"},
		},
		{
			name: "AClosureThatWritesACapturedVarStaysWeak",
			src: `
var count = 0
fn makeCounter() {
	return fn (x) {
		count = count + 1
		return x
	}
}
val g = makeCounter()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "fn (x: 1) -> 1"},
		},
		{
			name: "AClosureThatCallsADeclaredFunctionStaysWeak",
			src: `
declare fn log(x: number) -> undefined
fn makeLogged() {
	return fn (x) {
		log(1)
		return x
	}
}
val g = makeLogged()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "fn (x: 1) -> 1"},
		},
		{
			name: "AClosureThatCallsAFunctionHoldingNoStateGeneralizes",
			src: `
fn ident(x) { return x }
fn makeVia() { return fn (x) { return ident(x) } }
val g = makeVia()
`,
			values: map[string]string{"g": "fn <T0>(x: T0) -> T0"},
		},
		{
			// touch writes the map it reaches, so a closure that calls touch holds state too.
			name: "AClosureThatCallsAFunctionWritingStateStaysWeak",
			src: `import "std:map"
val mut store = map.Map()
fn touch() { store.set("k", 1) }
fn makeTouch() {
	return fn (x) {
		touch()
		return x
	}
}
val g = makeTouch()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "fn (x: 1) -> 1"},
		},
		{
			// The outer closure writes nothing itself, but the closure it returns writes the
			// map both share.
			name: "AClosureWhoseNestedClosureWritesACapturedMapStaysWeak",
			src: `import "std:map"
fn makeNested() {
	val mut m = map.Map()
	return fn () {
		return fn (x) {
			m.set("k", x)
			return x
		}
	}
}
val g = makeNested()
fn h() { return g()(1) }
`,
			values: map[string]string{"g": "fn () -> fn (x: 1) -> 1"},
		},
		{
			// A write through a `&mut` reaches every read of the same place.
			name: "AMutableBorrowStaysWeak",
			src: `
declare fn mkRef<T>() -> &'static mut {v: T}
val r = mkRef()
fn a() { r.v = 1 }
fn b() { val s: string = r.v }
`,
			want: []string{"5:26-5:29: cannot constrain 1 <: string"},
		},
		{
			// Nothing can write the field of an object `o` holds, so each read gets its own
			// copy of `o`'s type.
			name: "AnObjectWithNoWritableSlotGeneralizes",
			src: `
declare fn mkObj<T>() -> {v: T}
val o = mkObj()
fn a() { val s: string = o.v }
fn b() { val n: number = o.v }
`,
		},
		{
			name: "ABodyLevelCallResultGeneralizes",
			src: `
fn makeId() { return fn (x) { return x } }
fn f() {
	val g = makeId()
	return [g(1), g("a")]
}
`,
			values: map[string]string{"f": `fn () -> [1, "a"]`},
		},
		{
			name: "ABodyLevelCallResultThatCanStoreStaysWeak",
			src: makeCellSrc + `
fn f() {
	val g = makeCell()
	return [g(1), g("a")]
}
`,
			values: map[string]string{"f": `fn () -> [1 | "a" | undefined, 1 | "a" | undefined]`},
		},
		{
			// The alias names a function type, which may hold state like the one it stands
			// for.
			name: "AFunctionTypeBehindAnAliasStaysWeak",
			src: `
type Cell<T> = fn (x: T) -> T
declare fn mk<T>() -> Cell<T>
val g = mk()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "Cell<1>"},
		},
		{
			// A class instance's fields are not in its type, so a closure that captures one
			// may hold state.
			name: "AClosureThatCapturesAClassInstanceStaysWeak",
			src: `
class Holder { tag: string }
fn makeHeld() {
	val held = Holder("t")
	return fn (x) {
		val t = held.tag
		return x
	}
}
val g = makeHeld()
fn h() { return g(1) }
`,
			values: map[string]string{"g": "fn (x: 1) -> 1"},
		},
		{
			// h reads g only through getG, so the error points at h's name.
			name: "AParameterThatReachesAWeakBindingThroughAnotherFunction",
			src: makeCellSrc + `
val g = makeCell()
fn getG() { return g }
fn h(y) { return getG()(y) }
`,
			want: []string{
				"13:4-13:5: a parameter of 'h' flows into 'g', whose type is not known yet. Write the type of 'g', as in `val g: fn (x: number) -> number | undefined = makeCell()`.",
			},
		},
		{
			// g and h read each other, so they are inferred together, and g's variables
			// become weak only once both are.
			name: "AParameterThatFlowsIntoAWeakBindingOfTheSameComponent",
			src: makeCellSrc + `
fn makeCellFor(f) { return makeCell() }
val g = makeCellFor(h)
fn h(y) { return g(y) }
`,
			want: []string{
				"13:18-13:19: a parameter of 'h' flows into 'g', whose type is not known yet. Write the type of 'g', as in `val g: fn (x: number) -> number | undefined = makeCellFor(h)`.",
			},
		},
		{
			// The second `Cell` has its own argument, so its function may hold state as the
			// first one's does.
			name: "EachUseOfAnAliasStaysWeak",
			src: `
type Cell<T> = fn (x: T) -> T
declare fn mk2<A, B>() -> [Cell<A>, Cell<B>]
val p = mk2()
fn a() { return p[1](1) }
fn b() { val s: string = p[1]("x") }
`,
			want: []string{"6:26-6:35: cannot constrain 1 <: string"},
		},
		{
			// put generalizes inside outer, so each call of put would decide seen's type.
			name: "ABodyLevelFunctionWhoseParameterFlowsIntoAWeakBinding",
			src: `import "std:map"
val mut seen = map.Map()
fn outer() {
	val put = fn (y) { seen.set("k", y) }
	put(1)
}
`,
			want: []string{
				"4:21-4:25: a parameter of 'put' flows into 'seen', whose type is not known yet. Write the type of 'seen', as in `val mut seen: Map<string, number> = map.Map()`.",
			},
		},
		{
			name: "ADestructuredWeakBindingIsNamed",
			src: `import "std:map"
declare fn makeStore<T>() -> {cache: map.Map<string, T>}
val {mut cache} = makeStore()
fn put(x) { cache.set("k", x) }
`,
			want: []string{
				"4:13-4:18: a parameter of 'put' flows into 'cache', whose type is not known yet. Write the type of 'cache'.",
			},
		},
		{
			// hold is declared, so the function it returns may hold state and the value it
			// returns is weak. That value is a generic function, which keeps its own type
			// parameter.
			name: "AWeakBindingThatHoldsAGenericFunction",
			src: `
declare fn hold<T>(init: T) -> fn () -> T
val g = hold(fn <U>(y: U) -> U { return y })
fn u() { return g() }
`,
			values: map[string]string{
				"g": "fn () -> fn <U>(y: U) -> U",
				"u": "fn () -> fn <U>(y: U) -> U",
			},
		},
		{
			// The function `f` keeps its own lifetime parameter.
			name: "AWeakBindingThatHoldsAFunctionWithALifetimeParameter",
			src: `
declare fn hold<T>(init: T) -> fn () -> T
declare val f: fn <'a>(p: &'a {x: number}) -> &'a {x: number}
val g = hold(f)
fn u() { return g() }
`,
			values: map[string]string{
				"g": "fn () -> fn <'a>(p: &'a {x: number}) -> &'a {x: number}",
				"u": "fn () -> fn <'a>(p: &'a {x: number}) -> &'a {x: number}",
			},
		},
		{
			name: "AWeakBindingThatHoldsABorrow",
			src: `
declare fn hold<T>(init: T) -> fn () -> T
val p = {x: 1}
val g = hold(&p)
fn u() { return g() }
`,
			values: map[string]string{"g": "fn () -> &{x: 1}", "u": "fn () -> &{x: 1}"},
		},
		{
			name: "AWeakBindingThatHoldsAClassInstanceWithALifetime",
			src: `
declare fn hold<T>(init: T) -> fn () -> T
class Holder<'a> { peer: &'a {value: number} }
val p = {value: 1}
val g = hold(Holder(&p))
fn u() { return g() }
`,
			values: map[string]string{"g": "fn <'a>() -> Holder<'a>", "u": "fn <'a>() -> Holder<'a>"},
		},
		{
			name: "AWeakBindingThatHoldsAnAliasWithALifetime",
			src: `
declare fn hold<T>(init: T) -> fn () -> T
type Ref<'a> = &'a {value: number}
declare fn mkRef<'a>(p: &'a {value: number}) -> Ref<'a>
val p = {value: 1}
val g = hold(mkRef(&p))
fn u() { return g() }
`,
			values: map[string]string{"g": "fn <'a>() -> Ref<'a>", "u": "fn <'a>() -> Ref<'a>"},
		},
		{
			// `T` appears only in a parameter of `put`, so a `Sink` can accept a value of it
			// but never hand one back. Each use of `s` gets its own `T`, so the two calls do not
			// conflict.
			name: "AContravariantClassArgumentGeneralizes",
			src: `
class Sink<T> { put(&self, x: T) -> undefined { return undefined } }
declare fn mkSink<T>() -> Sink<T>
val s = mkSink()
fn a() { s.put(1) }
fn b() { s.put("x") }
`,
			values: map[string]string{"s": "Sink<never>"},
		},
		{
			// A setter can store what a getter hands back, so `T` is weak and the `1` the
			// setter receives reaches the read in `c`.
			name: "AnObjectWithAnAccessorStaysWeak",
			src: `
declare fn mkBox<T>() -> {get value() -> T, set value(v: T)}
val b = mkBox()
fn a() { b.value = 1 }
fn c() { val s: string = b.value }
`,
			want: []string{
				"4:10-4:21: cannot mutate 'b' because its binding is immutable; declare it as `val mut b`",
				"5:26-5:33: cannot constrain 1 <: string",
			},
		},
		{
			// The closure captures two borrows of one value, so the walk reaches that value's
			// type twice. Neither borrow can change it. The function keeps the lifetime of those
			// borrows, so g's quantifier prints outside it.
			name: "AClosureThatCapturesTwoBorrowsOfOneValueGeneralizes",
			src: `
fn mk(p) {
	val q = [&p, &p]
	return fn (x) {
		val t = q
		return x
	}
}
val g = mk({a: 1})
`,
			values: map[string]string{"g": "<T0> (fn (x: T0) -> T0)"},
		},
		{
			// The captured pair names the alias twice.
			name: "AClosureThatCapturesAnAliasTwiceGeneralizes",
			src: `
type Pt = {x: number}
fn mk(pair: [Pt, Pt]) {
	return fn (x) {
		val t = pair
		return x
	}
}
val g = mk([{x: 1}, {x: 2}])
`,
			values: map[string]string{"g": "fn <T0>(x: T0) -> T0"},
		},
		{
			// put's parameter flows into seen, not into the weak binding declared before it.
			name: "AParameterThatFlowsIntoTheSecondOfTwoWeakBindings",
			src: `import "std:map"
val mut other = map.Map()
val mut seen = map.Map()
fn put(x) { seen.set("k", x) }
`,
			want: []string{
				"4:13-4:17: a parameter of 'put' flows into 'seen', whose type is not known yet. Write the type of 'seen', as in `val mut seen: Map<string, number> = map.Map()`.",
			},
		},
		{
			name: "AnExampleForAWeakVarBinding",
			src: makeCellSrc + `
var cell = makeCell()
fn h(y) { return cell(y) }
`,
			want: []string{
				"12:18-12:22: a parameter of 'h' flows into 'cell', whose type is not known yet. Write the type of 'cell', as in `var cell: fn (x: number) -> number | undefined = makeCell()`.",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, errs := inferAgainstTreeWithSpans(t, tt.src)
			require.Equal(t, tt.want, errs)
			for name, want := range tt.values {
				require.Contains(t, values, name)
				require.Equal(t, want, values[name], name)
			}
		})
	}
}

// TestWeakBindingInflowBlame covers where the error for a parameter that flows into a weak
// binding points: the source each span covers, primary first and then the related span on
// the weak binding's declaration.
func TestWeakBindingInflowBlame(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
		// spans lists the source text of the primary span and then of each related span.
		spans []string
	}{
		{
			name: "ADirectRead",
			src: `declare fn mk<T>() -> fn (x: T) -> T
val g = mk()
fn h(y) { return g(y) }`,
			want:  "3:18-3:19: a parameter of 'h' flows into 'g', whose type is not known yet. Write the type of 'g', as in `val g: fn (x: number) -> number = mk()`.",
			spans: []string{"g", "val g = mk()"},
		},
		{
			// h has no read of g, so the error points at h's name.
			name: "AReadThroughAnotherFunction",
			src: `declare fn mk<T>() -> fn (x: T) -> T
val g = mk()
fn getG() { return g }
fn h(y) { return getG()(y) }`,
			want:  "4:4-4:5: a parameter of 'h' flows into 'g', whose type is not known yet. Write the type of 'g', as in `val g: fn (x: number) -> number = mk()`.",
			spans: []string{"h", "val g = mk()"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, []string{tt.want}, messagesWithSpan(t, errs))
			spans := []string{spanText(tt.src, errs[0].Span())}
			for _, s := range errs[0].Related() {
				spans = append(spans, spanText(tt.src, s))
			}
			require.Equal(t, tt.spans, spans)
		})
	}
}

// TestWeakBindingInfoShowsTheSettledType asserts that Info records the type the module's
// functions settled a weak binding and a function that reads it on. Both components close
// before `put` writes the map, so a type recorded then would show the map holding nothing.
func TestWeakBindingInfoShowsTheSettledType(t *testing.T) {
	module := parseModule(t, `import "std:map"
val mut seen = map.Map()
fn get() -> number | undefined { return seen.get("k") }
fn put() -> undefined { seen.set("k", 1) }
`)
	res := InferModuleAgainstStdlib(module, benchTree, Options{})
	require.Empty(t, res.Errors)
	ns, ok := module.Namespaces.Get("")
	require.True(t, ok)
	seen, ok := ns.Decls[0].(*ast.VarDecl)
	require.True(t, ok)
	get, ok := ns.Decls[1].(*ast.FuncDecl)
	require.True(t, ok)
	require.Equal(t, "Map<string, number>", soltype.Print(res.Info.DisplayTypeOf(seen.Pattern)))
	require.Equal(t, "fn () -> number | undefined", soltype.Print(res.Info.DisplayTypeOf(get.Name)))
}

// TestWeakLocalInfoShowsTheSettledType covers the type Info records for a body-level
// binding that did not generalize. The type settles once the module is walked, so it shows
// writes that come after the declaration and writes to a module-level binding it reads.
func TestWeakLocalInfoShowsTheSettledType(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "WritesAfterTheDeclaration",
			src: `import "std:map"
fn f() -> number {
	val mut m = map.Map()
	m.set("k", 1)
	return m.size
}
`,
			want: "Map<string, number>",
		},
		{
			name: "AWeakModuleBindingALaterFunctionWrites",
			src: `import "std:map"
val mut seen = map.Map()
fn f() -> number {
	val mut m = map.Map()
	m.set("a", seen.get("k"))
	return m.size
}
fn put() -> undefined { seen.set("k", 1) }
`,
			want: "Map<string, number | undefined>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			module := parseModule(t, tt.src)
			res := InferModuleAgainstStdlib(module, benchTree, Options{})
			require.Empty(t, res.Errors)
			ns, ok := module.Namespaces.Get("")
			require.True(t, ok)
			var f *ast.FuncDecl
			for _, d := range ns.Decls {
				if fd, isFunc := d.(*ast.FuncDecl); isFunc && fd.Name.Name == "f" {
					f = fd
				}
			}
			require.NotNil(t, f)
			decl, ok := f.Body.Stmts[0].(*ast.DeclStmt)
			require.True(t, ok)
			m, ok := decl.Decl.(*ast.VarDecl)
			require.True(t, ok)
			require.Equal(t, tt.want, soltype.Print(res.Info.DisplayTypeOf(m.Pattern)))
		})
	}
}

// TestIsSyntacticValue covers which initializers generalizes treats as syntactic values.
func TestIsSyntacticValue(t *testing.T) {
	tests := []struct {
		init string
		want bool
	}{
		{init: "fn (x) { return f(x) }", want: true},
		{init: "5", want: true},
		{init: `"s"`, want: true},
		{init: "`a${n}`", want: true},
		{init: "`a${f()}`", want: false},
		{init: "n", want: true},
		{init: "o.p", want: true},
		{init: "o.p[0]", want: true},
		{init: "{a: 1, m: fn () { return f() }, ...o}", want: true},
		{init: "{a: f()}", want: false},
		{init: "[1, n, ...xs]", want: true},
		{init: "[f()]", want: false},
		{init: "-n + 1", want: true},
		{init: "&o", want: true},
		{init: "(n:number)", want: true},
		{init: "f()", want: false},
		{init: "o.m()", want: false},
		{init: "await p", want: false},
		{init: "tag`a`", want: false},
		{init: "if c { 1 } else { 2 }", want: false},
		{init: "match n { _ => 1 }", want: false},
		{init: "do { 1 }", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.init, func(t *testing.T) {
			module := parseModule(t, "val x = "+tt.init)
			ns, ok := module.Namespaces.Get("")
			require.True(t, ok)
			vd, ok := ns.Decls[0].(*ast.VarDecl)
			require.True(t, ok)
			require.Equal(t, tt.want, isSyntacticValue(vd.Init))
		})
	}
}
