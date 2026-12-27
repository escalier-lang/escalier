package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/dep_graph"
	"github.com/stretchr/testify/require"
)

// TestIsGrowingAlias covers which alias declarations can wrap a type argument again at every step
// of their own recursion.
func TestIsGrowingAlias(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{"the argument is wrapped", `type X<T> = {v: T, next: X<{v: T}> | null}`, true},
		{"the argument is passed through", `type X<T> = {v: T, next: X<T> | null}`, false},
		{"two arguments swap places", `type X<T, U> = {t: T, u: U, next: X<U, T> | null}`, false},
		{"one of two swapped arguments is wrapped", `type X<T, U> = {t: T, u: U, next: X<[U], T> | null}`, true},
		{"the argument is replaced by a fixed type", `type X<T> = {v: T, next: X<[number]> | null}`, false},
		{"the alias is not generic", `type X = {next: X | null}`, false},
		{"the wrapping happens in a second alias", `
			type X<T> = {v: T, next: Y<T> | null}
			type Y<T> = {w: T, next: X<[T]> | null}
		`, true},
		{"the wrapping is outside the recursion", `
			type X<T> = {v: Y<[T]>}
			type Y<T> = {w: T, next: Y<T> | null}
		`, false},
		{"the alias only reaches a growing one", `
			type X<T> = {v: Y<T>}
			type Y<T> = {w: T, next: Y<[T]> | null}
		`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			module := parseModuleFiles(t, map[string]string{"input.esc": tt.src})
			c := newTestChecker()
			c.inferDepGraph(c.preludeScope().Child(), 0, module, dep_graph.BuildDepGraph(module))
			require.Empty(t, Messages(c.errs))
			require.Contains(t, c.ctx.aliases, "X")
			require.Equal(t, tt.want, c.ctx.isGrowingAlias("X"))
		})
	}
}
