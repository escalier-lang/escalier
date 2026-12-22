package solver

import (
	"fmt"
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// --- PR 13: deep, uniform `mut` and `readonly` ---

// `mut` is deep: every nested layer becomes writable, so `p.a.x = 5` is legal
// through `mut p: {a: {x}}` and `p: &mut {a: {x}}`.
func TestDeepMutEnablesNestedWrite(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "owned mut, one level",
			src:  "fn f(mut p: {a: {x: number}}) -> undefined { p.a.x = 5 }",
			want: "fn (p: {a: {x: number}}) -> undefined",
		},
		{
			name: "borrowed &mut, one level",
			src:  "fn f(p: &mut {a: {x: number}}) -> undefined { p.a.x = 5 }",
			want: "fn (p: &mut {a: {x: number}}) -> undefined",
		},
		{
			name: "owned mut, three levels",
			src:  "fn f(mut p: {a: {b: {c: number}}}) -> undefined { p.a.b.c = 5 }",
			want: "fn (p: {a: {b: {c: number}}}) -> undefined",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Empty(t, errs)
			require.Equal(t, tc.want, values["f"])
		})
	}
}

// An immutable binding or borrow stays immutable end to end, so a nested write through
// either an immutable owned binding or a `&` borrow receiver is rejected.
func TestImmutableAnnotationRejectsNestedWrite(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"owned immutable", "fn f(p: {a: {x: number}}) -> undefined { p.a.x = 5 }", "1:42-1:51: cannot mutate 'p' because its binding is immutable; declare it as `mut p`"},
		{"immutable borrow", "fn f(p: &{a: {x: number}}) -> undefined { p.a.x = 5 }", "1:43-1:52: cannot constrain immutable object <: mutable object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src)
			// The inner field-read result is a fresh variable; the message resolves it
			// to its concrete bound so it reads `object`, not an internal `t{N}`.
			require.Equal(t, []string{tc.want}, messagesWithSpan(t, errs))
		})
	}
}

// A fully fresh literal fills a `val mut` binding's annotation at every level. The
// binding holds the mutability, so its type is the annotation as written.
func TestDeepMutLowersFreshLiteral(t *testing.T) {
	values, _, errs := inferSource(t, `val mut w: {a: {b: {c: number}}} = {a: {b: {c: 0}}}`)
	require.Empty(t, errs)
	require.Equal(t, "{a: {b: {c: number}}}", values["w"])
}

// A nested `mut` field or element is rejected, as T3 states: the binding that owns the
// value decides each owned layer's mutability. The error blames the `mut` keyword, and the
// annotation recovers to the type it wraps so the binding still resolves.
func TestNestedMutFieldAnnotationRejected(t *testing.T) {
	t.Run("object", func(t *testing.T) {
		values, _, errs := inferSource(t, `val mut w: {a: mut {x: number}} = {a: {x: 0}}`)
		require.Equal(t, []string{"1:16-1:19: " + ownedMutTypeMsg}, messagesWithSpan(t, errs))
		require.Equal(t, "{a: {x: number}}", values["w"])
	})
	t.Run("tuple", func(t *testing.T) {
		values, _, errs := inferSource(t, `val mut w: [mut {x: number}] = [{x: 0}]`)
		require.Equal(t, []string{"1:13-1:16: " + ownedMutTypeMsg}, messagesWithSpan(t, errs))
		require.Equal(t, "[{x: number}]", values["w"])
	})
}

// `readonly` rejects `obj.a = …` even on an owned-mutable enclosing object.
func TestReadonlyRejectsFieldReassignment(t *testing.T) {
	_, _, errs := inferSource(t, "fn f(mut obj: {readonly a: number}) -> undefined { obj.a = 5 }")
	require.Equal(t, []string{"1:52-1:57: cannot assign to 'a' because it is a readonly property"}, messagesWithSpan(t, errs))
}

// `readonly` forbids reassigning the field but not mutating through it: `obj.a.b
// = 5` checks while `obj.a = …` is rejected.
func TestReadonlyPermitsValueMutationButNotReassignment(t *testing.T) {
	t.Run("mutate the value", func(t *testing.T) {
		values, _, errs := inferSource(t, "fn f(mut obj: {readonly a: {b: number}}) -> undefined { obj.a.b = 5 }")
		require.Empty(t, errs)
		require.Equal(t, "fn (obj: {readonly a: {b: number}}) -> undefined", values["f"])
	})
	t.Run("reassign the field", func(t *testing.T) {
		_, _, errs := inferSource(t, "fn f(mut obj: {readonly a: {b: number}}) -> undefined { obj.a = {b: 9} }")
		require.Equal(t, []string{"1:57-1:62: cannot assign to 'a' because it is a readonly property"}, messagesWithSpan(t, errs))
	})
}

// An explicit `&obj.f` on a borrow field flows the field's own borrow through
// rather than re-anchoring to the receiver, matching the implicit-read path.
func TestExplicitBorrowOfBorrowFieldFlowsFieldLifetime(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected string
	}{
		{
			name:     "ImmutableBorrowField",
			src:      "fn f(obj: {a: &{x: number}}) { return &obj.a }",
			expected: "fn <'a>(obj: {a: &'a {x: number}}) -> &'a {x: number}",
		},
		{
			// An immutable borrow of the field lends its referent immutably, whatever
			// borrow the field holds.
			name:     "MutableBorrowField",
			src:      "fn f(obj: {a: &mut {x: number}}) { return &obj.a }",
			expected: "fn <'a>(obj: {a: &'a mut {x: number}}) -> &'a {x: number}",
		},
		{
			// A borrow of a field the body has just written takes the field's declared lifetime,
			// so the borrow written into the field has to outlive it.
			name:     "FieldWrittenBeforeItIsBorrowed",
			src:      "fn f(mut obj: {a: &{x: number}}, q: &{x: number}) { obj.a = q\n return &obj.a }",
			expected: "fn <'a, 'b: 'a>(obj: {a: &'a {x: number}}, q: &'b {x: number}) -> &'a {x: number}",
		},
		{
			name:     "MutableBorrowOfMutableBorrowField",
			src:      "fn f(mut obj: {a: &mut {x: number}}) { return &mut obj.a }",
			expected: "fn <'a>(obj: {a: &'a mut {x: number}}) -> &'a mut {x: number}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, errs)
			require.Equal(t, tt.expected, values["f"])
		})
	}
}

