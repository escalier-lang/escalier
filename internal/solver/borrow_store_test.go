package solver

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestCallStoreEdge covers the borrow edge a call records when its signature stores an
// argument-borrow into another argument. The signature spells the store by sharing one
// lifetime between the stored argument and a position inside the target's referent, so
//
//	declare fn store<'a, 'b>(target: &'b mut {peer: &'a mut B}, item: &'a mut B)
//
// says item lands at target.peer. `store(&mut a, &mut b)` then puts the borrow of b at
// `a.peer`, the same place `val a = {peer: &mut b}` puts it.
//
// Each case declares its own `store`. 'a ties item to target's peer field, 'b is the spare
// field's own lifetime, and 'c is target's own borrow lifetime, so only peer takes the
// stored borrow and spare is a sibling position the store must miss.
//
// The store is observed by storing the target's borrowed field into a parameter's field, moving
// the local, and then reading the parameter. The store takes a loan of every local the stored
// value borrows, held by the parameter while the body reads it. The move happens before that
// read, so it conflicts with the loan and the diagnostic names what the call aliased.
// Each case builds its target's fields from parameter borrows, so the store call is the only
// source of a loan of a local.
func TestCallStoreEdge(t *testing.T) {
	tests := map[string]struct {
		src   string
		want  []string
		types map[string]string
	}{
		// The call is the only thing that aliases a to b, and storing a.peer into out carries
		// that borrow into the caller's object. Without the store edge the store into `out` finds
		// no borrow under [peer], takes no loan of b, and the move reports nothing.
		"StoredBorrowReachesTheCaller": {
			src: `
				declare fn store<'a, 'b, 'c>(
					target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined

				val build = fn (mut p: {value: number}, mut q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p, spare: &mut q}
					store(&mut a, &mut b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"12:14-12:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined",
			},
		},
		// The edge lands at [peer], so returning the disjoint [spare] field follows no edge
		// and reports nothing. This is what the store's field path buys over attributing the
		// borrow to the whole target.
		"StoredBorrowDoesNotEscapeThroughDisjointField": {
			src: `
				declare fn store<'a, 'b, 'c>(
					target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined

				fn build(mut p: {value: number}, mut q: {value: number}) -> &mut {value: number} {
					val mut b = {value: 2}
					val mut a = {peer: &mut p, spare: &mut q}
					store(&mut a, &mut b)
					return a.spare
				}
			`,
			want: nil,
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}) -> &mut {value: number}",
			},
		},
		// The target's own place prefixes the store's field path, so storing into a field of
		// the target records the edge at `[inner, peer]` and a store of that nested field into
		// `out` follows it.
		"StoreThroughTargetFieldPlace": {
			src: `
				declare fn store<'a, 'b, 'c>(
					target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined

				val build = fn (mut p: {value: number}, mut q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {inner: {peer: &mut p, spare: &mut q}}
					store(&mut a.inner, &mut b)
					out.slot = a.inner.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"12:14-12:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined",
			},
		},
		// Passing a to a consuming parameter carries the stored borrow into the callee. F2
		// moves a and copies the borrow of b it holds, so b stays usable after the move.
		"StoredBorrowIsCoMovedWithItsCarrier": {
			src: `
				declare fn store<'a, 'b, 'c>(
					target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined
				declare fn take(mut x: {peer: &mut {value: number}, spare: &mut {value: number}}) -> undefined

				fn build(mut p: {value: number}, mut q: {value: number}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p, spare: &mut q}
					store(&mut a, &mut b)
					take(a)
					val y = b
				}
			`,
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"take":  "fn (x: {peer: &mut {value: number}, spare: &mut {value: number}}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}) -> undefined",
			},
		},
		// DISABLED until #1263. The store aliases a.peer to b, so the returned tuple hands the
		// caller two mutable paths to one object. That is the shape a GC'd target makes unsafe,
		// and nothing reports it. The wording and span below are a guess at what the
		// exclusivity pass in #794 will produce; confirm both when re-enabling.
		/*
			"TwoMutablePathsEscape": {
				src: `
					declare fn store<'a, 'b, 'c>(
						target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
						item: &'a mut {value: number},
					) -> undefined

					fn build(mut p: {value: number}, mut q: {value: number}) -> [&mut {value: number}, &mut {value: number}] {
						val mut b = {value: 2}
						val mut a = {peer: &mut p, spare: &mut q}
						store(&mut a, &mut b)
						return [a.peer, &mut b]
					}
				`,
				want: []string{"11:22-11:28: cannot borrow 'b' as mutable more than once at a time"},
				types: map[string]string{
					"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
						"item: &'a mut {value: number}) -> undefined",
					"build": "fn (p: {value: number}, q: {value: number}) " +
						"-> [&mut {value: number}, &mut {value: number}]",
				},
			},
		*/
		// Storing a borrow of a parameter records no edge: a parameter's lifetime is the
		// caller's and already outlives the frame, so it is not a local that can dangle.
		"StoredParamBorrowIsExempt": {
			src: `
				declare fn store<'a, 'b, 'c>(
					target: &'c mut {peer: &'a mut {value: number}, spare: &'b mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined

				fn build(mut p: {value: number}, mut q: {value: number}, mut r: {value: number}) -> &mut {value: number} {
					val mut a = {peer: &mut p, spare: &mut q}
					store(&mut a, &mut r)
					return a.peer
				}
			`,
			want: nil,
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}, spare: &mut {value: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}, r: {value: number}) " +
					"-> &mut {value: number}",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
			require.Equal(t, tc.types, values)
		})
	}
}

