package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// muKnot builds `μ<name>.<body>` where body is produced from the binder, so a test reads as the μ
// form it asserts. The callback receives the binder's reference node, which is the node the body
// must name for the knot to be recursive.
func muKnot(id int, name string, body func(ref *soltype.RecursiveVarType) soltype.Type) *soltype.RecursiveType {
	binder := &soltype.RecursiveVarType{ID: id, Name: name}
	return &soltype.RecursiveType{Binder: binder, Body: body(binder)}
}

// TestInferRecursiveRendersMuKnot is the milestone's headline case. A cyclic bound graph coalesces
// to a μ-knot, so a recursive position names the shape it stands for rather than collapsing to the
// polarity identity. That identity is `never` in covariant position and `unknown` in contravariant.
//
// Each source builds the cycle a different way:
//
//   - the recursive call inside an object literal makes the return variable's own lower bound
//     mention it;
//   - the tuple case does the same through a positional element;
//   - the two-field case carries a retained type parameter beside the recursive field, so the knot
//     and the quantifier coexist;
//   - the mutual pair runs the cycle through a second binding.
//
// The one unrolled level in front of each knot is a monomorphic-recursion artifact. Each call site
// instantiates its own return variable, so the outer shape comes from the call and the knot from the
// variable the body's recursive call flows through.
//
// Every source here puts nothing between the recursive call and the value the body builds, so none
// of these functions returns when called. The types are right all the same, since no finite value
// inhabits a knot with no base case, and what these cases assert is the rendering rather than a program
// anyone runs. checkCanReturn rejects each source for that reason, so every case carries the
// diagnostic it draws beside the type. TestInferGuardedRecursionRendersMuKnot covers the shapes that
// do return.
func TestInferRecursiveRendersMuKnot(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		binding  string
		want     string
		wantErrs []string
	}{
		{
			name:     "recursion through an object property",
			src:      `fn f() { return {next: f()} }`,
			binding:  "f",
			want:     "fn () -> {next: μX0.{next: X0}}",
			wantErrs: []string{nonReturningMsg("1:4-1:5", "f", "fn () -> {next: μX0.{next: X0}}")},
		},
		{
			name:     "recursion through a tuple element",
			src:      `fn f() { return [f()] }`,
			binding:  "f",
			want:     "fn () -> [μX0.[X0]]",
			wantErrs: []string{nonReturningMsg("1:4-1:5", "f", "fn () -> [μX0.[X0]]")},
		},
		{
			// The diagnostic renders the same display type this case asserts, quantifier and all, since
			// checkCanReturn reads the whole signature through coalesceScheme.
			//
			// The return makes x owned by F3, so `f(x)` moves x before `value: x` reads it.
			//
			// This case infers `f` and calls it in one source, since `f` calls itself.
			name:    "knot beside a retained type parameter",
			src:     `fn f(x) { return {next: f(x), value: x} }`,
			binding: "f",
			want:    "fn <T0>(x: T0) -> {next: μX0.{next: X0, value: T0}, value: T0}",
			wantErrs: []string{
				nonReturningMsg("1:4-1:5", "f", "fn <T0>(x: T0) -> {next: μX0.{next: X0, value: T0}, value: T0}"),
				"1:38-1:39: use of moved value 'x'",
			},
		},
		{
			// Mutual recursion runs the same cycle through two bindings, so the knot closes one lap
			// out at whichever binding is being rendered. Each binding draws its own diagnostic, in
			// the order the component's bodies were walked.
			name: "mutual recursion closes the knot one lap out",
			src: `
				fn ping() { return {p: pong()} }
				fn pong() { return {q: ping()} }
			`,
			binding: "ping",
			want:    "fn () -> {p: μX0.{q: {p: X0}}}",
			wantErrs: []string{
				nonReturningMsg("3:8-3:12", "pong", "fn () -> {q: μX0.{p: {q: X0}}}"),
				nonReturningMsg("2:8-2:12", "ping", "fn () -> {p: μX0.{q: {p: X0}}}"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.wantErrs, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values[tt.binding])
		})
	}
}

