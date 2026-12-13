package solver

import (
	"regexp"
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// TestObjectKeysFollowsExactness covers the type `Object.keys` infers for an exact and an inexact
// argument. Display keeps a `keyof` residual symbolic, so `got` prints as
// `Array<keyof {x: number, y: number}>` until reducedOperators reduces it.
func TestObjectKeysFollowsExactness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "ExactObject",
			src: `import "std:object"
				declare val p: {x: number, y: number}
				val got = object.Object.keys(p)`,
			want: `Array<"x" | "y">`,
		},
		{
			name: "InexactObject",
			src: `import "std:object"
				declare val p: {x: number, y: number, ...}
				val got = object.Object.keys(p)`,
			want: "Array<string>",
		},
		{
			name: "ImmutableBinding",
			src: `import "std:object"
				type Point = {x: number, y: number}
				val p: Point = {x: 1, y: 2}
				val got = object.Object.keys(p)`,
			want: `Array<"x" | "y">`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := InferModuleAgainstStdlib(parseModule(t, tt.src), committedTree, Options{})
			require.Empty(t, errorMessagesOf(res.Errors))
			got := reducedOperators(res.Info, inferredValueType(t, res.Scope, "got"))
			require.Equal(t, tt.want, soltype.Print(got))
		})
	}
}

// reducedOperators returns t with every type operator reduced against the registries of the run
// that recorded info. `Array<keyof {x: number}>` reduces to `Array<"x">`.
func reducedOperators(info *Info, t soltype.Type) soltype.Type {
	return t.Accept(&levelReducer{eval: newTypeEvaluator(info.ctx, newSeenPairs())}, soltype.Positive)
}

// TestObjectKeysChecksAgainstAnAnnotation covers `Object.keys` results checked against an annotated
// binding during solving, where constrain decides `keyof α <: X` through the key set of α's lower
// bounds.
func TestObjectKeysChecksAgainstAnAnnotation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		src    string
		errors []string
	}{
		{
			name: "ExactObjectGivesItsKeys",
			src: `import "std:object"
				declare val p: {x: number, y: number}
				val got: Array<"x" | "y"> = object.Object.keys(p)`,
		},
		{
			name: "ExactObjectKeysAreStrings",
			src: `import "std:object"
				declare val p: {x: number, y: number}
				val got: Array<string> = object.Object.keys(p)`,
		},
		{
			name: "ExactObjectGivesNoMoreThanItsKeys",
			src: `import "std:object"
				declare val p: {x: number, y: number}
				val got: Array<"x"> = object.Object.keys(p)`,
			errors: []string{`cannot constrain "y" <: "x"`},
		},
		{
			name: "InexactObjectGivesString",
			src: `import "std:object"
				declare val p: {x: number, y: number, ...}
				val got: Array<string> = object.Object.keys(p)`,
		},
		{
			name: "InexactObjectGivesMoreThanItsKeys",
			src: `import "std:object"
				declare val p: {x: number, y: number, ...}
				val got: Array<"x" | "y"> = object.Object.keys(p)`,
			errors: []string{`cannot constrain string <: "x" | "y"`},
		},
		{
			// The argument's lower bound is the skolem of T, whose key set stays residual, so the
			// constraint is checked against the inert `keyof` and rejected. A T may carry number or
			// symbol keys, which `string` excludes.
			name: "TypeParameterArgumentIsRejected",
			src: `import "std:object"
				fn f<T>(o: &T) -> Array<string> { return object.Object.keys(o) }`,
			errors: []string{"cannot constrain keyof tN <: string"},
		},
		{
			// A `keyof T` over a declared type parameter has no lower bounds to read, so it stays
			// residual and the constraint is rejected.
			name:   "KeyofOverATypeParameterIsRejected",
			src:    `fn f<T>(k: keyof T) -> string { return k }`,
			errors: []string{"cannot constrain keyof T <: string"},
		},
		{
			name: "UnannotatedResultReducesWhereItIsChecked",
			src: `import "std:object"
				declare val p: {x: number, y: number}
				val keys = object.Object.keys(p)
				val got: Array<"x" | "y"> = keys`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := InferModuleAgainstStdlib(parseModule(t, tt.src), committedTree, Options{})
			if tt.errors == nil {
				require.Empty(t, errorMessagesOf(res.Errors))
			} else {
				// A message can name an inference variable, whose number depends on how many
				// variables the stdlib run created first.
				require.Equal(t, tt.errors, withVarNumbersErased(errorMessagesOf(res.Errors)))
			}
		})
	}
}

// inferenceVarName matches an inference variable as a message prints it, such as `t27`.
var inferenceVarName = regexp.MustCompile(`\bt[0-9]+\b`)

// withVarNumbersErased returns msgs with each inference variable written `tN`.
func withVarNumbersErased(msgs []string) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = inferenceVarName.ReplaceAllString(m, "tN")
	}
	return out
}
