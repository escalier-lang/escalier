package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// --- M4 D2/D4: borrow origination + display-time lifetime naming and elision ---
//
// These assert the D4 display form. A param lifetime that reaches the output is
// named 'a, 'b, … and quantified in a leading <…> prefix. A param lifetime that
// connects nothing, never reaching an output, has its NAME elided but its `&`
// kept, so the displayed borrow stays distinguishable from an owned value.

// A `&mut` param returned unchanged carries its lifetime to the result: the same
// lifetime appears on both the parameter and the return type, so the borrow flows
// out at the lifetime it came in. Occurring in both positions, it is named `'a`
// and quantified. This is the IdentityRefReturn acceptance (M4 D4).
func TestInferIdentityRefReturn(t *testing.T) {
	values, _, errs := inferSource(t, `fn f(p: &mut {x: number}) -> &mut {x: number} { return p }`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut {x: number}) -> &'a mut {x: number}", values["f"])
}

// Returning a freshly-constructed owned object carries no borrow lifetime: the
// object literal is owned (Lt nil) and not mutable, so the result renders as a
// bare object `{…}` with no `mut` prefix and no `'l` lifetime annotation.
func TestInferFreshObjectReturn(t *testing.T) {
	values, _, errs := inferSource(t, `fn f() -> {x: 5} { return {x: 5} }`)
	require.Empty(t, errs)
	require.Equal(t, "fn () -> {x: 5}", values["f"])
}

// Two `&mut` params carry independent lifetimes; only the returned one reaches
// the output. `p` is returned, so its lifetime is named `'a`. `q` connects
// nothing, so its lifetime name is elided but the `&mut` is kept.
func TestInferDistinctParamLifetimes(t *testing.T) {
	values, errs := inferLocals(t, `fn main() -> undefined {
	val f = fn (p: &mut {x: number}, q: &mut {y: number}) { return p }
}`, "f")
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut {x: number}, q: &mut {y: number}) -> &'a mut {x: number}", values["f"])
}

// TestInferSharedParamLifetimeIsNamed covers the naming rule for a lifetime written at
// two or more borrows. One name repeated across borrows is a constraint the caller has to
// satisfy — the regions must be the same — so it is named even when it reaches no output.
// A lifetime written once and reaching no output still elides, since it constrains nothing.
func TestInferSharedParamLifetimeIsNamed(t *testing.T) {
	tests := map[string]struct {
		src     string
		binding string
		want    string
	}{
		// Two params sharing `'a` must be borrows of the same region, so the name survives
		// even though neither reaches the return.
		"TwoParamsShareOneLifetime": {
			src:     `declare fn pair<'a>(x: &'a mut {x: number}, y: &'a mut {x: number}) -> undefined`,
			binding: "pair",
			want:    "fn <'a>(x: &'a mut {x: number}, y: &'a mut {x: number}) -> undefined",
		},
		// One param whose outer borrow and inner field borrow share `'a` ties the two
		// regions together, so the name survives on a single parameter as well.
		"OneParamRepeatsItsLifetime": {
			src:     `declare fn nest<'a>(x: &'a mut {peer: &'a mut {x: number}}) -> undefined`,
			binding: "nest",
			want:    "fn <'a>(x: &'a mut {peer: &'a mut {x: number}}) -> undefined",
		},
		// A lifetime written at one borrow and reaching no output constrains nothing, so it
		// still elides to a bare `&mut`. Counting a single write as shared would name every
		// borrow in every signature.
		"SingleBorrowStillElides": {
			src:     `declare fn drop<'a>(x: &'a mut {x: number}) -> undefined`,
			binding: "drop",
			want:    "fn (x: &mut {x: number}) -> undefined",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Empty(t, errs)
			require.Equal(t, tc.want, values[tc.binding])
		})
	}
}

// Writing a field through an owned-mutable param checks. The write requirement's
// fresh lifetime imposes no obligation, so an owned receiver satisfies it.
func TestInferFieldWriteThroughBorrowParam(t *testing.T) {
	values, _, errs := inferSource(t, `fn f(mut p: {x: number}) -> undefined { p.x = 10 }`)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: {x: number}) -> undefined", values["f"])
}

// Passing a borrow into a function whose parameter is an OWNED (bare) object is the
// borrow-into-owned destination escape: the RefType<:bare arm rejects because the source
// carries a lifetime and the target owns its value. This is the only path that
// exercises the escape guard D2 activated — before D2 every Lt was nil, so it never
// fired.
func TestInferBorrowEscapesIntoOwnedArg(t *testing.T) {
	src := `fn use(o: {x: number}) -> number {
  return o.x
}
fn f(p: &mut {x: number}) -> number {
  return use(p)
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"4:9-4:25: cannot use borrowed &mut object as owned object",
	}, messagesWithSpan(t, errs))
}

// The companion to the escape case: passing the same borrow into a function
// whose parameter is itself a `&mut` borrow checks. The RefType<:RefType arm
// relates the two lifetimes via constrainLt instead of rejecting, so the borrow
// destination admits the borrow.
func TestInferBorrowIntoBorrowArg(t *testing.T) {
	src := `fn use(o: &mut {x: number}) -> number {
  return o.x
}
fn f(p: &mut {x: number}) -> number {
  return use(p)
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: &mut {x: number}) -> number", values["f"])
}