// TestBorrowOfBorrowFieldAgainstWrittenReturn covers a borrow of a field that holds a
// borrow, checked against a written return type. Each source writes the return type the
// checker infers for it unannotated, so it checks clean.
func TestBorrowOfBorrowFieldAgainstWrittenReturn(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected []string
	}{
		{
			name: "ElidedLifetime",
			src:  "fn f(obj: {a: &{x: number}}) -> &{x: number} { return &obj.a }",
		},
		{
			name: "NamedLifetime",
			src:  "fn f<'a>(obj: {a: &'a {x: number}}) -> &'a {x: number} { return &obj.a }",
		},
		{
			name: "ThroughBorrowedReceiver",
			src:  "fn f<'a>(obj: &{a: &'a {x: number}}) -> &'a {x: number} { return &obj.a }",
		},
		{
			name: "ImmutableBorrowOfMutableBorrowField",
			src:  "fn f(obj: {a: &mut {x: number}}) -> &{x: number} { return &obj.a }",
		},
		{
			name: "MutableBorrowOfMutableBorrowField",
			src:  "fn f(mut obj: {a: &mut {x: number}}) -> &mut {x: number} { return &mut obj.a }",
		},
		{
			name: "MutableBorrowOfImmutableBorrowField",
			src:  "fn f(mut obj: {a: &{x: number}}) -> undefined { val r = &mut obj.a }",
			expected: []string{
				"1:19-1:31: cannot constrain immutable object <: mutable object",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.expected, messagesWithSpan(t, errs))
		})
	}
}

// Borrowing a field of a deep-mut container with `&mut obj.a` yields a clean
// `&mut {x: number}`: the deep-mut read view of `a` off the mutable receiver is a
// mutable borrow of its bare inner. Routing the read through the fresh check var
// instead would let the co-occurrence pass widen it to a union and strip the borrow.
func TestExplicitBorrowOfDeepMutFieldPeels(t *testing.T) {
	src := "fn f(mut p: {a: {x: number}}) -> &mut {x: number} { return &mut p.a }"
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: {a: {x: number}}) -> &mut {x: number}", values["f"])
}

// A readonly source field can't fill a writable target field, but the reverse is
// fine. A readonly target supports only the covariant read view, so a wider
// source can fill it through width subtyping.
func TestReadonlySubtypingFlowsThroughCallAndReturn(t *testing.T) {
	t.Run("call: readonly source into writable param", func(t *testing.T) {
		src := `fn sink(o: &mut {a: number}) -> undefined {}
fn f(mut obj: {readonly a: number}) -> undefined { sink(&mut obj) }`
		_, _, errs := inferSource(t, src)
		require.Equal(t, []string{"2:57-2:65: readonly field 'a' cannot satisfy a writable field requirement"}, messagesWithSpan(t, errs))
	})
	t.Run("binding: readonly source into a `val mut` binding", func(t *testing.T) {
		src := "fn f(obj: {readonly a: number}) -> undefined { val mut r: {a: number} = obj }"
		_, _, errs := inferSource(t, src)
		require.Equal(t, []string{"1:73-1:76: readonly field 'a' cannot satisfy a writable field requirement"}, messagesWithSpan(t, errs))
	})
	t.Run("call: writable source into readonly param is fine", func(t *testing.T) {
		src := `fn sink(o: &mut {readonly a: number}) -> undefined {}
fn f(mut obj: {a: number}) -> undefined { sink(&mut obj) }`
		_, _, errs := inferSource(t, src)
		require.Empty(t, errs)
	})
	t.Run("call: wider source field fills inexact readonly target", func(t *testing.T) {
		// The write-back is skipped for readonly targets, so width subtyping accepts.
		src := `fn sink(o: &mut {readonly a: {x: number, ...}}) -> undefined {}
fn f(mut obj: {a: {x: number, y: number}}) -> undefined { sink(&mut obj) }`
		_, _, errs := inferSource(t, src)
		require.Empty(t, errs)
	})
}

// A `mut` field annotation such as `{a: mut {x}}` is rejected, and interior mutability is the
// mechanism for a field writable through an immutable owner (#618). The annotation reports
// OwnedMutTypeError and recovers to the bare `{a: {x}}`, so the body's write through the
// immutable binding then fails on its own.
func TestOwnedMutFieldAnnotationRejected(t *testing.T) {
	src := "fn f(p: {a: mut {x: number}}) -> undefined { p.a.x = 5 }"
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{
		"1:13-1:16: " + ownedMutTypeMsg,
		"1:46-1:55: cannot mutate 'p' because its binding is immutable; declare it as `mut p`",
	}, messagesWithSpan(t, errs))
}

// Chained reads through three deep-mut layers stay mutable, so a depth-3 write
// checks.
func TestDeepMutChainedReadsAllowDeepWrite(t *testing.T) {
	src := "fn f(mut p: {a: {b: {c: number}}}) -> undefined { p.a.b.c = 5 }"
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (p: {a: {b: {c: number}}}) -> undefined", values["f"])
}

// A readonly field on an immutable container still reports the readonly error,
// not the immutable-receiver one.
func TestReadonlyFieldOnImmutableContainerStillRejectsWrite(t *testing.T) {
	src := "fn f(p: {readonly a: number}) -> undefined { p.a = 5 }"
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{"1:46-1:49: cannot assign to 'a' because it is a readonly property"}, messagesWithSpan(t, errs))
}

