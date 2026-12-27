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

// TestIsGrowingAliasSkipsUnresolvedReference asserts that a reachable alias with no body leaves the
// answer to the bodies that are resolved, and that a false answer is asked again once it has one.
func TestIsGrowingAliasSkipsUnresolvedReference(t *testing.T) {
	infer := func(t *testing.T, src string) *Context {
		module := parseModuleFiles(t, map[string]string{"input.esc": src})
		c := newTestChecker()
		c.inferDepGraph(c.preludeScope().Child(), 0, module, dep_graph.BuildDepGraph(module))
		require.Empty(t, Messages(c.errs))
		c.ctx.growingAliases = nil
		return c.ctx
	}
	t.Run("the growing recursion is in the resolved body", func(t *testing.T) {
		src := `
			type X<T> = {v: T, y: Y<T>, next: X<{v: T}> | null}
			type Y<T> = {w: T}
		`
		pending := infer(t, src)
		pending.aliases["Y"].Body = nil
		require.True(t, pending.isGrowingAlias("X"))

		unregistered := infer(t, src)
		delete(unregistered.aliases, "Y")
		require.True(t, unregistered.isGrowingAlias("X"))
	})
	t.Run("the growing recursion runs through the pending body", func(t *testing.T) {
		c := infer(t, `
			type X<T> = {v: T, next: Y<T> | null}
			type Y<T> = {w: T, next: X<[T]> | null}
		`)
		body := c.aliases["Y"].Body
		c.aliases["Y"].Body = nil
		require.False(t, c.isGrowingAlias("X"))
		c.aliases["Y"].Body = body
		require.True(t, c.isGrowingAlias("X"))
	})
}