// Reading a field after writing it through an annotated `&mut` borrow returns
// the written field's type. The receiver is a concrete mutable borrow, so
// valueProp peels it via CarrierOf before emitting the read requirement.
// Without the peel this would trip the escape guard on the bare read
// requirement. Unlike the usage-inferred read-after-write tests, which key off
// the `written` map on a receiver var, this exercises the peel-and-constrain
// path on a concrete borrow.
func TestInferReadAfterWriteThroughBorrowParam(t *testing.T) {
	src := `fn f(p: &mut {x: number}) -> number {
  p.x = 5
  return p.x
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: &mut {x: number}) -> number", values["f"])
}

// Writing a field of a NON-`mut` owned object is rejected: the write lowers to the
// mutable requirement `mut {x, ...}`, and an immutable owned object cannot fill a
// mutable destination. This confirms the field-write requirement's fresh lifetime (D2) did
// not loosen the mutability gate — an owned-but-immutable receiver still fails.
func TestInferFieldWriteToImmutableObjectRejected(t *testing.T) {
	src := `fn g(o: {x: number}) -> undefined {
  o.x = 5
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"2:3-2:10: cannot mutate 'o' because its binding is immutable; declare it as `mut o`",
	}, messagesWithSpan(t, errs))
}

// Returning one of two borrows with DISTINCT lifetimes joins them into a single
// borrow whose lifetime is bounded below by both. This is the ConditionalUnionReturn
// acceptance (M4 D3). The return-point join mints a fresh join lifetime bounded below
// by 'l0 and 'l1, which stays named as 'c in the positive return position. The param
// lifetimes 'l0/'l1 stay named on the borrows they originate, and each outlives 'c, so
// the quantifier prefix carries the bounds `'a: 'c, 'b: 'c`.
func TestInferConditionalUnionReturn(t *testing.T) {
	src := `fn main() -> undefined {
	val f = fn (p: &mut {x: number}, q: &mut {x: number}) {
	  if true {
	    return p
	  } else {
	    return q
	  }
	}
}`
	values, errs := inferLocals(t, src, "f")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a: 'c, 'b: 'c, 'c>(p: &'a mut {x: number}, q: &'b mut {x: number}) -> &'c mut {x: number}",
		values["f"])
}

// Returning borrows whose objects have DIFFERENT field sets does NOT join. A mut
// object's field set is invariant, so uniting `mut {x}` and `mut {y}` would invent a
// writable field absent from one branch. joinBorrows rejects the mismatch and the
// return falls back to the generic union, preserving both borrows with their own
// lifetimes (M4 D3).
func TestInferMismatchedBorrowsFallBackToUnion(t *testing.T) {
	src := `fn main() -> undefined {
	val f = fn (p: &mut {x: number}, q: &mut {y: number}) {
	  if true {
	    return p
	  } else {
	    return q
	  }
	}
}`
	values, errs := inferLocals(t, src, "f")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a, 'b>(p: &'a mut {x: number}, q: &'b mut {y: number}) -> &'a mut {x: number} | &'b mut {y: number}",
		values["f"])
}

// A join over THREE borrows relates all their lifetimes to one return lifetime. The
// fresh join lifetime 'd is bounded below by each, so each param lifetime carries the
// bound `: 'd` in the prefix. This confirms the join generalizes past the two-branch
// case to an n-ary return set.
func TestInferThreeWayBorrowJoin(t *testing.T) {
	src := `fn main() -> undefined {
	val f = fn (p: &mut {x: number}, q: &mut {x: number}, r: &mut {x: number}) {
	  if true {
	    return p
	  } else {
	    if true {
	      return q
	    } else {
	      return r
	    }
	  }
	}
}`
	values, errs := inferLocals(t, src, "f")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a: 'd, 'b: 'd, 'c: 'd, 'd>(p: &'a mut {x: number}, q: &'b mut {x: number}, r: &'c mut {x: number}) -> &'d mut {x: number}",
		values["f"])
}