// A fresh tuple literal fills a `val mut` binding's annotation the same way.
func TestDeepMutLowersFreshTupleLiteral(t *testing.T) {
	values, _, errs := inferSource(t, "val mut w: [number, {x: number}] = [1, {x: 0}]")
	require.Empty(t, errs)
	require.Equal(t, "[number, {x: number}]", values["w"])
}

// A readonly field's value is still deep-mutable, so multiple writes through it
// check independently.
func TestReadonlyFieldValueIsDeepMutable(t *testing.T) {
	src := `fn f(mut obj: {readonly a: {x: number, y: number}}) -> undefined { obj.a.x = 5
 obj.a.y = 6 }`
	values, _, errs := inferSource(t, src)
	require.Empty(t, errs)
	require.Equal(t, "fn (obj: {readonly a: {x: number, y: number}}) -> undefined", values["f"])
}

// `readonly a: number` round-trips through the printer.
func TestReadonlyRendersOnReadField(t *testing.T) {
	values, _, errs := inferSource(t, "fn f(obj: {readonly a: number}) -> number { return obj.a }")
	require.Empty(t, errs)
	require.Equal(t, "fn (obj: {readonly a: number}) -> number", values["f"])
}

// --- PR 14: lazy deep-mut representation ---

// Under the lazy form (PR 14), the mut-context flag pins a nested field invariant
// inside a mutable wrapper. A field whose type is a strict subtype of the target's
// field passes the covariant read view but fails the contravariant write view, so a
// `{a: {x: number}}` value cannot fill a `&mut {a: {x: number | string}}` destination —
// the same invariance the eager per-cell `mut` lowering produced.
func TestLazyDeepMutPinsNestedFieldInvariant(t *testing.T) {
	src := `fn sink(q: &mut {a: {x: number | string}}) -> undefined {}
fn f(mut p: {a: {x: number}}) -> undefined { sink(&mut p) }`
	_, _, errs := inferSource(t, src)
	require.Equal(t, []string{"2:51-2:57: cannot constrain string <: number"}, messagesWithSpan(t, errs))
}

// The same shapes under an immutable wrapper are covariant, so the strict-subtype
// field is accepted through ordinary width/depth subtyping. This is the contrast
// that the mut-context flag draws: invariant inside a mutable wrapper, covariant
// outside one.
func TestImmutableWrapperKeepsNestedFieldCovariant(t *testing.T) {
	src := `fn sink(q: {a: {x: number | string}}) -> undefined {}
fn f(p: {a: {x: number}}) -> undefined { sink(p) }`
	_, _, errs := inferSource(t, src)
	require.Empty(t, errs)
}

// --- #779: no owned-mutable field inside a non-mut container ---

// A `&`/`&mut` borrow field inside a non-mut container stays legal: it references
// external storage, not an interior owned-mutable cell, so #779 leaves it alone.
func TestBorrowFieldInImmutableContainerIsLegal(t *testing.T) {
	t.Run("shared borrow field", func(t *testing.T) {
		values, _, errs := inferSource(t, "fn f(p: {a: &{x: number}}) -> &{x: number} { return p.a }")
		require.Empty(t, errs)
		require.Equal(t, "fn <'a>(p: {a: &'a {x: number}}) -> &'a {x: number}", values["f"])
	})
	t.Run("mutable borrow field", func(t *testing.T) {
		values, _, errs := inferSource(t, "fn f(p: {a: &mut {x: number}}) -> undefined { p.a.x = 5 }")
		require.Empty(t, errs)
		require.Equal(t, "fn (p: {a: &mut {x: number}}) -> undefined", values["f"])
	})
}

// A nested write through an unannotated `mut` parameter infers the parameter's whole shape,
// and its displayed signature is a valid annotation. A caller passing exactly that displayed
// type is accepted, so what inference prints can always be written back.
func TestNestedWriteInfersMutContainerAndRoundTrips(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "one level",
			src:  "fn foo(mut obj: {p: {x: number}}) { obj.p.x = 5 }",
			want: "fn (obj: {p: {x: number}}) -> undefined",
		},
		{
			name: "three levels",
			src:  "fn foo(mut obj: {a: {b: {c: number}}}) { obj.a.b.c = 5 }",
			want: "fn (obj: {a: {b: {c: number}}}) -> undefined",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Empty(t, errs)
			require.Equal(t, tc.want, values["foo"])
		})
	}

	// Re-feeding the displayed type as a caller's annotation type-checks, so the
	// signature genuinely round-trips. This case infers `foo` and calls it in one source,
	// since the property it tests is that the inferred `foo` accepts its own displayed type.
	// A declared `foo` would accept that type by construction.
	t.Run("round-trip caller", func(t *testing.T) {
		src := `fn foo(mut obj: {p: {x: number}}) { obj.p.x = 5 }
fn caller(a: {p: {x: number}}) -> undefined { foo(a) }`
		_, _, errs := inferSource(t, src)
		require.Empty(t, errs)
	})
}

// --- #617: receiver mutability reaches a field through every receiver shape ---

