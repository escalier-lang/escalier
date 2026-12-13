package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestObjectKeysFollowsExactness covers the element type `Object.keys` gives an exact and an
// inexact argument. Display keeps a `keyof` residual symbolic, so the result of
// `Object.keys(p)` prints as `Array<keyof {x: number, y: number}>`. Each case therefore assigns
// the result to an annotated binding, where constrain reduces the residual, and the accepted and
// rejected targets fix the element type.
func TestObjectKeysFollowsExactness(t *testing.T) {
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
			name: "ImmutableBindingIsAccepted",
			src: `import "std:object"
				type Point = {x: number, y: number}
				val p: Point = {x: 1, y: 2}
				val got: Array<"x" | "y"> = object.Object.keys(p)`,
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
				require.Equal(t, tt.errors, errorMessagesOf(res.Errors))
			}
		})
	}
}
