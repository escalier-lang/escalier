package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// TestObjectKeysFollowsExactness covers the type `Object.keys` infers for an exact and an inexact
// argument. Display keeps a `keyof` residual symbolic, so each result prints as `keyof` over the
// argument's type.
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
			want: `Array<keyof {x: number, y: number}>`,
		},
		{
			name: "InexactObject",
			src: `import "std:object"
				declare val p: {x: number, y: number, ...}
				val got = object.Object.keys(p)`,
			want: `Array<keyof {x: number, y: number, ...}>`,
		},
		{
			name: "ImmutableBinding",
			src: `import "std:object"
				type Point = {x: number, y: number}
				val p: Point = {x: 1, y: 2}
				val got = object.Object.keys(p)`,
			want: `Array<keyof {x: number, y: number}>`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := InferModuleAgainstStdlib(parseModule(t, tt.src), committedTree, Options{})
			require.Empty(t, errorMessagesOf(res.Errors))
			require.Equal(t, tt.want, soltype.Print(inferredValueType(t, res.Scope, "got")))
		})
	}
}