// TestCallStoreEdgePositions covers the store positions inside a target's referent that are
// not a named object field, and the argument forms a place is read off. A store into a
// parameter's field holds a loan of the local it reaches, so a move of that local afterwards
// reports.
func TestCallStoreEdgePositions(t *testing.T) {
	tests := map[string]struct {
		src   string
		want  []string
		types map[string]string
	}{
		// A tuple element contributes no field segment, so a store into one lands at the tuple
		// itself. Passing the whole tuple to a consuming call carries the borrow of b into the
		// callee, which L1 accepts, since nothing in the frame uses b afterwards. a is a tuple of
		// one element, so neither `store` nor `build` can add a second borrow to it. `take`'s
		// signature gives the element no `'static` lifetime, so `take` cannot keep the borrow past
		// the call.
		"StoreIntoTupleElement": {
			src: `
				declare fn store<'a, 'c>(
					target: &'c mut [&'a mut {value: number}],
					item: &'a mut {value: number},
				) -> undefined
				declare fn take(x: [&mut {value: number}]) -> undefined
				val build = fn (mut p: {value: number}) -> undefined {
					val mut b = {value: 2}
					val mut a = [&mut p]
					store(&mut a, &mut b)
					take(a)
				}
			`,
			want: nil,
			types: map[string]string{
				"store": "fn <'a>(target: &mut [&'a mut {value: number}], item: &'a mut {value: number}) -> undefined",
				"take":  "fn (x: [&mut {value: number}]) -> undefined",
				"build": "fn (p: {value: number}) -> undefined",
			},
		},
		// A `take` whose element is `'static` keeps the borrow of b that the `store` put in a. That
		// borrow is live for the rest of `build`, so the later immutable borrow of b breaks E2.
		"StoreIntoTupleElementTheCalleeKeeps": {
			src: `
				declare fn store<'a, 'c>(
					target: &'c mut [&'a mut {value: number}],
					item: &'a mut {value: number},
				) -> undefined
				declare fn take(x: [&'static mut {value: number}]) -> undefined
				val build = fn (mut p: {value: number}) -> undefined {
					val mut b = {value: 2}
					val mut a = [&mut p]
					store(&mut a, &mut b)
					take(a)
					val c = &b
				}
			`,
			want: []string{"12:14-12:16: cannot borrow 'b' as immutable while it is borrowed as mutable"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut [&'a mut {value: number}], item: &'a mut {value: number}) -> undefined",
				"take":  "fn (x: [&'static mut {value: number}]) -> undefined",
				"build": "fn (p: {value: number}) -> undefined",
			},
		},
		// A class type argument is not addressable as a field either, so a store into a
		// borrowed `Box<&'a mut B>` field lands at that field and a flow-out of it follows the
		// edge. This is the shape a borrow-holding container takes.
		"StoreIntoClassTypeArgument": {
			src: `
				class Box<T> { value: T }
				declare fn store<'a, 'c, 'd>(
					target: &'c mut {box: &'d mut Box<&'a mut {value: number}>},
					item: &'a mut {value: number},
				) -> undefined
				val build = fn <'s>(mut seeded: Box<&'s mut {value: number}>, out: &mut {slot: &mut Box<&'s mut {value: number}>}) -> undefined {
					val mut b = {value: 2}
					val mut a = {box: &mut seeded}
					store(&mut a, &mut b)
					out.slot = a.box
					val y = b
					val z = out
				}
			`,
			want: []string{"12:14-12:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"Box":   "{new <T>(value: T) -> Box<T>}",
				"store": "fn <'a>(target: &mut {box: &mut Box<&'a mut {value: number}>}, item: &'a mut {value: number}) -> undefined",
				"build": "fn <'a>(seeded: Box<&'a mut {value: number}>, out: &mut {slot: &mut Box<&'a mut {value: number}>}) -> undefined",
			},
		},
		// An alias is transparent, so a target's referent written under an alias name is
		// searched the way the object the alias names is.
		"StoreThroughAliasedReferent": {
			src: `
				type Holder<'a> = {peer: &'a mut {value: number}}
				declare fn store<'a, 'c>(target: &'c mut Holder<'a>, item: &'a mut {value: number}) -> undefined
				val build = fn (mut p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					store(&mut a, &mut b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"9:14-9:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut Holder<'a>, item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined",
			},
		},
		// The stored argument's own outer lifetime is not the only one that counts: a lifetime
		// nested inside its referent names data the callee holds just as much, so sharing that
		// one with the target is a store too.
		"StoreOfNestedArgumentLifetime": {
			src: `
				declare fn store<'a, 'c, 'd>(
					target: &'c mut {peer: &'a mut {value: number}},
					item: &'d {inner: &'a mut {value: number}},
				) -> undefined
				val build = fn (mut p: {value: number}, mut q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {inner: &mut q}
					val mut a = {peer: &mut p}
					store(&mut a, &b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"11:14-11:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}}, item: &{inner: &'a mut {value: number}}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined",
			},
		},
		// A union member holds a borrow the whole union exposes, so a store into one is found
		// at the union's own path. The two constrain errors are unrelated to the store. The
		// target is a `&mut` to the container, which makes its `peer` field read-write and so
		// invariant. Invariance runs the comparison in both directions, and the reverse one has
		// to hold against every arm rather than picking the one that fits. The same signature
		// without the outer `&mut` selects the matching arm and reports nothing.
		//
		// Their spans point at a `number` on the declaration line and a `number` on the `build`
		// line, neither of which is the `store` call between them. #1481 covers that.
		"StoreIntoUnionMember": {
			src: `
				declare fn store<'a, 'c>(
					target: &'c mut {peer: &'a mut {value: number} | &'a mut {other: number}},
					item: &'a mut {value: number},
				) -> undefined
				val build = fn (mut p: {value: number}, out: &mut {slot: &mut {value: number} | &mut {other: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					store(&mut a, &mut b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"6:36-6:42: object is missing property: value", "3:71-3:77: object has extra property: other", "11:14-11:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number} | &'a mut {other: number}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, out: &mut {slot: &mut {value: number} | &mut {other: number}}) -> undefined",
			},
		},
		// An argument that builds its carrier inline names no place, so the referents come
		// from the borrows the carrier holds rather than from the argument's own place.
		"StoreOfInlineCarrierArgument": {
			src: `
				declare fn store<'a, 'c, 'd>(
					target: &'c mut {peer: &'a mut {value: number}},
					item: &'d {inner: &'a mut {value: number}},
				) -> undefined
				val build = fn (mut p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					store(&mut a, &{inner: &mut b})
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"11:14-11:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a mut {value: number}}, item: &{inner: &'a mut {value: number}}) -> undefined",
				"build": "fn (p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined",
			},
		},
		// An index signature names no single field, so a store into one lands at the object
		// holding it, covering every key it admits rather than one.
		"StoreIntoIndexSignature": {
			src: `
				declare fn store<'a, 'c, 'd>(
					target: &'c mut {peers: &'d mut {[key: string]?: &'a mut {value: number}}},
					item: &'a mut {value: number},
				) -> undefined
				val build = fn <'s>(mut seeded: {[key: string]?: &'s mut {value: number}}, out: &mut {slot: &mut {[key: string]?: &'s mut {value: number}}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peers: &mut seeded}
					store(&mut a, &mut b)
					out.slot = a.peers
					val y = b
					val z = out
				}
			`,
			want: []string{"11:14-11:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peers: &mut {[key: string]?: &'a mut {value: number}}}, " +
					"item: &'a mut {value: number}) -> undefined",
				"build": "fn <'a>(seeded: {[key: string]?: &'a mut {value: number}}, " +
					"out: &mut {slot: &mut {[key: string]?: &'a mut {value: number}}}) -> undefined",
			},
		},
		// An immutable borrow is stored the way a mutable one is, so the item's local leaves
		// through the target just the same.
		"ImmutableBorrowArgumentIsStored": {
			src: `
				declare fn store<'a, 'c>(
					target: &'c mut {peer: &'a {value: number}},
					item: &'a {value: number},
				) -> undefined
				val build = fn (p: {value: number}, out: &mut {slot: &{value: number}}) -> undefined {
					val b = {value: 2}
					val mut a = {peer: &p}
					store(&mut a, &b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want: []string{"11:14-11:15: cannot move 'b' while it is borrowed"},
			types: map[string]string{
				"store": "fn <'a>(target: &mut {peer: &'a {value: number}}, item: &'a {value: number}) -> undefined",
				"build": "fn (p: {value: number}, out: &mut {slot: &{value: number}}) -> undefined",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
			require.Equal(t, tc.types, values)
		})
	}
}

// TestCallStoreEdgePayloadPositions covers the three payload positions that hold a borrow
// without naming a field: an array element, a promise's resolved value, and a generator's
// yield. Each stores at the container holding it, so the store lands at the tuple slot the
// payload sits in. Passing that tuple to a consuming call carries the borrow of b into the
// callee, which L1 accepts, since nothing in the frame uses b afterwards.
func TestCallStoreEdgePayloadPositions(t *testing.T) {
	tests := map[string]struct {
		payload  string
		declared string
	}{
		"ArrayElement":   {payload: "Array<&'a mut {value: number}>", declared: "Array<&mut {value: number}>"},
		"PromiseValue":   {payload: "Promise<&'a mut {value: number}>", declared: "Promise<&mut {value: number}>"},
		"GeneratorYield": {payload: "Generator<&'a mut {value: number}, undefined, undefined>", declared: "Generator<&mut {value: number}, undefined, undefined>"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			src := fmt.Sprintf(`
				declare fn store<'a, 'c>(
					target: &'c mut [%s],
					item: &'a mut {value: number},
				) -> undefined
				declare fn take(x: [%s]) -> undefined
				fn build(seeded: %s) {
					val mut b = {value: 2}
					val mut a = [seeded]
					store(&mut a, &mut b)
					take(a)
				}
			`, tc.payload, tc.declared, tc.declared)
			_, _, errs := inferSource(t, src)
			require.Empty(t, messagesWithSpan(t, errs))
		})
	}
}

// TestMethodCallStoreEdge covers a store declared by a METHOD's signature. freezeClassBody
// coalesces each member's signature into the class body, so the store is recorded only
// because a lifetime written at two borrows survives that pass. A method whose signature
// elided its lifetimes would leave the two sides of the store sharing nothing the recorder
// can match.
//
// The receiver is not a store target here. memberValue strips the `self` param off the
// signature it hands the call, so only a method's explicit parameters reach the recorder.
func TestMethodCallStoreEdge(t *testing.T) {
	const decls = `
		class Store {
			tag: number,
			put<'a, 'b>(
				&self,
				target: &'b mut {peer: &'a mut {value: number}},
				item: &'a mut {value: number},
			) -> undefined {
				target.peer = item
			},
		}
	`
	storeTypes := map[string]string{
		"Store": "{new (tag: number) -> Store}",
	}
	withTypes := func(build string) map[string]string {
		out := map[string]string{"build": build}
		for name, ty := range storeTypes {
			out[name] = ty
		}
		return out
	}

	tests := map[string]struct {
		src   string
		want  []string
		types map[string]string
	}{
		// The method call is the only thing that aliases `a` to b, so storing `a.peer` out takes
		// the loan of b it would take for the equivalent free function.
		"MethodStoreReachesTheCaller": {
			src: decls + `
				fn build(s: Store, mut p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					s.put(&mut a, &mut b)
					out.slot = a.peer
					val y = b
					val z = out
				}
			`,
			want:  []string{"18:14-18:15: cannot move 'b' while it is borrowed"},
			types: withTypes("fn (s: Store, p: {value: number}, out: &mut {slot: &mut {value: number}}) -> undefined"),
		},
		// Dropping the call isolates its effect: with no edge from a to b, the same return
		// reports nothing.
		"NoMethodCallNoEdge": {
			src: decls + `
				fn build(s: Store, mut p: {value: number}) -> &mut {value: number} {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					return a.peer
				}
			`,
			want:  nil,
			types: withTypes("fn (s: Store, p: {value: number}) -> &mut {value: number}"),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
			require.Equal(t, tc.types, values)
		})
	}
}

// TestCallStoreEdgeOwnedSource covers a store whose source parameter is owned. The argument is
// moved, and the borrows it holds live on in the target for as long as the target is used.
func TestCallStoreEdgeOwnedSource(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"ATypeParameter": {
			src: `
				declare fn put<T>(a: &mut {v: T}, b: T) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					put(&mut a, &o)
					o.x = 2
					return a.v.x
				}
			`,
			want: []string{"8:6-8:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ATypeParameterAfterTheLastUse": {
			src: `
				declare fn put<T>(a: &mut {v: T}, b: T) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					put(&mut a, &o)
					o.x = 2
					return s.x
				}
			`,
		},
		"AnUnrelatedTypeParameter": {
			src: `
				declare fn put<T, U>(a: &mut {v: T}, b: U) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					put(&mut a, &o)
					o.x = 2
					return a.v.x
				}
			`,
		},
		"AValueType": {
			src: `
				declare fn put<T>(a: &mut {v: T}, b: T) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a = {v: 1}
					put(&mut a, o.x)
					o.x = 2
					return a.v
				}
			`,
		},
		"AnOwnedObject": {
			src: `
				declare fn put<'a>(a: &mut {v: &'a {x: number}}, b: {v: &'a {x: number}}) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					put(&mut a, {v: &o})
					o.x = 2
					return a.v.x
				}
			`,
			want: []string{"8:6-8:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"ARestParameter": {
			src: `
				declare fn put<T>(a: &mut {v: T}, ...b: Array<T>) -> undefined
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					put(&mut a, &s, &o)
					o.x = 2
					return a.v.x
				}
			`,
			want: []string{"8:6-8:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AGenericClassMethod": {
			src: `
				class Box<T> {
					v: T,
					constructor(&mut self, v: T) { self.v = v },
					set(&mut self, x: T) -> undefined { self.v = x },
				}
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut b = Box(&s)
					b.set(&o)
					o.x = 2
					return b.v.x
				}
			`,
			want: []string{"12:6-12:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AnOwnedReceiver": {
			src: `
				class Box<T> {
					v: T,
					constructor(&mut self, v: T) { self.v = v },
					moveInto(self, out: &mut {v: T}) -> undefined { out.v = self.v },
				}
				fn g() -> number {
					val mut o = {x: 1}
					val s = {x: 1}
					val mut a: {v: &{x: number}} = {v: &s}
					Box(&o).moveInto(&mut a)
					o.x = 2
					return a.v.x
				}
			`,
			want: []string{"12:6-12:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// TestCallStoreEdgeNonStores covers the signatures that share a lifetime without declaring a
// store, so the call records nothing and the locals it borrows stay free. Each pairs with a
// case in TestCallStoreEdge that does record an edge on the same source shape.
func TestCallStoreEdgeNonStores(t *testing.T) {
	tests := map[string]struct {
		src   string
		want  []string
		types map[string]string
	}{
		// Two parameters sharing one lifetime at their outermost position declare no store:
		// the borrows share a region, and neither referent is reachable through the other.
		"SiblingBorrowsRecordNoEdge": {
			src: `
				declare fn pair<'a>(x: &'a mut {value: number}, y: &'a mut {value: number}) -> undefined
				declare fn take(mut x: {peer: &mut {value: number}}) -> undefined
				val build = fn (mut p: {value: number}) -> undefined {
					val mut b = {value: 2}
					val mut c = {value: 3}
					val mut a = {peer: &mut p}
					pair(&mut b, &mut c)
					take(a)
					val y = b
				}
			`,
			want: nil,
			types: map[string]string{
				"pair":  "fn <'a>(x: &'a mut {value: number}, y: &'a mut {value: number}) -> undefined",
				"take":  "fn (x: {peer: &mut {value: number}}) -> undefined",
				"build": "fn (p: {value: number}) -> undefined",
			},
		},
		// A shared-borrow target takes no write, so a lifetime occurring inside it declares
		// no store and the call records nothing.
		"SharedBorrowTargetRecordsNoEdge": {
			src: `
				declare fn read<'a, 'b>(
					target: &'b {peer: &'a mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined
				fn build(mut p: {value: number}) -> &mut {value: number} {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					read(&a, &mut b)
					return a.peer
				}
			`,
			want: nil,
			types: map[string]string{
				"read":  "fn <'a>(target: &{peer: &'a mut {value: number}}, item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}) -> &mut {value: number}",
			},
		},
		// An alias reference carries its lifetime arguments and its expansion carries them
		// again, at the field paths they really sit at. Only the expansion counts, so the
		// store lands at [peer] alone and returning the disjoint [spare] field is clean.
		// Counting the reference's arguments too would put a second edge at the alias's own
		// path, which every field of the target sits under.
		"AliasArgumentsDoNotWidenTheStorePath": {
			src: `
				type Holder<'a, 'b> = {peer: &'a mut {value: number}, spare: &'b mut {value: number}}
				declare fn store<'a, 'b, 'c>(
					target: &'c mut Holder<'a, 'b>,
					item: &'a mut {value: number},
				) -> undefined
				fn build(mut p: {value: number}, mut q: {value: number}) -> &mut {value: number} {
					val mut b = {value: 2}
					val mut a = {peer: &mut p, spare: &mut q}
					store(&mut a, &mut b)
					return a.spare
				}
			`,
			want: nil,
			types: map[string]string{
				"store": "fn <'a, 'b>(target: &mut Holder<'a, 'b>, item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}, q: {value: number}) -> &mut {value: number}",
			},
		},
		// An alias re-nested inside itself is two different types, so both levels expand and
		// the store lands at the borrow's real path, [deep, inner, inner]. Returning the
		// sibling [deep, inner, tag] follows no edge. Stopping at the first repeat of the
		// alias NAME would put the store one level short, at [deep, inner], which sits above
		// the returned field and would report a borrow that is not there.
		"RenestedAliasKeepsTheFullStorePath": {
			src: `
				type W<T> = {inner: T, tag: number}
				declare fn store<'a, 'c>(
					target: &'c mut {deep: W<W<&'a mut {value: number}>>},
					item: &'a mut {value: number},
				) -> undefined
				fn build(mut p: {value: number}) -> number {
					val mut b = {value: 2}
					val mut a = {deep: {inner: {inner: &mut p, tag: 1}, tag: 0}}
					store(&mut a, &mut b)
					return a.deep.inner.tag
				}
			`,
			want: nil,
			types: map[string]string{
				"store": "fn <'a>(target: &mut {deep: W<W<&'a mut {value: number}>>}, item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}) -> number",
			},
		},
		// An owned target is moved into the callee rather than written through, so a lifetime
		// occurring inside it declares no store either.
		"OwnedTargetRecordsNoEdge": {
			src: `
				declare fn keep<'a>(
					mut target: {peer: &'a mut {value: number}},
					item: &'a mut {value: number},
				) -> undefined
				val build = fn (mut p: {value: number}) -> undefined {
					val mut b = {value: 2}
					val mut a = {peer: &mut p}
					keep(a, &mut b)
					val y = b
				}
			`,
			want: nil,
			types: map[string]string{
				"keep":  "fn <'a>(target: {peer: &'a mut {value: number}}, item: &'a mut {value: number}) -> undefined",
				"build": "fn (p: {value: number}) -> undefined",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, errs := inferSource(t, tc.src)
			require.Equal(t, tc.want, messagesWithSpan(t, errs))
			require.Equal(t, tc.types, values)
		})
	}
}

// TestCallStoreEdgeAliasChainTerminates asserts the node budget the lifetime walk runs under.
// The signature below names a chain of aliases where each body names the next one twice, so
// its field paths number 2^depth. Without the budget the walk enumerates all of them and the
// call takes minutes; with it the walk stops early, and the store at the chain's leaf is
// still found because the first path to reach it does so within budget.
//
// The observable is the loan the store records. The target holds it while the body reads the
// target, so moving the stored local between the call and that read reports against it.
func TestCallStoreEdgeAliasChainTerminates(t *testing.T) {
	const depth = 16
	var b strings.Builder
	for i := 1; i < depth; i++ {
		fmt.Fprintf(&b, "type A%d<'a> = {x: A%d<'a>, y: A%d<'a>}\n", i, i+1, i+1)
	}
	fmt.Fprintf(&b, "type A%d<'a> = {peer: &'a mut {value: number}}\n", depth)
	b.WriteString("declare fn store<'a, 'c>(target: &'c mut A1<'a>, item: &'a mut {value: number}) -> undefined\n")
	b.WriteString("fn build(t: &mut A1<'static>) -> undefined {\n")
	b.WriteString("\tval mut b = {value: 2}\n")
	b.WriteString("\tstore(t, &mut b)\n")
	b.WriteString("\tval y = b\n")
	b.WriteString("\tval z = t\n")
	b.WriteString("}\n")

	// Parsing stays on the test goroutine, since parseModule asserts through require and a
	// failed assertion off the test goroutine would surface as this test's timeout instead of
	// as the parse error it is. Only inference, the step the budget bounds, runs detached.
	module := parseModule(t, b.String())
	done := make(chan []SolverError, 1)
	go func() {
		_, _, errs := inferModule(module)
		done <- errs
	}()
	select {
	case errs := <-done:
		require.Equal(t, []string{
			"21:10-21:11: cannot move 'b' while it is borrowed",
		}, messagesWithSpan(t, errs))
	case <-time.After(30 * time.Second):
		t.Fatal("inference did not finish: the lifetime walk did not stay within its node budget")
	}
}

// TestCallStoreEdgeTruncatedWalkStaysSound covers what a walk records once it spends its
// alias depth. The borrow sits deeper in the chain than maxAliasExpansionDepth reaches, so
// the exact field path is unknown. Recording no store would drop the escape that borrow
// raises, so the store lands at the whole target, which every field read through it follows.
//
// The observable is the loan the store records. The target holds it while the body reads the
// target, so moving the stored local between the call and that read reports against it.
func TestCallStoreEdgeTruncatedWalkStaysSound(t *testing.T) {
	// One alias per level, each naming the next, with the borrow past maxAliasExpansionDepth.
	depth := maxAliasExpansionDepth * 2
	var b strings.Builder
	for i := 1; i < depth; i++ {
		fmt.Fprintf(&b, "type A%d<'a> = {x: A%d<'a>}\n", i, i+1)
	}
	fmt.Fprintf(&b, "type A%d<'a> = {peer: &'a mut {value: number}}\n", depth)
	b.WriteString("declare fn store<'a, 'c>(target: &'c mut A1<'a>, item: &'a mut {value: number}) -> undefined\n")
	b.WriteString("fn build(t: &mut A1<'static>) -> undefined {\n")
	b.WriteString("\tval mut b = {value: 2}\n")
	b.WriteString("\tstore(t, &mut b)\n")
	b.WriteString("\tval y = b\n")
	b.WriteString("\tval z = t\n")
	b.WriteString("}\n")

	_, _, errs := inferSource(t, b.String())
	require.Equal(t, []string{
		"21:10-21:11: cannot move 'b' while it is borrowed",
	}, messagesWithSpan(t, errs))
}