// mutReceiverCarriers is the five ways a source can name the receiver a nested write goes
// through. Each entry builds a program writing `c.inner.n = 1` through a receiver whose
// mutability the caller picks, so one table exercises the mutable and immutable halves of
// the same rule.
//
// An inline object annotation and a `mut self` receiver already carried mutability into a
// field. An alias, an interface, and a class instance did not: an alias failed the object
// assertion in fieldReadBorrow, and a class field never reached that function at all.
var mutReceiverCarriers = []struct {
	name string
	// binding is the receiver's name.
	binding string
	// src takes the receiver's mutability, `mut ` or empty.
	src func(mutability string) string
}{
	{
		name:    "inline object annotation",
		binding: "c",
		src: func(m string) string {
			return "fn go(" + m + "c: {inner: {n: number}}) -> number { c.inner.n = 1  return 0 }"
		},
	},
	{
		name:    "type alias to an object",
		binding: "c",
		src: func(m string) string {
			return `
				type Config = {inner: {n: number}}
				fn go(` + m + `c: Config) -> number { c.inner.n = 1  return 0 }`
		},
	},
	{
		name:    "declare interface",
		binding: "c",
		src: func(m string) string {
			return `
				export declare interface Config { inner: {n: number} }
				fn go(` + m + `c: Config) -> number { c.inner.n = 1  return 0 }`
		},
	},
	{
		name:    "class instance",
		binding: "b",
		src: func(m string) string {
			return `
				class Box {
					inner: {n: number},
					constructor(&mut self, inner: {n: number}) { self.inner = inner },
				}
				fn go(` + m + `b: Box) -> number { b.inner.n = 1  return 0 }`
		},
	},
	{
		name:    "class body through the receiver",
		binding: "self",
		src: func(m string) string {
			return `
				class Box {
					inner: {n: number},
					constructor(&mut self, inner: {n: number}) { self.inner = inner },
					grow(` + m + `self) { self.inner.n = 1 },
				}`
		},
	},
}

// A `mut` receiver lends its mutability to a field, so a write through that field is
// legal however the receiver's type is spelled.
func TestMutReceiverReachesAFieldThroughEveryCarrier(t *testing.T) {
	for _, tc := range mutReceiverCarriers {
		t.Run(tc.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src("mut "))
			require.Empty(t, messagesWithSpan(t, errs))
		})
	}
}

// An immutable receiver lends nothing, so the same write is rejected. This is the half
// that makes the rule a permission rather than a default.
func TestImmutableReceiverRejectsAFieldWriteThroughEveryCarrier(t *testing.T) {
	for _, tc := range mutReceiverCarriers {
		t.Run(tc.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tc.src(""))
			want := fmt.Sprintf("cannot mutate '%s' because its binding is immutable; declare it as `mut %s`", tc.binding, tc.binding)
			require.Equal(t, []string{want}, errorMessagesOf(errs))
		})
	}
}

// Mutability carries through each link of a chained read, not just the first, so
// `c.a.b.n = 1` is legal through a `mut` receiver and rejected through an immutable one.
func TestMutReceiverReachesAChainedField(t *testing.T) {
	const src = `
		class Inner {
			b: {n: number},
			constructor(&mut self, b: {n: number}) { self.b = b },
		}
		type Outer = {a: Inner}
		fn go(%sc: Outer) -> number { c.a.b.n = 1  return 0 }`
	t.Run("mut receiver", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, "mut "))
		require.Empty(t, messagesWithSpan(t, errs))
	})
	t.Run("immutable receiver", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, ""))
		require.Equal(t,
			[]string{"cannot mutate 'c' because its binding is immutable; declare it as `mut c`"},
			errorMessagesOf(errs))
	})
}

// A class field cannot ask for its own mutability with `mut`, since the binding that owns
// the instance decides it for every owned layer. The annotation is rejected and recovers to
// the bare field, so the write through it follows the receiver's binding.
func TestAMutClassFieldIsRejected(t *testing.T) {
	const src = `
		class Cell { n: number }
		class Holder { readonly inner: mut Cell }
		fn poke(%sh: Holder) -> number { h.inner.n = 1  return 0 }`
	const rejected = "3:34-3:37: " + ownedMutTypeMsg
	t.Run("a `mut` receiver writes through the field", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, "mut "))
		require.Equal(t, []string{rejected}, messagesWithSpan(t, errs))
	})
	t.Run("an immutable receiver does not", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, ""))
		require.Equal(t, []string{
			rejected,
			"4:34-4:47: cannot mutate 'h' because its binding is immutable; declare it as `mut h`",
		}, messagesWithSpan(t, errs))
	})
}

// Routing a class field read through the structural path keeps what the projected-member
// path did for it: the field's type still resolves at the instance's type arguments, and a
// field no class in the chain declares still reports the miss.
func TestAClassFieldReadKeepsItsProjectionAndItsMiss(t *testing.T) {
	t.Run("a generic field projects to the instance's argument", func(t *testing.T) {
		values, _, errs := inferSource(t, `
			class Box<T> {
				inner: T,
				constructor(&mut self, inner: T) { self.inner = inner },
			}
			val b = Box({n: 1})
			val r = b.inner`)
		require.Empty(t, messagesWithSpan(t, errs))
		require.Equal(t, "{n: 1}", values["r"])
	})
	t.Run("an inherited field reads through a subclass", func(t *testing.T) {
		values, _, errs := inferSource(t, `
			class Animal {
				name: string,
				constructor(&mut self, name: string) { self.name = name },
			}
			class Dog extends Animal {
				constructor(&mut self, name: string) { super(name) },
			}
			val d = Dog("rex")
			val r = d.name`)
		require.Empty(t, messagesWithSpan(t, errs))
		require.Equal(t, "string", values["r"])
	})
	t.Run("a field no class declares still reports", func(t *testing.T) {
		_, _, errs := inferSource(t, `
			class Box {
				n: number,
				constructor(&mut self, n: number) { self.n = n },
			}
			val b = Box(1)
			val r = b.nope`)
		require.Equal(t,
			[]string{"object is missing property: nope"},
			errorMessagesOf(errs))
	})
}

// --- #1558: a `mut self` member needs a mutable receiver ---

