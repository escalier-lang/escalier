package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A property fills a method, getter, or setter requirement of an object target when its type
// allows what the member is used for. An accessor fills a property, and a method does not.
func TestMembersOfDifferentKindsAreCompared(t *testing.T) {
	const get = "get x(&self) -> number"
	const set = "set x(&mut self, v: number)"
	tests := map[string]struct {
		source, target string
		want           []string
	}{
		"PropertyIntoMethod":                     {source: "m: fn (a: number) -> number", target: "m(&self, a: number) -> number"},
		"PropertyIntoMutSelfMethod":              {source: "m: fn () -> number", target: "m(&mut self) -> number"},
		"ReadonlyPropertyIntoMethod":             {source: "readonly m: fn () -> number", target: "m(&self) -> number"},
		"PropertyIntoMethodWithANarrowerParam":   {source: "m: fn (a: number) -> number", target: "m(&self, a: 5) -> number"},
		"PropertyIntoMethodWithAWiderParam":      {source: "m: fn (a: 5) -> number", target: "m(&self, a: number) -> number", want: []string{"cannot constrain number <: 5"}},
		"PropertyIntoMethodWithAnotherReturn":    {source: "m: fn () -> string", target: "m(&self) -> number", want: []string{"cannot constrain string <: number"}},
		"PropertyIntoMethodThatThrowsLess":       {source: "m: fn () -> number throws string", target: "m(&self) -> number", want: []string{"cannot constrain string <: never"}},
		"NonFunctionPropertyIntoMethod":          {source: "m: number", target: "m(&self) -> number", want: []string{"cannot constrain number <: function"}},
		"OptionalPropertyIntoMethod":             {source: "m?: fn () -> number", target: "m(&self) -> number", want: []string{"object property is optional but required: m"}},
		"OptionalPropertyIntoOptionalMethod":     {source: "m?: fn () -> number", target: "m?(&self) -> number"},
		"PropertyIntoOverloadedMethod":           {source: "m: fn (a: number | string) -> number", target: "m(&self, a: number) -> number, m(&self, a: string) -> number"},
		"PropertyIntoOverloadedMethodMissingArm": {source: "m: fn (a: number) -> number", target: "m(&self, a: number) -> number, m(&self, a: string) -> number", want: []string{"cannot constrain string <: number"}},
		"MethodIntoProperty":                     {source: "m(&self) -> number", target: "m: fn () -> number", want: []string{"object declares member `m` as a method, not a property"}},

		"PropertyIntoGetter":              {source: "x: number", target: get},
		"ReadonlyPropertyIntoGetter":      {source: "readonly x: number", target: get},
		"NarrowerPropertyIntoGetter":      {source: "x: 5", target: get},
		"WiderPropertyIntoGetter":         {source: "x: number | string", target: get, want: []string{"cannot constrain string <: number"}},
		"OptionalPropertyIntoGetter":      {source: "x?: number", target: get, want: []string{"cannot constrain undefined <: number"}},
		"OptionalPropertyIntoUndefGetter": {source: "x?: number", target: "get x(&self) -> number | undefined"},

		"PropertyIntoSetter":         {source: "x: number", target: set},
		"WiderPropertyIntoSetter":    {source: "x: number | string", target: set},
		"NarrowerPropertyIntoSetter": {source: "x: 5", target: set, want: []string{"cannot constrain number <: 5"}},
		"ReadonlyPropertyIntoSetter": {source: "readonly x: number", target: set, want: []string{"readonly field 'x' cannot satisfy a writable field requirement"}},
		"PropertyIntoBoth":           {source: "x: number", target: get + ", " + set},
		"ReadonlyPropertyIntoBoth":   {source: "readonly x: number", target: get + ", " + set, want: []string{"readonly field 'x' cannot satisfy a writable field requirement"}},
		"GetterIntoReadonlyProperty": {source: get, target: "readonly x: number"},
		"GetterIntoWritableProperty": {source: get, target: "x: number", want: []string{"readonly field 'x' cannot satisfy a writable field requirement"}},
		"BothIntoProperty":           {source: get + ", " + set, target: "x: number"},
		"SetterIntoProperty":         {source: set, target: "x: number", want: []string{"object declares member `x` as a setter, not a property"}},
		"SetterIntoGetter":           {source: set, target: get, want: []string{"object declares member `x` as a setter, not a getter"}},
		"GetterIntoMethod":           {source: "get x(&self) -> fn () -> number", target: "x(&self) -> number", want: []string{"object declares member `x` as a getter, not a method"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// A mutable borrow checks what a write through the target may do as well.
			_, _, errs := inferSource(t, `
				declare val s: &mut {`+tt.source+`}
				declare fn take(t: &mut {`+tt.target+`}) -> number
				val r = take(s)
			`)
			require.Equal(t, append([]string{}, tt.want...), errorMessagesOf(errs))
		})
	}
}

// The rules hold for an object a class or a literal produces, and for an exact target, where a
// property that fills a method or an accessor is not an extra property.
func TestAPropertyFillsAMemberOfAnotherKind(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AClassInstance": {
			src: `
				class C {
					m: fn () -> number,
					constructor(&mut self) { self.m = fn () { return 1 } },
				}
				declare fn take(t: {m(&self) -> number, ...}) -> number
				val r = take(C())
			`,
		},
		"ALiteralIntoAnInterface": {
			src: `
				interface I { m(&self, a: number) -> number }
				declare fn take(t: &I) -> number
				val r = take(&{m: fn (a) { return a + 1 }})
			`,
		},
		"AnExactTarget": {
			src: `
				declare val s: {m: fn () -> number, x: number}
				val r: {m(&self) -> number, get x(&self) -> number} = s
			`,
		},
		"AnExactTargetWithAnExtraProperty": {
			src: `
				declare val s: {m: fn () -> number, x: number}
				val r: {m(&self) -> number} = s
			`,
			want: []string{"object has extra property: x"},
		},
		// The index signature covers the keys the target does not declare, so `m` and `x` are
		// checked against their own members alone.
		"ATargetWithAnIndexSignature": {
			src: `
				declare val s: {m: fn () -> number, x: number, a: string}
				declare fn take(t: {m(&self) -> number, get x(&self) -> number, [K]?: string for K in string}) -> number
				val r = take(s)
			`,
		},
		// A method's type has no lifetime to say how long the closure's borrow lives.
		"AClosureThatHoldsABorrow": {
			src:  "fn f(p: &{x: number}) -> {m(&self) -> number} { return {m: fn () { return p.x }} }",
			want: []string{"this closure borrows `p`, but its destination keeps it for 'static; pass a function that borrows nothing"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, append([]string{}, tt.want...), errorMessagesOf(errs))
		})
	}
}
