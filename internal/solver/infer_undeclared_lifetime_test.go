package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// --- M6.5 PR10: error on a used-but-undeclared lifetime ---
//
// A named lifetime a signature uses must be bound by that signature's own `<…>` list.
// A `&'x` borrow or a bound right-hand side names `'x`; when no `<'x>` binder introduces
// it the name is a forgotten declaration or a typo. With no clause at all the use is a
// hard error; with a clause that binds other names it is a typo warning carrying the
// nearest declared siblings. The symmetric companion warns on a binder no use references.

// A used lifetime with no `<…>` clause is a hard error blaming each occurrence, since the
// author almost certainly meant to declare the binder. The borrow appears on both the
// parameter and the return, so each names 'b and each is blamed.
func TestInferUndeclaredLifetimeNoClauseHardError(t *testing.T) {
	_, _, errs := inferSource(t, `fn f(p: &'b {x: number}) -> &'b {x: number} { return p }`)
	require.Equal(t,
		[]string{
			"1:10-1:12: lifetime 'b is used but not declared; add `<'b>` to the enclosing function signature",
			"1:30-1:32: lifetime 'b is used but not declared; add `<'b>` to the enclosing function signature",
		},
		messagesWithSpan(t, errs))
}

// A used lifetime the clause does not bind is a hard error, with the nearest declared
// sibling suggested since the miss is likely a typo. 'a is declared and borrowed by p, so
// it is not unused; only the stray 'b on q is undeclared, and 'a is one edit away.
func TestInferUndeclaredLifetimeWithClause(t *testing.T) {
	_, _, errs := inferSource(t, `fn f<'a>(p: &'a {x: number}, q: &'b {x: number}) -> &'a {x: number} { return p }`)
	require.Equal(t,
		[]string{"1:34-1:36: lifetime 'b is used but not declared; did you mean 'a?"},
		messagesWithSpan(t, errs))
}

// A clause exists but no declared name is close enough to suggest, so the message falls
// back to prompting the author to declare the name rather than offering a correction.
// `'xyz` is three edits from the stray 'a, beyond the suggestion threshold.
func TestInferUndeclaredLifetimeWithClauseNoCloseSuggestion(t *testing.T) {
	_, _, errs := inferSource(t,
		`fn f<'xyz>(p: &'xyz {x: number}, q: &'a {x: number}) { return p }`)
	require.Equal(t,
		[]string{"1:38-1:40: lifetime 'a is used but not declared; add `<'a>` to the signature's lifetime list"},
		messagesWithSpan(t, errs))
}

// The right-hand side of a declared bound is a use, so an undeclared name there is
// reported the same way. A function type annotation is a no-body site whose bounds lower
// rather than being checked, so only the undeclared-lifetime error fires. 'a is one edit
// from the stray 'b.
func TestInferUndeclaredLifetimeInBoundRHS(t *testing.T) {
	_, _, errs := inferSource(t,
		`val f: fn<'a: 'b>(p: &'a {x: number}) -> &'a {x: number} = fn (p) { return p }`)
	require.Equal(t,
		[]string{"1:15-1:17: lifetime 'b is used but not declared; did you mean 'a?"},
		messagesWithSpan(t, errs))
}

// 'static is the built-in bottom of the outlives lattice, so it is never undeclared. A
// `&'static` borrow with no clause reports nothing.
func TestInferStaticLifetimeNeverUndeclared(t *testing.T) {
	_, _, errs := inferSource(t,
		`fn f(p: &'static {x: number}) -> &'static {x: number} { return p }`)
	require.Empty(t, errs)
}