// A method declaring `mut self` needs mutable access to the instance, and the receiver it
// is reached through decides whether there is any. The check runs on an instance reached
// from outside the class as much as on the `self` a body reads, so `c.bump()` and
// `self.bump()` answer the same way for the same receiver.
func TestMutSelfMethodNeedsAMutableReceiver(t *testing.T) {
	const items = `
		class Items {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			bump(&mut self) { self.n = 1 },
			read(&self) -> number { return self.n },
		}
`
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "a `mut` parameter lends",
			src:  items + `fn go(mut i: Items) -> number { i.bump()  return 0 }`,
		},
		{
			name: "an immutable parameter does not",
			src:  items + `fn go(i: Items) -> number { i.bump()  return 0 }`,
			errs: []string{"cannot mutate 'i' because its binding is immutable; declare it as `mut i`"},
		},
		{
			name: "a plain method needs nothing",
			src:  items + `fn go(i: Items) -> number { return i.read() }`,
		},
		{
			name: "a `val mut` binding of a constructor call lends",
			src:  items + `fn go() -> number { val mut i = Items(1)  i.bump()  return 0 }`,
		},
		{
			name: "a plain `val` binding of the same call does not",
			src:  items + `fn go() -> number { val i = Items(1)  i.bump()  return 0 }`,
			errs: []string{"cannot mutate 'i' because its binding is immutable; declare it as `val mut i`"},
		},
		{
			name: "a `mut` receiver lends through a field",
			src: items + `
				class Config {
					items: Items,
					constructor(&mut self, items: Items) { self.items = items },
				}
				fn go(mut c: Config) -> number { c.items.bump()  return 0 }`,
		},
		{
			name: "an immutable receiver does not lend through a field",
			src: items + `
				class Config {
					items: Items,
					constructor(&mut self, items: Items) { self.items = items },
				}
				fn go(c: Config) -> number { c.items.bump()  return 0 }`,
			errs: []string{"cannot mutate 'c' because its binding is immutable; declare it as `mut c`"},
		},
		{
			name: "`mut self` inside a body lends to a field's method",
			src: items + `
				class Sub {
					it: Items,
					constructor(&mut self, it: Items) { self.it = it },
					go(&mut self) { self.it.bump() },
				}`,
		},
		{
			name: "plain `self` inside a body does not",
			src: items + `
				class Sub {
					it: Items,
					constructor(&mut self, it: Items) { self.it = it },
					go(&self) { self.it.bump() },
				}`,
			errs: []string{"cannot constrain immutable Items <: mutable Items"},
		},
		{
			name: "an inherited `mut self` method is checked at the subclass",
			src: `
				class Base {
					n: number,
					constructor(&mut self, n: number) { self.n = n },
					bump(&mut self) -> undefined { self.n = 1 },
				}
				class Derived extends Base {
					constructor(&mut self) { super(0) },
				}
				fn go(d: Derived) -> number { d.bump()  return 0 }`,
			errs: []string{"cannot mutate 'd' because its binding is immutable; declare it as `mut d`"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
				return
			}
			require.Equal(t, tt.errs, errorMessagesOf(errs))
		})
	}
}

// Every arm of an overloaded `mut self` method needs the same mutable receiver, since the
// arms share one member and the check reads the receiver before an arm is chosen.
func TestOverloadedMutSelfMethodNeedsAMutableReceiver(t *testing.T) {
	const src = `
		class C {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			f(&mut self, x: number) -> number { return x },
			f(&mut self, x: string) -> string { return x },
		}
		val %s c = C(0)
		val r = c.f(1)
	`
	t.Run("a `val mut` receiver lends", func(t *testing.T) {
		values, _, errs := inferSource(t, fmt.Sprintf(src, "mut"))
		require.Empty(t, messagesWithSpan(t, errs))
		require.Equal(t, "number", values["r"])
	})
	t.Run("a plain `val` receiver does not", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, ""))
		require.Equal(t,
			[]string{"cannot mutate 'c' because its binding is immutable; declare it as `val mut c`"},
			errorMessagesOf(errs))
	})
}

// An owned return type means the caller holds the only reference to the result, so a
// `val mut` binding of a call binds the returned value itself, under the name the callee's
// return type spells. A borrow return says the opposite, since the callee kept the value and
// lent it, so the binding keeps the borrow.
//
// The result reaches the binding as a variable carrying the return among its lower bounds,
// so the borrow test runs at every level of that walk. Peeling the reference first would
// read `&Counter` as an owned `Counter` and hand the binding exclusive mutable access to a
// value someone else still holds.
func TestValMutUpgradesAnOwnedCallResult(t *testing.T) {
	const counter = `
		class Counter {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			bump(&mut self) { self.n = 1 },
		}
`
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "a constructor call",
			src:  counter + "val mut d = Counter(0)",
			want: "Counter",
		},
		{
			name: "a declared function returning an owned instance",
			src:  counter + "declare fn shared() -> Counter\nval mut d = shared()",
			want: "Counter",
		},
		{
			name: "a factory returning a fresh instance",
			src:  counter + "fn make() -> Counter { return Counter(0) }\nval mut d = make()",
			want: "Counter",
		},
		{
			name: "a static factory",
			src:  counter + "class F { static of() -> Counter { return Counter(0) }, }\nval mut d = F.of()",
			want: "Counter",
		},
		{
			name: "an owned object return",
			src:  "declare fn obj() -> {x: number}\nval mut d = obj()",
			want: "{x: number}",
		},
		{
			name: "an owned tuple return",
			src:  "declare fn tup() -> [number, number]\nval mut d = tup()",
			want: "[number, number]",
		},
		{
			name: "an immutable borrow return keeps its borrow",
			src:  counter + "declare fn peek() -> &Counter\nval mut d = peek()",
			want: "&Counter",
		},
		{
			name: "a mutable borrow return keeps its borrow",
			src:  counter + "declare fn peek() -> &mut Counter\nval mut d = peek()",
			want: "&mut Counter",
		},
		{
			name: "a primitive return has nothing to make mutable",
			src:  "declare fn num() -> number\nval mut d = num()",
			want: "number",
		},
		{
			name: "a plain `val` binding",
			src:  counter + "declare fn shared() -> Counter\nval d = shared()",
			want: "Counter",
		},
		{
			// An interface and an alias name what their body names, so the decision follows
			// the chain and the handle is what the binding renders under.
			name: "an interface return",
			src:  "export declare interface I { n: number }\ndeclare fn make() -> I\nval mut d = make()",
			want: "I",
		},
		{
			name: "an alias return",
			src:  "type A = {n: number}\ndeclare fn make() -> A\nval mut d = make()",
			want: "A",
		},
		{
			name: "an alias chain two deep",
			src:  "type A0 = {n: number}\ntype A1 = A0\ndeclare fn make() -> A1\nval mut d = make()",
			want: "A1",
		},
		{
			name: "an alias naming a primitive has nothing to make mutable",
			src:  "type N = number\ndeclare fn make() -> N\nval mut d = make()",
			want: "N",
		},
		{
			name: "a borrow return reached through an alias keeps its borrow",
			src:  "type A = {n: number}\ndeclare fn make() -> &A\nval mut d = make()",
			want: "&A",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, values["d"])
		})
	}
}

