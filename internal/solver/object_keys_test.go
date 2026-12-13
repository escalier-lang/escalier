package solver

import (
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