// A lifetime an enclosing function's `<…>` list binds is in scope in a closure written in its
// body, so the closure `relay` may write `&'a` with no clause of its own.
// TestInferUndeclaredLifetimeNestedSeesEnclosingClause covers that case, a name the closure's
// own clause hides, and a lifetime no enclosing function binds, which is undeclared.
func TestInferUndeclaredLifetimeNestedSeesEnclosingClause(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "declared by the enclosing function",
			src: `fn outer<'a>(p: &'a {x: number}) -> &'a {x: number} {
  val relay = fn (q: &'a {x: number}) -> &'a {x: number} { return q }
  return p
}`,
		},
		// A closure in a member body sees the class's 'a and the member's own 'c.
		{
			name: "declared by the enclosing class and by the enclosing member",
			src: `class C<'a> {
  peer: &'a mut {value: number},
  run<'c>(&mut self, slot: &mut {cb: &'c mut {value: number}}) -> undefined {
    val f = fn (p: &'a mut {value: number}, q: &'c mut {value: number}) { slot.cb = q }
  },
}`,
		},
		// outer's 'a appears only in a bound, so no position interns it before the body. The
		// body's scope interns it, so the closure reaches outer's 'a.
		{
			name: "declared by the enclosing function and written only in a bound",
			src: `fn outer<'a, 'b: 'a>(x: &'b {x: number}) -> &'a {x: number} {
  val f = fn (q: &'a {x: number}) -> &'a {x: number} { return q }
  return x
}`,
		},
		// The closure's own 'a hides outer's. A function type in the closure's signature names
		// the closure's, which counts as a use of it.
		{
			name: "declared by the closure's own clause and written in a nested function type",
			src: `fn outer<'a>(p: &'a {x: number}) -> &'a {x: number} {
  val inner = fn <'a>(g: fn (x: &'a {x: number}) -> undefined) {}
  return p
}`,
		},
		// The function type binds an 'a of its own, so it does not use the closure's.
		{
			name: "rebound by the nested function type",
			src: `fn outer(p: &{x: number}) -> undefined {
  val inner = fn <'a>(g: fn <'a>(x: &'a {x: number}) -> undefined) {}
}`,
			want: []string{"2:19-2:21: lifetime parameter 'a is declared but never used"},
		},
		{
			name: "declared by no enclosing function",
			src: `fn outer(p: &{x: number}) -> &{x: number} {
  val relay = fn (q: &'a {x: number}) -> &'a {x: number} { return q }
  return p
}`,
			want: []string{
				"2:23-2:25: lifetime 'a is used but not declared; add `<'a>` to the enclosing function signature",
				"2:43-2:45: lifetime 'a is used but not declared; add `<'a>` to the enclosing function signature",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A declared binder that no borrow and no bound references is dead weight. `<'a>` is
// declared but p borrows at a fresh inferred lifetime, so 'a is unused and warns.
func TestInferUnusedLifetimeParamWarns(t *testing.T) {
	_, _, errs := inferSource(t, `fn f<'a>(p: &{x: number}) -> &{x: number} { return p }`)
	require.Equal(t,
		[]string{"1:6-1:8: lifetime parameter 'a is declared but never used"},
		messagesWithSpan(t, errs))
	require.True(t, errs[0].(*UnusedLifetimeParamError).IsWarning())
}

// A `<…>` list that binds the same name twice is a hard error. The repeat binds nothing
// new, so it blames the second binder and relates the kept first binder. 'a is borrowed,
// so it is used and no unused warning joins the duplicate error.
func TestInferDuplicateLifetimeParam(t *testing.T) {
	_, _, errs := inferSource(t,
		`fn f<'a, 'a>(p: &'a {x: number}) -> &'a {x: number} { return p }`)
	require.Equal(t,
		[]string{"1:10-1:12: lifetime parameter 'a is declared more than once"},
		messagesWithSpan(t, errs))
	de, ok := errs[0].(*DuplicateLifetimeParamError)
	require.True(t, ok)
	require.Equal(t, "a", de.Name)
	require.Equal(t, "1:6-1:8", spanWithSpanSource(t, de.Related()[0]),
		"the first binder is related")
}

// The duplicate and unused scans agree on deduplication. A repeated binder that nothing
// uses reports the duplicate once and the unused warning once, both blaming the first
// binder, rather than a warning per repeat.
func TestInferDuplicateLifetimeParamUnusedReportedOnce(t *testing.T) {
	_, _, errs := inferSource(t, `fn g<'a, 'a>(p: &{x: number}) -> &{x: number} { return p }`)
	require.Equal(t,
		[]string{
			"1:10-1:12: lifetime parameter 'a is declared more than once",
			"1:6-1:8: lifetime parameter 'a is declared but never used",
		},
		messagesWithSpan(t, errs))
}

// A binder used only as a bound right-hand side counts as used, so it does not warn as
// unused. `<'a: 'c, 'b: 'c, 'c>` declares 'c and references it from both bounds; 'c also
// borrows nothing on its own, yet the bound uses keep it live.
func TestInferBoundRHSCountsAsUse(t *testing.T) {
	_, _, errs := inferSource(t, `fn pick<'a: 'c, 'b: 'c, 'c>(p: &'a mut {x: number}, q: &'b mut {x: number}) -> &'c mut {x: number} {
		if true { return p } else { return q }
	}`)
	require.Empty(t, errs)
}

// A well-formed signature that declares and uses every lifetime reports nothing.
func TestInferDeclaredAndUsedLifetimeNoDiagnostic(t *testing.T) {
	_, _, errs := inferSource(t,
		`fn f<'a>(p: &'a {x: number}) -> &'a {x: number} { return p }`)
	require.Empty(t, errs)
}

// nearestLifetimes ranks declared siblings by edit distance and keeps only the closest
// within the threshold, so a stray name points at its likeliest intended binder.
func TestNearestLifetimes(t *testing.T) {
	tests := []struct {
		name     string
		use      string
		siblings []string
		want     []string
	}{
		// Single-letter names are all one edit apart, so every sibling is an equally close
		// suggestion, returned in declaration order.
		{"all one edit", "c", []string{"a", "b"}, []string{"a", "b"}},
		// Among mixed distances only the minimum-distance siblings are kept.
		{"keeps closest only", "abd", []string{"abc", "xyz"}, []string{"abc"}},
		// A sibling farther than the threshold is no suggestion at all.
		{"beyond threshold", "a", []string{"xyz"}, nil},
		// No declared siblings means no suggestion.
		{"no siblings", "a", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, nearestLifetimes(tt.use, tt.siblings))
		})
	}
}