// An owned call result moves into a `mut` destination the same way a fresh literal does, so
// an annotated `val mut d: C = f()` takes it as `val mut d = f()` does. The destinations
// covered are a declaration's annotation, a `mut` parameter, and a reassignment. A borrow
// return is not owned, and a module-level variable is never consumed, so both are rejected.
func TestOwnedCallResultFlowsIntoAMutDestination(t *testing.T) {
	const counter = `
		class Counter {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			bump(&mut self) -> undefined { self.n = 1 },
		}
		declare fn shared() -> Counter
`
	tests := []struct {
		name    string
		src     string
		wantErr string // "" ⇒ expect no error
	}{
		{
			name: "a constructor call into an annotated binding",
			src:  counter + "fn go() -> undefined { val mut d: Counter = Counter(0)\nd.bump() }",
		},
		{
			name: "a declared function into an annotated binding",
			src:  counter + "fn go() -> undefined { val mut d: Counter = shared()\nd.bump() }",
		},
		{
			name: "a module-level annotated binding",
			src:  counter + "val mut d: Counter = shared()",
		},
		{
			name: "an owned object into an annotated binding",
			src:  "declare fn obj() -> {x: number}\nfn go() -> undefined { val mut d: {x: number} = obj()\nd.x = 2 }",
		},
		{
			name: "an owned object into a wider annotated binding",
			src:  "declare fn obj() -> {x: number}\nfn go() -> undefined { val mut d: {x: number | string} = obj()\nd.x = \"s\" }",
		},
		{
			name: "a call into a `mut` parameter",
			src:  counter + "fn take(mut c: Counter) -> undefined { c.bump() }\nfn go() -> undefined { take(shared()) }",
		},
		{
			name: "a call reassigned into a `mut` binding",
			src:  counter + "fn go() -> undefined { var mut d = Counter(0)\nd = shared()\nd.bump() }",
		},
		{
			name: "a call returned through an owned return annotation",
			src:  counter + "fn make() -> Counter { return shared() }",
		},
		{
			name:    "a borrow return into an annotated binding",
			src:     counter + "declare fn peek() -> &Counter\nval mut d: Counter = peek()",
			wantErr: "cannot use borrowed &Counter as owned Counter",
		},
		{
			name:    "a variable into an annotated binding",
			src:     counter + "declare val c: Counter\nval mut d: Counter = c",
			wantErr: "cannot move module-level value 'c' into a `mut` binding, since the module keeps it. Borrow it with `&c`",
		},
		{
			// The binding owns the value it moves in, so a field the callee typed narrower
			// widens to the annotation like any other owned flow. `g`'s signature has the form
			// TestInferReturnOfLiteralIsOwned asserts for an unannotated callee.
			name: "a narrower field from a call widens into the annotation",
			src:  "declare fn g() -> {a: 1}\nval mut d: {a: number} = g()",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.wantErr == "" {
				require.Empty(t, errorMessagesOf(errs))
				return
			}
			require.Equal(t, []string{tt.wantErr}, errorMessagesOf(errs))
		})
	}
}

// TestInferReturnOfLiteralIsOwned asserts that a function returning an object literal, with no
// written return type, infers an owned return. TestOwnedCallResultFlowsIntoAMutDestination
// moves a call to a callee with that signature into a `mut` binding.
func TestInferReturnOfLiteralIsOwned(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "an object literal",
			src:  "fn make() -> {p: 1} { return {p: 1} }",
			want: "fn () -> {p: 1}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, errs)
			require.Equal(t, tt.want, values["make"])
		})
	}
}

