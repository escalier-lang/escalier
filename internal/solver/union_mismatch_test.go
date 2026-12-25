package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An object rejected against a union of object types reports the tag that ruled the members out,
// or what is wrong with the one member the tag selects. Without a tag it renders both types.
func TestAnObjectRejectedAgainstAUnionSaysWhy(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"TheTagFitsNoMember": {
			src:  `val s: {tag: "a"} | {tag: "b"} = {tag: "c"}`,
			want: []string{"1:40-1:43: object matches no member of the union: `tag` is \"c\", expected \"a\" | \"b\""},
		},
		"TheTagIsWider": {
			src: `
				declare val o: {tag: string}
				val s: {tag: "a"} | {tag: "b"} = o
			`,
			want: []string{"3:38-3:39: object matches no member of the union: `tag` is string, expected \"a\" | \"b\""},
		},
		"TheTagIsMissing": {
			src:  `val s: {tag: "a"} | {tag: "b"} = {x: 1}`,
			want: []string{"1:34-1:40: object matches no member of the union: `tag` is missing, expected \"a\" | \"b\""},
		},
		"TheSelectedMemberLacksAProperty": {
			src:  `val s: {tag: "a", x: number} | {tag: "b"} = {tag: "a"}`,
			want: []string{"1:45-1:55: object does not match the union member with `tag` \"a\": object is missing property: x"},
		},
		"TheSelectedMemberRejectsAPropertyValue": {
			src:  `val s: {tag: "a", x: number} | {tag: "b"} = {tag: "a", x: "no"}`,
			want: []string{"1:59-1:63: object does not match the union member with `tag` \"a\": cannot constrain \"no\" <: number"},
		},
		"TheSelectedMemberFailsTwice": {
			src:  `val s: {tag: "a", x: number} | {tag: "b"} = {tag: "a", y: 1}`,
			want: []string{"1:45-1:61: object does not match the union member with `tag` \"a\": object is missing property: x; object has extra property: y"},
		},
		"AliasedMembers": {
			src: `
				type Circle = {kind: "circle", r: number}
				type Square = {kind: "square", w: number}
				type Shape = Circle | Square
				declare fn area(s: Shape) -> number
				val a = area({kind: "circle", w: 1})
			`,
			want: []string{"6:18-6:40: object does not match the union member with `kind` \"circle\": object is missing property: r; object has extra property: w"},
		},
		"AUnionInsideTheSelectedMember": {
			src:  `val s: {tag: "a", v: {k: 1} | {k: 2}} | {tag: "b"} = {tag: "a", v: {k: 3}}`,
			want: []string{"1:72-1:73: object does not match the union member with `tag` \"a\": object matches no member of the union: `k` is 3, expected 1 | 2"},
		},
		// Each type fails on its own property and refers to the other, so the explanation has
		// no end of its own.
		"MutuallyRecursiveMembers": {
			src: `
				type S = {tag: "a", next: T, x: number}
				type T = {tag: "a", next: S, y: number}
				type A = {tag: "a", next: A2 | B, x: string}
				type A2 = {tag: "a", next: A | B, y: string}
				type B = {tag: "b"}
				declare val s: S
				val r: A | B = s
			`,
			want: []string{"8:20-8:21: object does not match the union member with `tag` \"a\": " +
				"object does not match the union member with `tag` \"a\": " +
				"cannot constrain {tag: \"a\", next: T, x: number} <: A | B; " +
				"cannot constrain number <: string; cannot constrain number <: string"},
		},
		"ANonObjectMemberIsLeftOut": {
			src:  `val s: {tag: "a"} | {tag: "b"} | undefined = {tag: "c"}`,
			want: []string{"1:52-1:55: object matches no member of the union: `tag` is \"c\", expected \"a\" | \"b\""},
		},
		"OneMemberAcceptsSeveralTags": {
			src:  `val s: {tag: "a" | "b", x: number} | {tag: "c"} = {tag: "b"}`,
			want: []string{"1:51-1:61: object does not match the union member with `tag` \"a\" | \"b\": object is missing property: x"},
		},
		"TwoMembersShareTheTag": {
			src:  `val s: {tag: "a", x: number} | {tag: "a", y: number} | {tag: "b"} = {tag: "a"}`,
			want: []string{"1:69-1:79: cannot constrain {tag: \"a\"} <: {tag: \"a\", x: number} | {tag: \"a\", y: number} | {tag: \"b\"}"},
		},
		"TwoTagsDisagree": {
			src:  `val s: {p: 1, q: 1} | {p: 2, q: 2} = {p: 1, q: 2}`,
			want: []string{"1:38-1:50: cannot constrain {p: 1, q: 2} <: {p: 1, q: 1} | {p: 2, q: 2}"},
		},
		"NoTag": {
			src:  `val s: {x: number} | {y: number} = {z: 5}`,
			want: []string{"1:36-1:42: cannot constrain {z: 5} <: {x: number} | {y: number}"},
		},
		"ATypeParameterKeepsItsName": {
			src:  `fn f<T>(t: T) -> {x: number} | {y: number} { return {z: t} }`,
			want: []string{"1:53-1:59: cannot constrain {z: T} <: {x: number} | {y: number}"},
		},
		"ATagTypedByATypeParameter": {
			src:  `fn f<T: string>(t: T) -> {tag: "a"} | {tag: "b"} { return {tag: t} }`,
			want: []string{"1:59-1:67: object matches no member of the union: `tag` is T, expected \"a\" | \"b\""},
		},
		"ATagTypedByAnInferredParameter": {
			src: `
				declare fn take(s: {tag: "a"} | {tag: "b"}) -> number
				declare fn apply(g: fn (n: number) -> number) -> number
				val r = apply(fn (n) { return take({tag: n}) })
			`,
			want: []string{"4:40-4:48: object matches no member of the union: `tag` is number, expected \"a\" | \"b\""},
		},
		"AMutableBorrowOfAnAliasedUnion": {
			src: `
				type Shape = {tag: "a"} | {tag: "b"}
				declare val o: {tag: "a"}
				declare fn take(s: &mut Shape | undefined) -> number
				val r = take(&o)
			`,
			want: []string{"5:18-5:20: object does not match the union member with `tag` \"a\": cannot constrain immutable object <: mutable object"},
		},
		"ABorrow": {
			src: `
				declare val o: {tag: "c"}
				declare fn take(s: &{tag: "a"} | &{tag: "b"}) -> number
				val r = take(&o)
			`,
			want: []string{"4:18-4:20: object matches no member of the union: `tag` is \"c\", expected \"a\" | \"b\""},
		},
		"ANonObjectSource": {
			src:  `val s: {x: number} | {y: number} = 5`,
			want: []string{"1:36-1:37: cannot constrain 5 <: object | object"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}