// TestInferGuardedRecursionRendersMuKnot covers the recursive shapes a program actually runs.
//
// Every case in TestInferRecursiveRendersMuKnot puts nothing between the recursive call and the
// value the body builds, so calling one of those functions never returns. Their knots are still the
// right types, since no finite value inhabits `μX0.{next: X0}` either, but nobody writes such a
// function to call it.
//
// A guarded recursion does return. Two guards appear in ordinary code. A branch with a base case
// stops the recursion on some input, and the knot then binds the union of the two arms, so the
// terminator sits inside the μ form rather than beside it. A lambda defers the recursive call until
// something forces it, and the knot then closes through that lambda's return type.
//
// The rendering is what these cases assert. Without a μ form each recursive position collapses to the
// polarity identity, so a linked list inferred from a builder reads `{head: number, tail: never}`
// and says nothing about the list.
func TestInferGuardedRecursionRendersMuKnot(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		binding string
		want    string
	}{
		{
			// A list builder with a base case, the canonical guarded shape. The knot binds the whole
			// union, so one form covers both the terminated tail and the recursive one.
			name: "list built by a recursion with a base case",
			src: `
				declare fn done(n: number) -> boolean
				declare fn dec(n: number) -> number
				fn count(n: number) {
					return if done(n) { {head: n, tail: undefined} } else { {head: n, tail: count(dec(n))} }
				}
			`,
			binding: "count",
			want:    "fn (n: number) -> μX0.({head: number, tail: undefined} | {head: number, tail: X0})",
		},
		{
			// The branching twin of the list: the recursive position sits in a tuple element, and the
			// base case supplies the empty tuple.
			name: "tree built by a recursion with a base case",
			src: `
				declare fn leaf(n: number) -> boolean
				declare fn half(n: number) -> number
				fn tree(n: number) {
					return if leaf(n) { {value: n, kids: []} } else { {value: n, kids: [tree(half(n))]} }
				}
			`,
			binding: "tree",
			want:    "fn (n: number) -> μX0.({value: number, kids: []} | {value: number, kids: [X0]})",
		},
		{
			// A lazy stream. The recursive call sits under a thunk, so the value is finite until
			// something calls `rest`, and the knot closes through that thunk's return type.
			name: "lazy stream behind a thunk",
			src: `
				declare fn inc(n: number) -> number
				fn stream(n: number) { return {value: n, rest: fn () { return stream(inc(n)) }} }
			`,
			binding: "stream",
			want:    "fn (n: number) -> {value: number, rest: fn () -> μX0.{value: number, rest: fn () -> X0}}",
		},
		{
			// The JS iterator protocol, which combines both guards: the recursive call is behind the
			// `next` thunk, and the `done: true` arm terminates the walk.
			name: "iterator protocol",
			src: `
				declare fn more(n: number) -> boolean
				declare fn inc(n: number) -> number
				fn iter(n: number) {
					return {next: fn () {
						return if more(n) { {done: false, value: n, rest: iter(inc(n))} } else { {done: true} }
					}}
				}
			`,
			binding: "iter",
			want: "fn (n: number) -> {next: fn () -> μX0.({done: false, value: number, " +
				"rest: {next: fn () -> X0}} | {done: true})}",
		},
		{
			// A fluent API whose chaining methods return the builder again. Every method is a lambda,
			// so nothing recurses until a caller chains.
			name: "fluent builder returning itself",
			src: `
				fn emitter() {
					return {on: fn (name: string) { return emitter() }, emit: fn (name: string) { return 1 }}
				}
			`,
			binding: "emitter",
			want: "fn () -> {on: fn (name: string) -> μX0.{on: fn (name: string) -> X0, " +
				"emit: fn (name: string) -> 1}, emit: fn (name: string) -> 1}",
		},
		{
			// Mutual recursion between two bindings, the shape an AST walk takes. The knot closes one
			// lap out at whichever binding is being rendered, and the base case rides inside it.
			name: "mutually recursive AST builders",
			src: `
				declare fn atEnd() -> boolean
				fn expr() { return {kind: "call", arg: if atEnd() { undefined } else { stmt() }} }
				fn stmt() { return {kind: "stmt", inner: expr()} }
			`,
			binding: "expr",
			want: `fn () -> {kind: "call", arg: μX0.(undefined | {kind: "stmt", ` +
				`inner: {kind: "call", arg: X0}})}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, Messages(errs))
			require.Equal(t, tt.want, values[tt.binding])
		})
	}
}

// TestInferRecursiveThroughSourcePaths runs a recursive type through the value paths a program
// actually uses. The cases split into two groups, which reach the knot differently.
//
// Reassignment is the one path that feeds a COALESCED knot back into the solver. A reassignable
// binding's stored type is its display type, so inferAssign copies that with freshenAll and
// constrains the new value against the copy, and `a = f()` compares one knot against another through
// constrain's unfolding. Removing the RecursiveType arm from evalTypeOperator fails exactly these
// two cases, with `cannot constrain object <: μX0.object` and its tuple twin. Both carriers are
// covered because constrain decomposes objects and tuples in separate arms.
//
// A read and a generic call run on the RAW bound graph instead. instantiate freshens a scheme's
// Body, not its coalesced display, so no knot exists while the member chain, the destructuring
// pattern, or the type parameter is being solved. Those cases assert that the recursive shape survives
// the round trip and still renders as a knot once the resulting binding is displayed.
//
// Building a knot needs an unguarded recursion, so every source here also draws checkCanReturn's
// diagnostic. A case that wraps the knot in a second function draws a second one, since a function
// that returns what `f` returns cannot return either.
func TestInferRecursiveThroughSourcePaths(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		binding  string
		want     string
		wantErrs []string
	}{
		{
			name: "reassigning a recursive binding compares two knots",
			src: `
				fn f() { return {next: f()} }
				fn h() {
					var a = f()
					a = f()
					return a
				}
			`,
			binding: "h",
			want:    "fn () -> {next: μX0.{next: X0}}",
			wantErrs: []string{
				nonReturningMsg("2:8-2:9", "f", "fn () -> {next: μX0.{next: X0}}"),
				nonReturningMsg("3:8-3:9", "h", "fn () -> {next: μX0.{next: X0}}"),
			},
		},
		{
			name: "a member chain over a recursive result still renders a knot",
			src: `
				fn f() { return {next: f()} }
				val c = f().next.next
			`,
			binding:  "c",
			want:     "μX0.{next: X0}",
			wantErrs: []string{nonReturningMsg("2:8-2:9", "f", "fn () -> {next: μX0.{next: X0}}")},
		},
		{
			name: "a recursive result through a type parameter still renders a knot",
			src: `
				fn f() { return {next: f()} }
				fn id(x) { return x }
				val d = id(f())
			`,
			binding:  "d",
			want:     "{next: μX0.{next: X0}}",
			wantErrs: []string{nonReturningMsg("2:8-2:9", "f", "fn () -> {next: μX0.{next: X0}}")},
		},
		{
			// The tuple shape reaches the same reassignment path, so a coalesced knot over a tuple
			// unfolds and closes the way one over an object does, through constrain's tuple arm.
			name: "reassigning a recursive tuple binding compares two knots",
			src: `
				fn f() { return [f()] }
				fn h() {
					var a = f()
					a = f()
					return a
				}
			`,
			binding: "h",
			want:    "fn () -> [μX0.[X0]]",
			wantErrs: []string{
				nonReturningMsg("2:8-2:9", "f", "fn () -> [μX0.[X0]]"),
				nonReturningMsg("3:8-3:9", "h", "fn () -> [μX0.[X0]]"),
			},
		},
		{
			// Destructuring is how a recursive tuple is read apart, since a value-level index
			// expression is unsupported for any tuple, recursive or not.
			name: "destructuring a recursive tuple still renders a knot",
			src: `
				fn f() { return [f()] }
				val [inner] = f()
			`,
			binding:  "inner",
			want:     "μX0.[X0]",
			wantErrs: []string{nonReturningMsg("2:8-2:9", "f", "fn () -> [μX0.[X0]]")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.wantErrs, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values[tt.binding])
		})
	}
}

// TestCoalesceRecursiveVarPolarities asserts the two coalescing rules directly on a hand-built cyclic
// bound graph, without the extra variable layer a real call site introduces.
//
// A variable whose bound mentions itself in the SAME polarity it was entered at ties a knot. One
// that only comes back at the OPPOSITE polarity cannot. The body was built from the variable's
// bounds in one direction, and naming it from a position that needs the other direction would claim
// the wrong type. That case keeps the polarity identity.
func TestCoalesceRecursiveVarPolarities(t *testing.T) {
	t.Run("same-polarity cycle ties a knot", func(t *testing.T) {
		c := &Context{}
		v := c.freshVar(0)
		v.LowerBounds = []soltype.Type{exactObj(propElem("next", v))}
		require.Equal(t, "μX0.{next: X0}", soltype.Print(coalesce(v, soltype.Positive)))
	})

	t.Run("negative-position cycle ties a knot too", func(t *testing.T) {
		c := &Context{}
		v := c.freshVar(0)
		v.UpperBounds = []soltype.Type{exactObj(propElem("next", v))}
		require.Equal(t, "μX0.{next: X0}", soltype.Print(coalesce(v, soltype.Negative)))
	})

	t.Run("cycle through a contravariant position keeps the polarity identity", func(t *testing.T) {
		// v's lower bound is `fn (v) -> number`, so the walk enters v covariantly and comes back to
		// it contravariantly at the parameter. Inlining there would need v's UPPER bounds, which the
		// body under construction does not hold, so the parameter renders `unknown`.
		c := &Context{}
		v := c.freshVar(0)
		v.LowerBounds = []soltype.Type{&soltype.FuncType{
			Params: []*soltype.FuncParam{identParam("x", v)},
			Ret:    num(),
		}}
		require.Equal(t, "fn (x: unknown) -> number", soltype.Print(coalesce(v, soltype.Positive)))
	})

	t.Run("a bare self-edge pins no type and keeps the polarity identity", func(t *testing.T) {
		// `μX0.X0` has no unfolding that mentions a type, so the knot collapses.
		c := &Context{}
		v := c.freshVar(0)
		v.LowerBounds = []soltype.Type{v}
		require.Equal(t, "never", soltype.Print(coalesce(v, soltype.Positive)))
	})
}

// TestEqualTypeRecursive asserts the alpha-equivalence rule: two knots are equal when their bodies
// match under a pairing of their binders, so binder ids and names carry no weight. The bijection
// must be consistent, so two knots that name their binders at different positions are not equal.
func TestEqualTypeRecursive(t *testing.T) {
	selfNext := func(id int, name string) soltype.Type {
		return muKnot(id, name, func(ref *soltype.RecursiveVarType) soltype.Type {
			return exactObj(propElem("next", ref))
		})
	}
	tests := []struct {
		name string
		a, b soltype.Type
		want bool
	}{
		{
			name: "alpha-equivalent knots are equal",
			a:    selfNext(0, "X0"),
			b:    selfNext(4, "X1"),
			want: true,
		},
		{
			name: "differing bodies are not equal",
			a:    selfNext(0, "X0"),
			b: muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
				return exactObj(propElem("prev", ref))
			}),
			want: false,
		},
		{
			name: "a knot never equals its own one-level unfolding",
			a:    selfNext(0, "X0"),
			b:    exactObj(propElem("next", selfNext(0, "X0"))),
			want: false,
		},
		{
			// Both bodies hold two fields naming a binder, but a names its own at `here` where b
			// names its own at `there`, so no consistent pairing covers both.
			name: "an inconsistent binder pairing is not equal",
			a: muKnot(0, "X0", func(outer *soltype.RecursiveVarType) soltype.Type {
				return muKnot(1, "X1", func(inner *soltype.RecursiveVarType) soltype.Type {
					return exactObj(propElem("here", outer), propElem("there", inner))
				})
			}),
			b: muKnot(0, "X0", func(outer *soltype.RecursiveVarType) soltype.Type {
				return muKnot(1, "X1", func(inner *soltype.RecursiveVarType) soltype.Type {
					return exactObj(propElem("here", inner), propElem("there", outer))
				})
			}),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, equalType(tt.a, tt.b))
			require.Equal(t, tt.want, equalType(tt.b, tt.a), "equality must be symmetric")
		})
	}
}

// TestConstrainRecursiveUnfolds asserts the constrain arm. A knot is transparent, so a constraint on
// one runs against its one-level unfolding. Two knots compared against each other close
// coinductively through the seen-set. Unfolding substitutes the knot's own pointer, so the pair the
// recursion returns to is the pair the seen-set already holds.
func TestConstrainRecursiveUnfolds(t *testing.T) {
	selfNext := func() soltype.Type {
		return muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
			return exactObj(propElem("next", ref))
		})
	}

	t.Run("two alpha-equivalent knots are mutual subtypes", func(t *testing.T) {
		// The two knots number their binders differently, so a comparison that only succeeded on
		// identical operands would not settle either direction. Each direction runs on its own
		// Context, so neither can be decided by state the other left behind.
		left := muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
			return exactObj(propElem("next", ref))
		})
		right := muKnot(4, "X1", func(ref *soltype.RecursiveVarType) soltype.Type {
			return exactObj(propElem("next", ref))
		})
		require.Empty(t, Messages((&Context{}).Constrain(left, right)))
		require.Empty(t, Messages((&Context{}).Constrain(right, left)))
	})

	t.Run("a knot satisfies its own unfolding and the reverse", func(t *testing.T) {
		c := &Context{}
		unfolded := exactObj(propElem("next", selfNext()))
		require.Empty(t, Messages(c.Constrain(selfNext(), unfolded)))
		require.Empty(t, Messages(c.Constrain(unfolded, selfNext())))
	})

	t.Run("a knot rejects a structural type its unfolding does not match", func(t *testing.T) {
		// The knot unfolds before the comparison, so the rejection is reported at the property where
		// the unfolded shape and the target disagree, naming the operands describe reached there.
		c := &Context{}
		errs := c.Constrain(selfNext(), exactObj(propElem("next", num())))
		require.Equal(t, []string{"cannot constrain object <: number"}, Messages(errs))
	})

	t.Run("a knot flows into a variable as one lower bound", func(t *testing.T) {
		// The pre-switch only unwraps an operator when the other side is concrete, so a variable
		// super records the whole knot and the binding renders as the μ form rather than its
		// unfolding.
		c := &Context{}
		v := c.freshVar(0)
		require.Empty(t, Messages(c.Constrain(selfNext(), v)))
		require.Equal(t, "μX0.{next: X0}", soltype.Print(coalesce(v, soltype.Positive)))
	})
}

// TestDescribeRecursive asserts the raw mid-constrain renderer's knot arms, so a diagnostic naming a
// knot reads as the μ form rather than describe's default `?`. describe is the second per-node type
// renderer beside soltype.Print, and both must carry every kind.
func TestDescribeRecursive(t *testing.T) {
	knot := muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
		return exactObj(propElem("next", ref), propElem("value", num()))
	})
	require.Equal(t, "μX0.object", describe(knot))
	require.Equal(t, "X0", describe(knot.Binder))
	require.Equal(t, "r7", describe(&soltype.RecursiveVarType{ID: 7}))
}

// TestExtrudeRecursiveKeepsBinder asserts that a knot crosses a level boundary intact. LevelOf reads
// the body and skips the binder, so the prune descends to freshen the body's out-of-level variable
// while the binder and every reference to it are left alone. If the binder were an inference
// variable, extrude would freshen it and desync it from its uses in the body.
func TestExtrudeRecursiveKeepsBinder(t *testing.T) {
	c := &Context{}
	inner := c.freshVar(3)
	original := muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
		return exactObj(propElem("next", ref), propElem("value", inner))
	})

	out := c.extrude(original, soltype.Positive, 0, map[extrudeKey]*soltype.TypeVarType{})
	extruded, ok := out.(*soltype.RecursiveType)
	require.True(t, ok, "extrusion must yield a knot, got %T", out)
	require.Same(t, original.Binder, extruded.Binder)

	body, ok := extruded.Body.(*soltype.ObjectType)
	require.True(t, ok, "the knot's body must stay an object, got %T", extruded.Body)
	next, ok := body.Prop("next")
	require.True(t, ok)
	require.Same(t, original.Binder, next.Type, "the binder reference must stay bound to the binder")

	value, ok := body.Prop("value")
	require.True(t, ok)
	fresh, ok := value.Type.(*soltype.TypeVarType)
	require.True(t, ok, "the out-of-level variable must be freshened, got %T", value.Type)
	require.NotSame(t, inner, fresh)
	require.Equal(t, 0, fresh.Level)
}

// TestUnfoldRecursiveShadowing asserts the substitution's binding discipline: a nested knot rebinding
// the same id shadows the outer binding, so its references stay bound to it. Coalescing numbers
// binders per walk, so two walks whose display types are composed into one type can each contribute
// a knot bound to id 0, which is what makes the case worth guarding.
func TestUnfoldRecursiveShadowing(t *testing.T) {
	shadowed := muKnot(0, "X0", func(outer *soltype.RecursiveVarType) soltype.Type {
		return exactObj(
			propElem("outer", outer),
			propElem("shadow", muKnot(0, "X0", func(inner *soltype.RecursiveVarType) soltype.Type {
				return exactObj(propElem("inner", inner))
			})),
		)
	})
	require.Equal(t,
		"{outer: μX0.{outer: X0, shadow: μX0.{inner: X0}}, shadow: μX0.{inner: X0}}",
		soltype.Print(unfoldRecursive(shadowed)))
}

// TestConstrainRecursiveSeenSetCloses asserts that the coinductive close is what makes a recursive
// comparison terminate rather than the unwrap budget. A budget cut-off would surface an
// ExpansionLimitError, so an empty error list proves the seen-set closed the derivation.
func TestConstrainRecursiveSeenSetCloses(t *testing.T) {
	c := &Context{}
	left := muKnot(0, "X0", func(ref *soltype.RecursiveVarType) soltype.Type {
		return exactObj(propElem("next", ref), propElem("value", num()))
	})
	right := muKnot(1, "X1", func(ref *soltype.RecursiveVarType) soltype.Type {
		return exactObj(propElem("next", ref), propElem("value", num()))
	})
	require.Empty(t, Messages(c.constrain(left, right, newSeenPairs(), false)))
	require.Equal(t, 0, c.unwrapDepth, "the unwrap budget must unwind to zero")
}

// TestConstrainRecursiveAliasThroughUnion covers comparisons between recursive aliases whose
// recursive reference sits in a union. The rows with no error, and the rows with only a type
// mismatch, close on a repeated pair or on a proof that covers every argument. The rows naming the
// expansion limit have no pair that repeats, and they assert that the comparison stops even though
// it branches at every lap.
func TestConstrainRecursiveAliasThroughUnion(t *testing.T) {
	const cutOff = " reached the limit of 200 type-operator expansions and was cut off; either the " +
		"two sides recurse without ever repeating a pair the check can close on, or their alias " +
		"chains run deeper than the limit unfolds"
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "two instances of one alias with different arguments",
			src: `
				type L<T> = {v: T, next: L<T> | null}
				declare val s: L<number>
				val r: L<string> = s
			`,
			want: []string{"cannot constrain number <: string"},
		},
		{
			name: "two aliases with the same members",
			src: `
				type L1<T> = {v: T, next: L1<T> | null}
				type L2<T> = {v: T, next: L2<T> | null}
				declare val s: L1<number>
				val r: L2<number> = s
			`,
		},
		{
			name: "a union in the target only",
			src: `
				type S<T> = {tag: "a", v: T, next: S<T>}
				type A<T> = {tag: "a", v: T, next: A<T> | B}
				type B = {tag: "b"}
				declare val s: S<number>
				val r: A<number> = s
			`,
		},
		{
			name: "two recursive references with different arguments",
			src: `
				type T1<T> = {v: T, l: T1<T> | null, r: T1<T> | null}
				type T2<T> = {v: T, l: T2<T> | null, r: T2<T> | null}
				declare val s: T1<number>
				val r: T2<string> = s
			`,
			want: []string{"cannot constrain number <: string"},
		},
		{
			name: "a tuple alias",
			src: `
				type L1<T> = [T, L1<T> | null]
				type L2<T> = [T, L2<T> | null]
				declare val s: L1<number>
				val r: L2<number> = s
			`,
		},
		{
			name: "a function alias",
			src: `
				type F<T> = fn (x: T) -> F<T> | null
				type G<T> = fn (x: T) -> G<T> | null
				declare val s: F<number>
				val r: G<number> = s
			`,
		},
		{
			name: "non-generic aliases that recurse through an object inside the union",
			src: `
				type L = {v: number, next: {q: L | null} | null}
				type M = {v: number, next: {q: M | null} | null}
				declare val s: L
				val r: M = s
			`,
		},
		{
			name: "an argument that grows at each step",
			src: `
				type S<T> = {tag: "a", v: T, next: S<{v: T}>}
				type A<T> = {tag: "a", v: T, next: A<{v: T}> | B}
				type B = {tag: "b"}
				declare val s: S<number>
				val r: A<number> | B = s
			`,
		},
		{
			name: "a growing argument in two mutually recursive aliases",
			src: `
				type S1<T> = {v: T, next: S2<{v: T}> | null}
				type S2<T> = {w: T, next: S1<[T]> | null}
				type A1<T> = {v: T, next: A2<{v: T}> | null}
				type A2<T> = {w: T, next: A1<[T]> | null}
				declare val s: S1<number>
				val r: A1<number> = s
			`,
		},
		{
			name: "a growing argument in a tuple alias",
			src: `
				type S<T> = [T, S<[T]> | null]
				type A<T> = [T, A<[T]> | null]
				declare val s: S<number>
				val r: A<number> = s
			`,
		},
		{
			name: "a growing argument that is a type parameter of the enclosing function",
			src: `
				type S<T> = {v: T, next: S<{v: T}> | null}
				type A<T> = {v: T, next: A<{v: T}> | null}
				fn f<T>(s: S<T>) -> A<T> { return s }
			`,
		},
		{
			name: "two growing arguments that swap places",
			src: `
				type S<T, U> = {t: T, u: U, next: S<{v: U}, T> | null}
				type A<T, U> = {t: T, u: U, next: A<{v: U}, T> | null}
				declare val s: S<number, string>
				val r: A<number, string> = s
			`,
		},
		{
			name: "two growing arguments in the wrong order",
			src: `
				type S<T, U> = {t: T, u: U, next: S<{v: U}, T> | null}
				type A<T, U> = {t: T, u: U, next: A<{v: U}, T> | null}
				declare val s: S<number, string>
				val r: A<string, number> = s
			`,
			want: []string{
				"cannot constrain number <: string",
				"cannot constrain string <: number",
				"comparing object with A<{v: number}, string> | null" + cutOff,
			},
		},
		{
			name: "a member that differs only below the first level",
			src: `
				type S<T> = {v: T, next: S<{v: T}> | null}
				type A<T> = {v: T, next: A<{w: T}> | null}
				declare val s: S<number>
				val r: A<number> = s
			`,
			want: []string{"cannot constrain object <: A<{w: number}> | null"},
		},
		{
			name: "a conditional that reads the growing argument",
			src: `
				type S<T> = {v: T, k: if T : number { "n" } else { "o" }, next: S<{v: T}> | null}
				type A<T> = {v: T, k: "n", next: A<{v: T}> | null}
				declare val s: S<number>
				val r: A<number> = s
			`,
			want: []string{"cannot constrain object <: A<{v: number}> | null"},
		},
		{
			name: "a growing argument that a parameter accepts more than",
			src: `
				type S<T> = {f: fn (x: T | string) -> number, next: S<{v: T}> | null}
				type A<T> = {f: fn (x: T) -> number, next: A<{v: T}> | null}
				declare val s: S<number>
				val r: A<number> = s
			`,
		},
		{
			name: "a growing argument that a parameter accepts less than",
			src: `
				type S<T> = {f: fn (x: T) -> number, next: S<{v: T}> | null}
				type A<T> = {f: fn (x: T | string) -> number, next: A<{v: T}> | null}
				declare val s: S<number>
				val r: A<number> = s
			`,
			want: []string{"cannot constrain string <: number", "cannot constrain object <: A<{v: number}> | null"},
		},
		{
			name: "a mismatch in the second of two mutually recursive aliases",
			src: `
				type S1<T> = {v: T, next: S2<{v: T}> | null}
				type S2<T> = {w: number, next: S1<[T]> | null}
				type A1<T> = {v: T, next: A2<{v: T}> | null}
				type A2<T> = {w: string, next: A1<[T]> | null}
				declare val s: S1<number>
				val r: A1<number> = s
			`,
			want: []string{"cannot constrain object <: A2<{v: number}> | null"},
		},
		{
			name: "a growing argument whose two sides are related but not equal",
			src: `
				type S<T> = {tag: "a", v: T, next: S<{v: T}>}
				type A<T> = {tag: "a", v: T, next: A<{v: T}> | B}
				type B = {tag: "b"}
				declare val s: S<5>
				val r: A<number> | B = s
			`,
			want: []string{"comparing object with A<number> | B" + cutOff},
		},
		{
			name: "a growing argument with a mismatch",
			src: `
				type S<T> = {tag: "a", v: T, next: S<{v: T}>}
				type A<T> = {tag: "a", v: T, next: A<{v: T}> | B}
				type B = {tag: "b"}
				declare val s: S<number>
				val r: A<string> | B = s
			`,
			want: []string{"cannot constrain object <: A<string> | B"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.want == nil {
				require.Empty(t, Messages(errs))
				return
			}
			require.Equal(t, tt.want, Messages(errs))
		})
	}
}

// TestConstrainGenericAliasReportsEachEqualLiteral asserts that two structurally equal literals
// that fail against one generic alias are each reported at their own span.
func TestConstrainGenericAliasReportsEachEqualLiteral(t *testing.T) {
	_, _, errs := inferSource(t, `
		type P<T> = {a: T, b: T}
		val r: P<[number, number]> = {a: [1], b: [1]}
	`)
	require.Equal(t, []string{
		"3:36-3:39: cannot constrain tuple of length 1 <: tuple of length 2",
		"3:44-3:47: cannot constrain tuple of length 1 <: tuple of length 2",
	}, messagesWithSpan(t, errs))
}