// A class instance moves the way an object does, and so does a value whose type is an
// interface or an alias naming one. Moving it out of a place consumes the place, so the move
// may switch the value between immutable and mutable, and a later use of the place is a
// use-after-move. A local bound from a constructor call moves too, though its type is a
// variable bounded by the call's result. An alias naming a primitive copies, and a borrow is
// not owned, so neither moves.
func TestAClassOrAliasValueMovesLikeAnObject(t *testing.T) {
	const counter = `
		class Counter {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			bump(&mut self) { self.n = 1 },
		}
`
	tests := []struct {
		name    string
		src     string
		wantErr string // "" ⇒ expect no error
	}{
		{
			name: "a class parameter into an annotated binding",
			src:  counter + "fn go(c: Counter) { val mut d: Counter = c\nd.bump() }",
		},
		{
			name: "a class parameter into a `val mut` binding",
			src:  counter + "fn go(c: Counter) { val mut d = c\nd.bump() }",
		},
		{
			name: "a local bound from a constructor call into a `val mut` binding",
			src:  counter + "fn go() { val c = Counter(0)\nval mut d = c\nd.bump() }",
		},
		{
			name: "a local bound from a constructor call into an annotated binding",
			src:  counter + "fn go() { val c = Counter(0)\nval mut d: Counter = c\nd.bump() }",
		},
		{
			name: "an interface parameter into a `val mut` binding",
			src:  "export declare interface I { n: number }\nfn go(c: I) -> undefined { val mut d = c\nd.n = 2 }",
		},
		{
			name: "an alias parameter into a `val mut` binding",
			src:  "type A = {n: number}\nfn go(c: A) -> undefined { val mut d = c\nd.n = 2 }",
		},
		{
			name: "an alias naming a primitive copies",
			src:  "type N = number\nfn go(c: N) -> undefined { val d = c\nval e = c + 1 }",
		},
		{
			name:    "a class parameter read after a move",
			src:     counter + "fn go(c: Counter) { val d = c\nval e = c.n }",
			wantErr: "use of moved value 'c'",
		},
		{
			name:    "a class parameter read after passing it to an owned parameter",
			src:     counter + "fn take(c: Counter) {}\nfn go(c: Counter) { take(c)\nval e = c.n }",
			wantErr: "use of moved value 'c'",
		},
		{
			name:    "a local read after it moved into a mutable binding",
			src:     counter + "fn go() { val c = Counter(0)\nval mut d = c\nd.bump()\nval e = c.n }",
			wantErr: "use of moved value 'c'",
		},
		{
			name:    "an alias parameter read after a move",
			src:     "type A = {n: number}\nfn go(c: A) -> undefined { val d = c\nval e = c.n }",
			wantErr: "use of moved value 'c'",
		},
		{
			name:    "a borrow into an annotated binding",
			src:     counter + "fn go(c: &Counter) { val mut d: Counter = c }",
			wantErr: "cannot use borrowed &Counter as owned Counter",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.wantErr == "" {
				require.Empty(t, errorMessagesOf(errs))
				return
			}
			require.Equal(t, []string{tt.wantErr}, errorMessagesOf(errs))
		})
	}
}

// An alias chain is followed to its end. expandAlias unfolds one level, so `type C2 = C1`
// over `type C1 = Config` needs the walk to run twice before the field list appears. Only
// the first hop resolved once, which left a receiver two aliases deep behaving like one of
// unknown shape and losing its mutability.
//
// A cycle cannot reach the walk — the productivity check rejects `type A = A` and the
// mutual pair at the declaration — so the case below asserts that the walk terminates on one
// rather than that it reports.
func TestMutReceiverFollowsAnAliasChain(t *testing.T) {
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "two aliases over an object",
			src: `
				type A0 = {inner: {n: number}}
				type A1 = A0
				fn go(mut c: A1) -> number { c.inner.n = 1  return 0 }`,
		},
		{
			name: "four aliases over an object",
			src: `
				type A0 = {inner: {n: number}}
				type A1 = A0
				type A2 = A1
				type A3 = A2
				fn go(mut c: A3) -> number { c.inner.n = 1  return 0 }`,
		},
		{
			name: "two aliases over an interface",
			src: `
				export declare interface Config { inner: {n: number} }
				type C1 = Config
				type C2 = C1
				fn go(mut c: C2) -> number { c.inner.n = 1  return 0 }`,
		},
		{
			name: "two aliases over a class",
			src: `
				class Box {
					inner: {n: number},
					constructor(&mut self, inner: {n: number}) { self.inner = inner },
				}
				type B1 = Box
				type B2 = B1
				fn go(mut c: B2) -> number { c.inner.n = 1  return 0 }`,
		},
		{
			name: "a generic alias over a generic alias",
			src: `
				type Inner<T> = {inner: T}
				type Holder<T> = Inner<T>
				fn go(mut c: Holder<{n: number}>) -> number { c.inner.n = 1  return 0 }`,
		},
		{
			name: "an immutable receiver still rejects through a chain",
			src: `
				type A0 = {inner: {n: number}}
				type A1 = A0
				fn go(c: A1) -> number { c.inner.n = 1  return 0 }`,
			errs: []string{"cannot mutate 'c' because its binding is immutable; declare it as `mut c`"},
		},
		{
			name: "a self-referential alias is rejected at the declaration",
			src: `
				type A = A
				fn go(mut c: A) -> number { c.inner.n = 1  return 0 }`,
			errs: []string{
				"recursive type alias `A` reaches itself without passing under a type " +
					"constructor, so no lap of the recursion emits any structure and the alias " +
					"names no type; wrap the recursive reference in an object, tuple, or function type",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
				return
			}
			require.Equal(t, tt.errs, errorMessagesOf(errs))
		})
	}
}