// A GENERALIZED joined-borrow function keeps its bounded return lifetime after
// instantiation. A caller that passes two of its own borrows still sees both
// lifetimes bounding the return, not a single name. This is the only end-to-end
// exercise of the Join flag riding through freshenAbove/extrude (D2.5). If the flag
// were dropped on the freshened join lifetime, the instantiated return would coalesce
// to one lifetime instead of a bounded join. `pick` renders `<'a: 'c, 'b: 'c, 'c>`
// over its two param lifetimes and the return lifetime they outlive. Instantiating it
// inside `use` freshens the join and its two members to use-level lifetimes. The
// component-based analysis resolves those intermediaries back to `use`'s own param
// lifetimes, so `use` renders the same clean bounded form over `a` and `b` rather than
// the raw freshened ids.
func TestInferInstantiatedJoinReturnsUnion(t *testing.T) {
	src := `fn main() -> undefined {
	val pick = fn (p: &mut {x: number}, q: &mut {x: number}) {
	  if true { return p } else { return q }
	}
	val use = fn (a: &mut {x: number}, b: &mut {x: number}) {
	  return pick(a, b)
	}
}`
	values, errs := inferLocals(t, src, "pick", "use")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a: 'c, 'b: 'c, 'c>(p: &'a mut {x: number}, q: &'b mut {x: number}) -> &'c mut {x: number}",
		values["pick"])
	require.Equal(t,
		"fn <'a: 'c, 'b: 'c, 'c>(a: &'a mut {x: number}, b: &'b mut {x: number}) -> &'c mut {x: number}",
		values["use"])
}

// Joining borrows that share a field NAME but disagree on its TYPE degrades to the
// read-until-narrowed union of the distinct borrows rather than erroring. A single
// mut carrier would have to pin `x` invariant across the inputs, and `number` vs
// `string` fails that pin, so the join falls back to the type-level union, readable
// everywhere and writable at `x` only after narrowing.
func TestInferIncompatibleBorrowJoinReturnsUnion(t *testing.T) {
	src := `fn main() -> undefined {
	val f = fn (p: &mut {x: number}, q: &mut {x: string}) {
	  if true {
	    return p
	  } else {
	    return q
	  }
	}
}`
	values, errs := inferLocals(t, src, "f")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a, 'b>(p: &'a mut {x: number}, q: &'b mut {x: string}) -> &'a mut {x: number} | &'b mut {x: string}",
		values["f"])
}

// TestInferUnionFieldReadThroughBorrow covers a field typed by a union read through a borrowed
// parameter. The receiver lends each object member of the union, so `x.inner` off `x: &C` with
// `inner: Box | null` reads as `&Box | null` and cannot fill an owned `Box | null`.
func TestInferUnionFieldReadThroughBorrow(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "KeptAsOwned",
			src: `class Box { v: number }
class C { readonly inner: Box | null }
fn g(x: &C, keep: &mut Array<Box | null>) -> undefined {
  keep.push(x.inner)
  return undefined
}`,
			want: []string{"3:30-3:40: cannot use borrowed &Box as owned Box | null"},
		},
		{
			// The read yields a borrow, so binding it needs the borrow written, as a read of
			// an object-typed field does.
			name: "BindingNeedsWrittenBorrow",
			src: `class Box { v: number }
class C { readonly inner: Box | null }
fn g(x: &C) -> number {
  val b = x.inner
  return 0
}`,
			want: []string{"4:11-4:18: this value is borrowed by its destination, so write the borrow: `&`"},
		},
		{
			name: "WrittenBorrow",
			src: `class Box { v: number }
class C { readonly inner: Box | null }
fn g(x: &C) -> &(Box | null) {
  return &x.inner
}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// A read of a conflicting field off an incompatible-borrow union yields the
// covariant union of the field types. `r.x` over `&'a mut {x: number} | &'b mut {x:
// string}` reads `number | string` via the union read rule, the read-until-narrowed
// view the permissive join enables.
func TestInferIncompatibleBorrowUnionFieldReads(t *testing.T) {
	src := `fn f(p: &mut {x: number}, q: &mut {x: string}) -> number | string {
  val r = if true {
    p
  } else {
    q
  }
  return r.x
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn (p: &mut {x: number}, q: &mut {x: string}) -> number | string",
		values["f"])
}

// Reading a conflicting field that is ITSELF a borrow keeps each branch's borrowed
// field result. `r.a` over `&mut {a: &'a mut {x: number}} | &mut {a: &'b mut {x:
// string}}` reads `&'a mut {x: number} | &'b mut {x: string}`, each member's field
// borrow at its own lifetime. The field-read result var coalesces to the union of the
// member field types rather than collapsing to a single lifetime, so the per-branch
// borrows survive the read.
func TestInferIncompatibleBorrowUnionReadsBorrowedField(t *testing.T) {
	src := `fn main() -> undefined {
	val f = fn (p: &mut {a: &mut {x: number}}, q: &mut {a: &mut {x: string}}) {
	  val r = if true {
	    p
	  } else {
	    q
	  }
	  return r.a
	}
}`
	values, errs := inferLocals(t, src, "f")
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a, 'b>(p: &mut {a: &'a mut {x: number}}, q: &mut {a: &'b mut {x: string}}) -> &'a mut {x: number} | &'b mut {x: string}",
		values["f"])
}

// An incompatible join over THREE borrows keeps every distinct lifetime in the
// union, even when two members share a field set and differ only in lifetime. The
// pin fails on `r`'s `string` field, so the union path runs over all three borrows.
// `p` and `q` are both `&mut {x: number}` and would mutually subsume by a discardable
// lifetime constraint, so the union is built with no subsumption to keep `'a` and
// `'b` separate rather than collapsing one borrow into the other.
func TestInferIncompatibleBorrowJoinKeepsDistinctLifetimes(t *testing.T) {
	src := `fn f(p: &mut {x: number}, q: &mut {x: number}, r: &mut {x: string}) {
  if true {
    return p
  } else {
    if true {
      return q
    } else {
      return r
    }
  }
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a, 'b, 'c>(p: &'a mut {x: number}, q: &'b mut {x: number}, r: &'c mut {x: string}) -> &'a mut {x: number} | &'b mut {x: number} | &'c mut {x: string}",
		values["f"])
}

// A write to a conflicting field through an un-narrowed incompatible-borrow union is
// rejected. `r` joins a `&mut {x: number}` and a `&mut {x: string}`, so a write to `r.x`
// lands on a union and reports UnionFieldWriteError, naming the member whose `x` rejects
// `5`. The read-until-narrowed contract is sound only because this write is rejected. To
// write, narrow to one branch first.
func TestInferIncompatibleBorrowUnionWriteRejected(t *testing.T) {
	src := `fn f(p: &mut {x: number}, q: &mut {x: string}) -> undefined {
  val r = if true {
    p
  } else {
    q
  }
  r.x = 5
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"7:3-7:6: cannot assign 5 to 'r.x', since 'r' may hold a '{x: string}', whose 'x' is string; narrow 'r' with a `match` and write through the narrowed binding",
	}, messagesWithSpan(t, errs))
}

// A return set mixing a borrow with an OWNED value does not join. joinBorrows
// requires every input to be a mutable borrow carrying a lifetime, and an object
// literal is owned rather than a RefType. The all-borrows gate falls back to the
// generic union, so the result keeps the borrow's lifetime alongside the owned
// literal (M4 D3).
//
// DISABLED until PR 9 lands.
//
// PR 9 of the affine semantics plan ("Reject mixed-ownership unions and
// intersections") makes a type whose members disagree on ownership an error
// rather than a silent union. Once it lands, this source should fail at the
// if-else join with a "mixed-ownership union" diagnostic against the union
// site instead of producing the union shown below. Re-enable then and flip
// the assertion from a successful render to an error list.
/*
func TestInferMixedBorrowAndOwnedReturnFallsBackToUnion(t *testing.T) {
	src := `fn f(p: &mut {x: number}) {
  if true {
    return p
  } else {
    return {x: 5}
  }
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"mixed-ownership union: members disagree on ownership; make ownership uniform first",
	}, messagesWithSpan(t, errs))
}
*/

// TestInferGlobalWriteEscapesBorrowToStatic asserts that a borrowed parameter may be
// written into module-level storage when its signature writes it `&'static`. `cache`
// stores `p` into the module-level `var sink`, which outlives every borrow region.
// sink's type is a borrow, since T6 rejects a borrow stored into an owned module-level
// binding.
func TestInferGlobalWriteEscapesBorrowToStatic(t *testing.T) {
	src := `var sink = &{x: 0}
fn cache(p: &'static {x: number}) -> undefined {
  sink = p
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "&{x: number}", values["sink"])
	require.Equal(t, "fn (p: &'static {x: number}) -> undefined", values["cache"])
}

// TestBorrowIntoAnUnannotatedLiteral covers the elements of each literal an unannotated
// binding's initializer produces. With no expected type, an element takes its source's type,
// as F1 states. A borrow source is copied into the literal, and an owned source is moved. A
// union source is moved when it has an owned reference-shaped member and copied otherwise. A
// field read through a borrow still needs its borrow written, by F4. fnType, when set, is the
// type of `f`.
func TestBorrowIntoAnUnannotatedLiteral(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		fnType string
		want   []string
	}{
		{
			name: "MutableBorrowElement",
			src: `
				fn f(p: &mut {x: number}) -> {peer: &mut {x: number}} {
					val a = {peer: p}
					return a
				}
			`,
			fnType: "fn <'a>(p: &'a mut {x: number}) -> {peer: &'a mut {x: number}}",
		},
		{
			name: "ImmutableBorrowElement",
			src: `
				fn f(r: &{x: number}) -> {at: &{x: number}} {
					val v = {at: r}
					return v
				}
			`,
			fnType: "fn <'a>(r: &'a {x: number}) -> {at: &'a {x: number}}",
		},
		{
			name: "NestedElement",
			src: `
				fn f(p: &mut {x: number}) -> {outer: {peer: &mut {x: number}}} {
					val w = {outer: {peer: p}}
					return w
				}
			`,
			fnType: "fn <'a>(p: &'a mut {x: number}) -> {outer: {peer: &'a mut {x: number}}}",
		},
		{
			name: "TupleElement",
			src: `
				fn f(r: &{x: number}) -> [&{x: number}, &{x: number}] {
					val t = [r, r]
					return t
				}
			`,
			fnType: "fn <'a>(r: &'a {x: number}) -> [&'a {x: number}, &'a {x: number}]",
		},
		{
			// Each literal copies p, so p is still usable after both.
			name: "BorrowElementCopies",
			src: `
				fn f(p: &mut {x: number}) -> &mut {x: number} {
					val a = {peer: p}
					val b = {peer: p}
					return p
				}
			`,
			fnType: "fn <'a>(p: &'a mut {x: number}) -> &'a mut {x: number}",
		},
		{
			name: "LiteralInEachBranch",
			src: `
				fn f(c: boolean, r: &{x: number}, s: &{x: number}) {
					val o = if c { {f: r} } else { {f: s} }
					return o
				}
			`,
			fnType: "fn <'a, 'b>(c: boolean, r: &'a {x: number}, s: &'b {x: number}) -> {f: &'a {x: number}} | {f: &'b {x: number}}",
		},
		{
			// The literal is built in f and nothing else reaches it, so the borrow of it ends
			// with f's frame and D16 makes the return owned. Its field still borrows r.
			name: "BorrowedLiteral",
			src: `
				fn f(r: &{x: number}) -> {f: &{x: number}} {
					val o = &{f: r}
					return o
				}
			`,
			fnType: "fn <'a>(r: &'a {x: number}) -> {f: &'a {x: number}}",
		},
		{
			// The union's only reference-shaped member is a borrow, so each literal copies maybe.
			name: "UnionOfABorrowCopies",
			src: `
				fn f(maybe: &{x: number} | null) -> {f: &{x: number} | null} {
					val o = {f: maybe}
					val q = {f: maybe}
					return o
				}
			`,
			fnType: "fn <'a>(maybe: &'a {x: number} | null) -> {f: &'a {x: number} | null}",
		},
		{
			name: "OwnedElementMoves",
			src: `
				fn f() -> 1 {
					val p = {x: 1}
					val b = {inner: p}
					return p.x
				}
			`,
			want: []string{"5:13-5:16: use of moved value 'p'"},
		},
		{
			name: "MixedUnionElementType",
			src: `
				fn f(s: {x: number} | &{x: number}) -> {f: {x: number} | &{x: number}} {
					val a = {f: s}
					return a
				}
			`,
			fnType: "fn <'a>(s: {x: number} | &'a {x: number}) -> {f: {x: number} | &'a {x: number}}",
		},
		{
			// The union has an owned member, so the literal moves s.
			name: "MixedUnionElementMoves",
			src: `
				fn f(s: {x: number} | &{x: number}) -> {x: number} | &{x: number} {
					val a = {f: s}
					return s
				}
			`,
			want: []string{"4:13-4:14: use of moved value 's'"},
		},
		{
			name: "UnwrittenFieldBorrow",
			src: `
				fn f(r: &{g: {x: number}}) -> {f: &{x: number}} {
					val o = {f: r.g}
					return o
				}
			`,
			want: []string{"3:18-3:21: this value is borrowed by its destination, so write the borrow: `&`"},
		},
		{
			name: "WrittenBorrowElement",
			src: `
				fn f() -> undefined {
					val p = {x: 1}
					val o = {f: &p}
				}
			`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
			if tc.fnType != "" {
				require.Equal(t, tc.fnType, values["f"])
			}
		})
	}
}

// TestInferGlobalWriteOfABorrowIntoAnOwnedBinding asserts that T6 rejects a borrow stored into
// an owned module-level binding, written or inferred.
func TestInferGlobalWriteOfABorrowIntoAnOwnedBinding(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "InferredOwnedBinding",
			src: `
				var sink = {x: 0}
				fn cache(p: &mut {x: number}) -> undefined {
					sink = p
				}
			`,
			want: []string{"4:13-4:14: cannot use borrowed &mut object as owned object"},
		},
		{
			name: "DeclaredOwnedBinding",
			src: `
				declare var sink: {x: number}
				fn cache(p: &{x: number}) -> undefined {
					sink = p
				}
			`,
			want: []string{"4:13-4:14: cannot use borrowed &object as owned object"},
		},
		{
			name: "WrittenBorrowOfALocal",
			src: `
				declare var sink: {x: number}
				fn cache() -> undefined {
					val p = {x: 1}
					sink = &p
				}
			`,
			want: []string{"5:13-5:15: cannot use borrowed &object as owned object"},
		},
		{
			name: "OwnedValueIsAccepted",
			src: `
				declare var sink: {x: number}
				fn cache() -> undefined {
					val p = {x: 1}
					sink = p
				}
			`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			if tc.want == nil {
				require.Empty(t, errs)
				return
			}
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
		})
	}
}

// An ordinary global write of a NON-borrow value is unaffected by the escape rule.
// constrainEscape is a no-op on a non-borrow source and CarrierOf is the identity, so
// `bump` reassigning the module-level `var n` checks exactly as before, with no
// lifetime machinery engaged.
func TestInferGlobalWriteNonBorrowUnaffected(t *testing.T) {
	src := `var n = 0
fn bump() -> undefined {
  n = 5
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "number", values["n"])
	require.Equal(t, "fn () -> undefined", values["bump"])
}

// --- Borrow-alias bindings ---

// Binding a `&mut` borrow into an explicit `&` annotation establishes q as an
// immutable view of p. q dies within p's region and never escapes, so the
// lifetime sort accepts it with no error.
func TestInferImmutableBorrowAliasLocally(t *testing.T) {
	src := `fn f(p: &mut {x: number}) -> number {
  val q: &{x: number} = p
  return q.x
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: &mut {x: number}) -> number", values["f"])
}

// An immutable borrow alias that is RETURNED carries its lifetime to the output.
// The borrow flows out at p's lifetime, so the return renders an immutable borrow
// over the same named lifetime as the parameter. This is the D4 display path for
// a borrow alias that reaches an output.
func TestInferImmutableBorrowAliasReturnedCarriesLifetime(t *testing.T) {
	src := `fn f(p: &mut {x: number}) -> &{x: number} {
  val q: &{x: number} = p
  return q
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut {x: number}) -> &'a {x: number}", values["f"])
}

// Returning a local borrow into an OWNED return destination errors. The return
// annotation is owned, so the borrow flowing into it trips the escape guard. The
// alias only relaxes the binding itself, not the function boundary.
func TestInferBorrowAliasEscapingOwnedReturnRejected(t *testing.T) {
	src := `fn f(p: &mut {x: number}) -> {x: number} {
  val q: &{x: number} = p
  return q
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"1:30-1:41: cannot use borrowed &object as owned object",
	}, messagesWithSpan(t, errs))
}

// An owned-immutable source binds through an owned annotation as an owned
// binding, with no borrow lifetime introduced. q then flows into an
// owned-immutable parameter without an escape error.
func TestInferOwnedToOwnedImmutableBinding(t *testing.T) {
	src := `fn acceptObj(o: {x: number}) -> number { return o.x }
fn f(r: {x: number}) -> number {
  val q: {x: number} = r
  return acceptObj(q)
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (r: {x: number}) -> number", values["f"])
}

// An owned-mutable value binds through an owned-immutable annotation as a
// mut-decayed owned binding, with no borrow lifetime introduced. q then flows
// into an owned-immutable parameter without an escape error.
func TestInferOwnedMutDecayToOwnedImmutable(t *testing.T) {
	src := `fn acceptObj(o: {x: number}) -> number { return o.x }
fn f() -> number {
  val mut items: {x: number} = {x: 1}
  val q: {x: number} = items
  return acceptObj(q)
}`
	_, _, errs := inferSource(t, src)
	require.Empty(t, errs)
}

// A tuple borrow alias is the tuple twin of the object case. A `&mut` tuple
// borrow aliased through an explicit `&` tuple annotation and returned carries
// the source's lifetime to the output.
func TestInferTupleBorrowAliasReturnsLifetime(t *testing.T) {
	src := `fn f(p: &mut [number, number]) -> &[number, number] {
  val q: &[number, number] = p
  return q
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut [number, number]) -> &'a [number, number]", values["f"])
}

// The tuple twin of TestInferOwnedToOwnedImmutableBinding. An owned tuple source
// binds through an owned tuple annotation as an owned binding, with no borrow
// lifetime introduced. q then flows into an owned tuple parameter without an
// escape error.
func TestInferOwnedToOwnedTupleBinding(t *testing.T) {
	src := `fn acceptTup(o: [number, number]) -> number { return 0 }
fn f(r: [number, number]) -> number {
  val q: [number, number] = r
  return acceptTup(q)
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (r: [number, number]) -> number", values["f"])
}

// A borrow alias composes with an inexact annotation. Aliasing `&mut {x, y}`
// through `&{x, ...}` produces an immutable view that names only `x`, with the
// source's extra `y` tolerated by width subtyping. Returned, the view carries
// the source's lifetime and renders its inexact tail.
func TestInferInexactBorrowAlias(t *testing.T) {
	src := `fn f(p: &mut {x: number, y: number}) -> &{x: number, ...} {
  val q: &{x: number, ...} = p
  return q
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut {x: number, y: number}) -> &'a {x: number, ...}", values["f"])
}

// --- PR2: lowering `&` borrow annotations to RefType ---

// A bare `&` parameter lowers to an immutable borrow with a fresh inferred lifetime.
// Returned, the borrow carries that lifetime to the output, which is then load-bearing
// and named `'a`, so the signature renders the borrow in `&'a` notation rather than the
// old `'a {x}` form.
func TestInferBorrowAnnImmutableParam(t *testing.T) {
	values, _, errs := inferSource(t, `fn f(p: &{x: number}) -> &{x: number} { return p }`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a {x: number}) -> &'a {x: number}", values["f"])
}

// A `&mut` parameter lowers to a mutable borrow with a fresh inferred lifetime. This is
// the same RefType the borrow-by-default `mut {x}` param produced, now written
// explicitly, so it renders identically as `&'a mut {x}`.
func TestInferBorrowAnnMutableParam(t *testing.T) {
	values, _, errs := inferSource(t, `fn f(p: &mut {x: number}) -> &mut {x: number} { return p }`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a mut {x: number}) -> &'a mut {x: number}", values["f"])
}

// A named `&'a` lifetime resolves to one lifetime variable shared by every occurrence in
// the function, so two parameters annotated `&'a` borrow at the same lifetime. Returning
// one makes that lifetime load-bearing, and the display names it `'a` on both params. The
// `<'a>` binder is required: a `&'a` borrow whose name no clause declares is rejected.
func TestInferNamedBorrowLifetimeShared(t *testing.T) {
	values, _, errs := inferSource(t, `fn f<'a>(p: &'a {x: number}, q: &'a {x: number}) -> &'a {x: number} { return p }`)
	require.Empty(t, errs)
	require.Equal(t, "fn <'a>(p: &'a {x: number}, q: &'a {x: number}) -> &'a {x: number}", values["f"])
}

// A borrow of a value type has nothing to point at. `&number` wraps a primitive, which
// is excluded from RefInner, so lowering reports it as an unsupported feature rather than
// fabricating a borrow over a non-borrowable type.
func TestInferBorrowOfNonBorrowableRejected(t *testing.T) {
	_, _, errs := inferSource(t, `fn f(p: &number) -> number { return 0 }`)
	require.Equal(t, []string{"1:9-1:16: Unsupported: borrow of a non-borrowable type"}, messagesWithSpan(t, errs))
}

// --- PR 4: member reads borrow the receiver ---

// A member read off an OWNED receiver yields the field's owned value, not a
// receiver-bounded borrow, so the field can be moved out of the object (PR 7).
// Here `pair.a` returns as the owned `{id: number}` and moves out of the frame,
// where a borrow of a frame-local would be rejected as not living long enough. A
// borrowed receiver still yields a borrow; the tests below assert that path.
func TestInferOwnedReceiverFieldReadIsOwned(t *testing.T) {
	src := `fn f() -> {id: number} {
  val pair = {a: {id: 1}, b: {id: 2}}
  return pair.a
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn () -> {id: number}", values["f"])
}

// A borrow of a field that escapes carries the receiver's borrow lifetime through.
// The receiver is `&mut`, so the field is borrowed as `&mut p.a`.
func TestInferMemberReadEscapingBorrowsReceiver(t *testing.T) {
	src := `fn f(p: &mut {a: {x: number}}) -> &mut {x: number} {
  return &mut p.a
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(p: &'a mut {a: {x: number}}) -> &'a mut {x: number}",
		values["f"])
}

// A member read consumed inside the body leaves the receiver lifetime free,
// so D4's display-time elision drops it from the rendered signature. `&mut p.a`
// borrows inside the body, but the binding `q` never escapes, so
// the param's borrow lifetime does not need to be named.
func TestInferMemberReadLocalElidesLifetime(t *testing.T) {
	src := `fn f(p: &mut {a: {x: number}}) -> undefined {
  val q = &mut p.a
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: &mut {a: {x: number}}) -> undefined", values["f"])
}

// A field whose static type is itself an immutable borrow reads through as
// the same borrow rather than nesting under the receiver's lifetime. The
// flat copy-out keeps reads of `&T` fields from producing `& &T` types,
// setting up PR 9's nested-borrow normalization. Here `obj.a: &{x: number}`
// reads back as a `&'a {x: number}` at the field's own annotation-minted
// lifetime, not a depth-two borrow over the receiver.
func TestInferMemberReadFlatBorrowOfRefField(t *testing.T) {
	src := `fn f(obj: {a: &{x: number}}) -> &{x: number} {
  return obj.a
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(obj: {a: &'a {x: number}}) -> &'a {x: number}",
		values["f"])
}

// A `&mut` field falls through fieldReadBorrow's no-wrap branch, so the read
// returns the field's mutable borrow at the field's own lifetime rather than
// nesting under the receiver's. The TypeVar result var coalesces to the
// concrete field type, and the function returns that `&mut` borrow at the
// annotation-minted lifetime. Aliasing exclusivity on the surviving mut
// borrow needs the move-engine work in PR 6, and PR 9 normalizes the
// otherwise uninhabitable `&mut &mut` shape.
func TestInferMemberReadOfMutBorrowField(t *testing.T) {
	src := `fn f(p: {a: &mut {x: number}}) -> &mut {x: number} {
  return p.a
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(p: {a: &'a mut {x: number}}) -> &'a mut {x: number}",
		values["f"])
}

// A primitive field stays a value, since `PrimType` is not a `RefInner`. The
// PR 4 wrap is skipped and the read returns the primitive directly. This is
// the same shape pre-PR-4 returned. Pinning it here guards against the wrap
// firing on non-borrowable fields and tripping the bare<:RefType escape
// guard when the field flows into a primitive sink.
func TestInferMemberReadPrimitiveStaysValue(t *testing.T) {
	src := `fn f(p: &mut {x: number}) -> number {
  return p.x
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: &mut {x: number}) -> number", values["f"])
}

// An explicit `&obj.f` shares the receiver-bounded lifetime of the implicit
// read. PR 4 routes a `&`-of-MemberExpr through inferBorrowOfMember, which
// produces a `&` borrow at the receiver lifetime. This matches the shape the
// implicit read produces, with no extra wrapping. Both the param and the
// return render at the receiver's named lifetime.
func TestInferExplicitBorrowOfMemberSharesLifetime(t *testing.T) {
	src := `fn f(obj: &mut {a: {x: number}, b: {y: number}}) -> &{y: number} {
  return &obj.b
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(obj: &'a mut {a: {x: number}, b: {y: number}}) -> &'a {y: number}",
		values["f"])
}

// An explicit `&mut obj.g` mutably borrows the field at the receiver's
// lifetime when the receiver supports a mutable view. The receiver is an
// owned-mut object, so the mut requirement lowers via the RefType <: RefType
// rule. The partial-moves work in PR 7 adds path-granular tracking that
// leaves a disjoint sibling such as `obj.a` independently usable. This test
// asserts the typing rule only.
func TestInferExplicitMutBorrowOfMemberAcceptsMutReceiver(t *testing.T) {
	src := `fn f(obj: &mut {a: {x: number}, b: {y: number}}) -> &mut {y: number} {
  return &mut obj.b
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(obj: &'a mut {a: {x: number}, b: {y: number}}) -> &'a mut {y: number}",
		values["f"])
}

// An explicit `&mut obj.f` on an immutable receiver is rejected: the mut
// requirement lowers to `mut {f: T, ...}`, and an immutable receiver cannot
// fill the mutable destination. This is the same mutability gate inferMemberAssign
// imposes for a field write `obj.f = v`, surfacing here at the explicit mut
// borrow.
func TestInferExplicitMutBorrowOfMemberOnImmutableRejected(t *testing.T) {
	src := `fn f(obj: &{a: {x: number}}) -> &mut {x: number} {
  return &mut obj.a
}`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"1:11-1:28: cannot constrain immutable object <: mutable object",
	}, messagesWithSpan(t, errs))
}

// TestInferMemberReadInferredReceiverUnchanged covers a member read off a usage-inferred
// receiver. A usage-inferred receiver is an un-annotated param whose shape the body's uses
// determine. The wrap fires only off a concrete ObjectType carrier, so a TypeVar carrier
// returns the field's result var directly. The param closes to its inferred object shape. A
// call passing `{x: 5}` gets the field's primitive type `5` back rather than a borrow.
func TestInferMemberReadInferredReceiverUnchanged(t *testing.T) {
	t.Run("the read borrows through the param", func(t *testing.T) {
		values, _, errs := inferSource(t, "fn f(p) { return p.x }")
		require.Empty(t, errs)
		require.Equal(t, "fn <T0, 'a>(p: &'a {x: T0}) -> &'a T0", values["f"])
	})

	// `f` is declared with the signature "the read borrows through the param" asserts.
	t.Run("a call returns the field's primitive type", func(t *testing.T) {
		values, _, errs := inferSource(t, "declare fn f<T0, 'a>(p: &'a {x: T0}) -> &'a T0\nval r = f({x: 5})")
		require.Empty(t, errs)
		require.Equal(t, "5", values["r"])
	})
}

// `&mut obj["foo"]` for a reference-shaped field matches the dot form. The
// constant-string index access is the bracket form of dot access, so the
// dispatch in inferBorrow routes it through inferBorrowOfMember and lifts
// the receiver's borrow lifetime onto the mutable result. Without the
// IndexExpr branch the operand types as an immutable wrap that the outer
// `&mut` cannot upgrade.
func TestInferExplicitMutBorrowOfConstIndexAcceptsMutReceiver(t *testing.T) {
	src := `fn f(obj: &mut {a: {x: number}, b: {y: number}}) -> &mut {y: number} {
  return &mut obj["b"]
}`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t,
		"fn <'a>(obj: &'a mut {a: {x: number}, b: {y: number}}) -> &'a mut {y: number}",
		values["f"])
}