// The shape the committed stdlib tree writes: an interface whose field is a generic class
// carrying a `&mut self` mutator. `web:web_rtc` declares
// `certificates?: Array<RTCCertificate>`, and `std:prelude` declares
// `push(&mut self, ...items: Array<T>) -> number`.
//
// `config.certificates.push(cert)` checks two steps at once. The receiver's mutability has
// to reach the field, and the field then has to satisfy `push`'s own `&mut self`. The
// carrier table above only writes a field, so it stops short of the second step.
//
// The receiver is a `&mut` borrow and the argument a `&` one, the borrowed forms a caller
// holding neither value outright would write. `push` takes `item: &T` to match: with an
// owned `item: T` the borrowed argument reports that it does not outlive the parameter,
// which is the borrow checker doing its job and not what this test is about.
//
// `List` stands in for `Array` so the case does not depend on the prelude. The field is
// written without `mut`, the spelling the stdlib uses.
func TestMutSelfMethodOnAGenericFieldOfAnInterface(t *testing.T) {
	const decls = `
		export declare class RTCCertificate { expires: number }
		export declare class List<T> {
			length: number,
			push(&mut self, item: &T) -> number,
			at(&self, index: number) -> T,
		}
		export declare interface RTCConfiguration {
			certificates: List<RTCCertificate>,
		}
`
	const cannotMutate = "cannot constrain immutable List<RTCCertificate> <: mutable List<RTCCertificate>"
	const immutableConfig = "cannot mutate 'config' because its binding is immutable; declare it as `val mut config`"
	tests := []struct {
		name string
		src  string
		errs []string
	}{
		{
			name: "a mutator through a `&mut` receiver",
			src: decls + `fn go(config: &mut RTCConfiguration, cert: &RTCCertificate) -> number {
				return config.certificates.push(cert)
			}`,
		},
		{
			name: "a mutator through a `&` receiver",
			src: decls + `fn go(config: &RTCConfiguration, cert: &RTCCertificate) -> number {
				return config.certificates.push(cert)
			}`,
			errs: []string{cannotMutate},
		},
		{
			name: "a field read through a `&` receiver",
			src:  decls + `fn go(config: &RTCConfiguration) -> number { return config.certificates.length }`,
		},
		{
			name: "a `self` method through a `&` receiver",
			src: decls + `fn go(config: &RTCConfiguration) -> RTCCertificate {
				return config.certificates.at(0)
			}`,
		},
		{
			// The owned counterpart, where the caller holds both values outright rather
			// than borrowing them. `declare fn` is what hands over an owned value today;
			// `declare val` is the direct spelling and reports a missing initializer
			// instead, which is #1260.
			name: "a mutator on an owned `mut` receiver",
			src: decls + `
				declare fn makeConfig() -> RTCConfiguration
				declare fn makeCert() -> RTCCertificate
				fn go() -> number {
					val mut config = makeConfig()
					val cert = makeCert()
					return config.certificates.push(&cert)
				}`,
		},
		{
			name: "a mutator on an owned immutable receiver",
			src: decls + `
				declare fn makeConfig() -> RTCConfiguration
				declare fn makeCert() -> RTCCertificate
				fn go() -> number {
					val config = makeConfig()
					val cert = makeCert()
					return config.certificates.push(&cert)
				}`,
			errs: []string{immutableConfig},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			if tt.errs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
				return
			}
			require.Equal(t, tt.errs, errorMessagesOf(errs))
		})
	}
}

// ownedCarrier's walk guards the current path against a cycle through a variable as well as
// through an alias. The bound graph is built by constraint solving rather than written by
// hand, so it is a graph and not a tree: `v1 <: v2` with `v2 <: v1` walks between the two
// until the stack runs out, which is a fatal error rather than a recoverable panic. The
// skip for a direct `v <: v` edge does not catch that, being one hop shorter.
//
// The guard is path-scoped, so two lower bounds reaching the same variable stay independent.
// These build the shapes directly, since constraint solving is what produces them and the
// source that would is not obvious.
func TestOwnedCarrierGuardsItsWalk(t *testing.T) {
	obj := func() *soltype.ObjectType {
		return &soltype.ObjectType{Elems: []soltype.ObjTypeElem{
			&soltype.PropertyElem{Name: "n", Type: &soltype.PrimType{Prim: soltype.NumPrim}},
		}}
	}
	tests := []struct {
		name string
		// build returns the type to resolve, and whether resolving it should find a value.
		build func(c *checker) (soltype.Type, bool)
	}{
		{
			name: "a two-variable cycle declines",
			build: func(c *checker) (soltype.Type, bool) {
				v1, v2 := c.freshAt(0), c.freshAt(0)
				v1.LowerBounds = []soltype.Type{v2}
				v2.LowerBounds = []soltype.Type{v1}
				return v1, false
			},
		},
		{
			name: "a direct self-edge is skipped rather than declining the variable",
			build: func(c *checker) (soltype.Type, bool) {
				v := c.freshAt(0)
				v.LowerBounds = []soltype.Type{v, obj()}
				return v, true
			},
		},
		{
			name: "two bounds reaching one variable still resolve",
			build: func(c *checker) (soltype.Type, bool) {
				inner := c.freshAt(0)
				inner.LowerBounds = []soltype.Type{obj()}
				outer := c.freshAt(0)
				outer.LowerBounds = []soltype.Type{inner, inner}
				return outer, true
			},
		},
		{
			name: "a diamond resolves",
			build: func(c *checker) (soltype.Type, bool) {
				shared := c.freshAt(0)
				shared.LowerBounds = []soltype.Type{obj()}
				left, right := c.freshAt(0), c.freshAt(0)
				left.LowerBounds = []soltype.Type{shared}
				right.LowerBounds = []soltype.Type{shared}
				top := c.freshAt(0)
				top.LowerBounds = []soltype.Type{left, right}
				return top, true
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestChecker()
			ty, wantFound := tt.build(c)
			if wantFound {
				require.NotNil(t, c.ownedCarrier(ty))
				return
			}
			require.Nil(t, c.ownedCarrier(ty))
		})
	}
}

// A `mut self` method is reachable on an owned call result bound with `val mut`. A factory is
// how a class with validation or a private constructor is written, and its result would
// otherwise be unusable.
func TestMutSelfMethodReachableOnAnOwnedCallResult(t *testing.T) {
	const src = `
		class Counter {
			n: number,
			constructor(&mut self, n: number) { self.n = n },
			bump(&mut self) { self.n = 1 },
		}
		fn make() -> Counter { return Counter(0) }
		fn go() -> number { val %s d = make()  d.bump()  return 0 }`
	t.Run("a `val mut` binding reaches it", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, "mut"))
		require.Empty(t, messagesWithSpan(t, errs))
	})
	t.Run("a plain `val` binding does not", func(t *testing.T) {
		_, _, errs := inferSource(t, fmt.Sprintf(src, ""))
		require.Equal(t,
			[]string{"cannot mutate 'd' because its binding is immutable; declare it as `val mut d`"},
			errorMessagesOf(errs))
	})
}
