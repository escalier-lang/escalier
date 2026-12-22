package solver

import (
	"slices"

	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// Probe is the M3 (PR5) speculation journal: it records the mutations a
// tentative inference does so a *discarded* trial leaves no trace. Three kinds of
// mutation are undone:
//
//  1. Bound appends. Every TypeVarType the trial appends a bound to (via
//     addLowerBound/addUpperBound) is recorded once, with its bound-list lengths
//     at first touch (record). The length-snapshot rollback is sound only under
//     one precondition: a journaled var's bound lists are extended by APPEND and
//     never replaced or shortened. Initializing a FRESHLY-minted var's bounds by
//     whole-slice assignment (freshenAbove) is exempt and need not be journaled —
//     a fresh var is unreachable after a Discard (every surviving reference to it
//     rides a journaled append that gets truncated), so it self-rolls-back. What
//     must never happen is whole-slice replacement of a var that has already been
//     recorded under the probe; rollback asserts against that. replaceLowerBound
//     overwrites one element in place and keeps the length, so it registers an
//     onRollback closure that puts the old element back.
//  2. Side-table writes. Writes to the carrier's Info / Prov tables (and the
//     checker's accumulated errs) under the probe register an onRollback closure
//     (the carrier owns those, so it registers the closures — see
//     recordType/recordProv and openProbe's errs snapshot). A discard runs them
//     so no stray node→type / type→origin entry or accumulated diagnostic
//     survives a losing trial.
//  3. The Context's coinductive memo-promotion state. newProbe snapshots
//     Context.shallowestAssumed and Discard puts it back, so the goals a losing trial
//     closed assumptions on never reach the enclosing derivation's promotion check.
//     Unlike the first two this one is a plain snapshot rather than a journal, because
//     the field is a single scalar with no per-entry structure to record.
//
// "Leaves no trace" is scoped to those three: bound mutations, the carrier's
// Info/Prov/errs state, and shallowestAssumed. The fresh-var counter (Context.varCounter) is
// deliberately NOT rewound — IDs are monotonic and never reused, so a discarded
// trial's vars simply leave a gap. Rewinding it would risk handing a live var an
// ID a discarded var still holds; the only visible effect of the gap is raw
// `t{ID}` debug renders, which is a printer concern, not a soundness one.
//
// Probes nest. A committed child hands its rollback obligation up to its parent
// (Commit), so a later parent discard still undoes the committed child's work; a
// top-level commit makes the mutations permanent and drops the journal. The
// active probe lives on *Context (the engine's bound-mutating core is there); the
// push/pop discipline and side-table registration live on the checker carrier
// (openProbe/closeProbe), which owns Info/Prov/errs. PR6 (overloading) is the
// first consumer: each candidate overload is trialled under a probe and the
// losers rolled back.
//
// M4 D1 adds a SECOND bounded sort, LifetimeVar. The probe stays concrete instead
// of abstracting over "things with bound lists". The plan's discarded `Bounded`
// interface would have been that abstraction, but Go can't fit it because the
// truncate methods would be unexported on soltype types. So the probe carries a
// PARALLEL journal of its own: ltEntries, ltTouched, and recordLt. That journal
// follows the same length-snapshot and truncate-on-discard discipline as the
// *TypeVarType path. The cost is two near-identical discard paths. The gain is no
// speculation-only truncate verb on soltype's public surface, and no cross-package
// abstraction.
type Probe struct {
	entries   []probeEntry                  // one per touched type var, in first-touch order
	touched   set.Set[*soltype.TypeVarType] // dedup: a type var is journaled at most once per probe
	ltEntries []ltProbeEntry                // one per touched lifetime var, in first-touch order
	ltTouched set.Set[*soltype.LifetimeVar] // dedup: a lifetime var is journaled at most once per probe
	cleanups  []func()                      // Info / Prov rollback closures, registration order
	parent    *Probe                        // enclosing probe (nil at top level)
	done      bool                          // Commit/Discard are idempotent and mutually exclusive

	// ctx is the Context whose speculation state a discard restores, and
	// prevShallowestAssumed is that Context's shallowestAssumed at the moment this probe
	// opened. A bare &Probe{} leaves ctx nil and simply skips the restore, the same way it
	// lazily creates its touched sets.
	ctx                   *Context
	prevShallowestAssumed int
}

// probeEntry snapshots one variable's bound-list lengths at the moment the probe
// first touched it. A discard truncates LowerBounds/UpperBounds back to these
// lengths, dropping exactly the bounds the trial appended.
type probeEntry struct {
	v         *soltype.TypeVarType
	prevLower int
	prevUpper int
}

// ltProbeEntry is probeEntry for the lifetime sort: it snapshots a LifetimeVar's
// bound-list lengths at first touch so a discard truncates exactly the outlives
// bounds the trial appended.
type ltProbeEntry struct {
	v         *soltype.LifetimeVar
	prevLower int
	prevUpper int
}

// newProbe returns a probe over ctx whose parent is the currently-active probe (or nil).
// touched is lazily created on first use (markTouched), so a probe is usable even
// if built directly as &Probe{} rather than through here.
//
// It snapshots ctx.shallowestAssumed so a discard can put it back — see Discard. Taking the
// snapshot here rather than at each trial site is what makes the restore automatic for every
// trial that runs under a probe.
func newProbe(ctx *Context, parent *Probe) *Probe {
	p := &Probe{ctx: ctx, parent: parent}
	if ctx != nil {
		p.prevShallowestAssumed = ctx.shallowestAssumed
	}
	return p
}

// markTouched adds v to the dedup set, lazily creating the set so a probe built
// as a bare &Probe{} (bypassing newProbe) never writes to a nil map. It returns
// true if v was newly added (the caller should journal it) and false if this
// probe had already seen v.
func (p *Probe) markTouched(v *soltype.TypeVarType) bool {
	if p.touched == nil {
		p.touched = set.NewSet[*soltype.TypeVarType]()
	}
	if p.touched.Contains(v) {
		return false
	}
	p.touched.Add(v)
	return true
}

// record snapshots v's current bound-list lengths the first time this probe sees
// v. It MUST be called before the append that mutates v, so the snapshot captures
// the pre-append lengths; later appends to the same v are no-ops (the lists are
// append-only, so the first snapshot already covers them).
func (p *Probe) record(v *soltype.TypeVarType) {
	if !p.markTouched(v) {
		return
	}
	p.entries = append(p.entries, probeEntry{v: v, prevLower: len(v.LowerBounds), prevUpper: len(v.UpperBounds)})
}

// markLtTouched is markTouched for the lifetime sort: it dedups a LifetimeVar to
// one journal entry per probe, lazily creating the set so a bare &Probe{} never
// writes to a nil map.
func (p *Probe) markLtTouched(v *soltype.LifetimeVar) bool {
	if p.ltTouched == nil {
		p.ltTouched = set.NewSet[*soltype.LifetimeVar]()
	}
	if p.ltTouched.Contains(v) {
		return false
	}
	p.ltTouched.Add(v)
	return true
}

// recordLt is record for the lifetime sort: it snapshots v's bound-list lengths
// the first time this probe sees v, before the append that mutates it.
func (p *Probe) recordLt(v *soltype.LifetimeVar) {
	if !p.markLtTouched(v) {
		return
	}
	p.ltEntries = append(p.ltEntries, ltProbeEntry{v: v, prevLower: len(v.LowerBounds), prevUpper: len(v.UpperBounds)})
}

// onRollback registers a closure to undo a side-table write (Info / Prov) made
// under this probe. A discard runs the closures (see rollback); a commit hands
// them to the parent (or drops them at top level).
func (p *Probe) onRollback(f func()) {
	p.cleanups = append(p.cleanups, f)
}

// rollback reverts every mutation journaled under this probe. Cleanups run before
// bound truncation (side tables first) and in REVERSE registration order (LIFO):
// a single Info/Prov key may be written more than once under the probe, and each
// closure captured that key's prior value at registration time, so only unwinding
// newest-first restores the original value. Entry truncation is reverse for
// symmetry only — touched dedups to one entry per var, so order is moot there.
//
// The truncation asserts the append-only precondition rather than silently
// clamping: a snapshot length above the current list length means a recorded
// var's bound slice was REPLACED or shortened mid-trial (not appended to), which
// would otherwise corrupt the var on rollback. Failing loudly turns that into an
// immediate, located error instead of silent under-constraint.
func (p *Probe) rollback() {
	for i := len(p.cleanups) - 1; i >= 0; i-- {
		p.cleanups[i]()
	}
	for i := len(p.entries) - 1; i >= 0; i-- {
		e := p.entries[i]
		if e.prevLower > len(e.v.LowerBounds) || e.prevUpper > len(e.v.UpperBounds) {
			panic("probe.rollback: a journaled var's bounds were replaced or shortened, not appended — the append-only invariant is violated")
		}
		e.v.LowerBounds = e.v.LowerBounds[:e.prevLower]
		e.v.UpperBounds = e.v.UpperBounds[:e.prevUpper]
	}
	for i := len(p.ltEntries) - 1; i >= 0; i-- {
		e := p.ltEntries[i]
		if e.prevLower > len(e.v.LowerBounds) || e.prevUpper > len(e.v.UpperBounds) {
			panic("probe.rollback: a journaled lifetime var's bounds were replaced or shortened, not appended — the append-only invariant is violated")
		}
		e.v.LowerBounds = e.v.LowerBounds[:e.prevLower]
		e.v.UpperBounds = e.v.UpperBounds[:e.prevUpper]
	}
}

// mutatedBounds reports whether any variable this probe journaled has grown a bound since first
// touch, so a throwaway trial can tell a match that binds a var from one that records nothing.
func (p *Probe) mutatedBounds() bool {
	for _, e := range p.entries {
		if len(e.v.LowerBounds) > e.prevLower || len(e.v.UpperBounds) > e.prevUpper {
			return true
		}
	}
	return p.mutatedLtBounds()
}

// mutatedLtBounds reports whether any lifetime variable this probe journaled has grown a
// bound since first touch.
func (p *Probe) mutatedLtBounds() bool {
	for _, e := range p.ltEntries {
		if len(e.v.LowerBounds) > e.prevLower || len(e.v.UpperBounds) > e.prevUpper {
			return true
		}
	}
	return false
}

// Discard rolls back every mutation journaled under this probe, then restores the
// shallowestAssumed the Context held when the probe opened. A discarded trial is no part of
// the derivation the caller keeps, so the goals it closed coinductive assumptions on must not
// reach the caller's memo-promotion check — see Context.shallowestAssumed. Commit deliberately
// does not restore, since a committed trial IS part of that derivation. A nested commit needs
// no handoff either: this probe's snapshot predates the child entirely, so a later discard here
// still puts back the value from before both.
//
// Idempotent: a second Discard (or a Discard after Commit) is a no-op.
func (p *Probe) Discard() {
	if p.done {
		return
	}
	p.rollback()
	if p.ctx != nil {
		p.ctx.shallowestAssumed = p.prevShallowestAssumed
	}
	p.done = true
}

// Commit keeps this probe's mutations. At top level the mutations become
// permanent and the journal is dropped. With a parent, the rollback obligation is
// handed up so a later parent Discard still undoes this committed child's work:
// each touched var the parent has NOT yet journaled is inherited with the child's
// snapshot (the var's state before any parent-or-child mutation); a var the parent
// already journaled keeps the parent's earlier (≤) snapshot. Cleanups append after
// the parent's so global registration order — and thus the LIFO rollback — is
// preserved. Idempotent and mutually exclusive with Discard.
func (p *Probe) Commit() {
	if p.done {
		return
	}
	p.done = true
	parent := p.parent
	if parent == nil {
		p.entries = nil
		p.ltEntries = nil
		p.cleanups = nil
		return
	}
	for _, e := range p.entries {
		// Inherit the child's snapshot only for a var the parent hasn't journaled;
		// a var the parent already saw keeps the parent's earlier (≤) snapshot.
		if parent.markTouched(e.v) {
			parent.entries = append(parent.entries, e)
		}
	}
	for _, e := range p.ltEntries {
		// Same handoff for the lifetime sort: a lifetime var the parent hasn't
		// journaled is inherited at the child's snapshot.
		if parent.markLtTouched(e.v) {
			parent.ltEntries = append(parent.ltEntries, e)
		}
	}
	parent.cleanups = append(parent.cleanups, p.cleanups...)
	p.entries = nil
	p.ltEntries = nil
	p.cleanups = nil
}

// trialResult is what a speculative constraint run left behind. errs holds its diagnostics, and
// slots the 'static-slot requirements it queued. A discarded probe takes the requirements off
// Context.staticSlots, so a caller that reports the failed trial puts them back with requeue.
type trialResult struct {
	errs  []SolverError
	slots []*staticSlotReq
}

// fits reports whether the trial held with nothing left to decide. A 'static-slot requirement
// counts as a failure, since the trial cannot tell whether it will be met.
func (r trialResult) fits() bool {
	return !hasHardError(r.errs) && len(r.slots) == 0
}

// clean reports whether the trial fits and gave no warning.
func (r trialResult) clean() bool {
	return len(r.errs) == 0 && len(r.slots) == 0
}

// openProbe pushes a fresh probe as the active one and returns it. Pair every
// openProbe with a closeProbe so ctx.probe never dangles.
//
// It also journals the checker's diagnostic lists. errs and staticSlots are append-only,
// so a snapshot of their lengths lets a discarded trial drop whatever it accumulated
// through c.constrain / c.report (a committed probe keeps them). This
// completes the "leaves no trace" guarantee alongside the bound + Info/Prov
// journaling, so a speculative trial may safely route failures through the
// error-accumulating walk, not only the error-returning Constrain.
func (c *checker) openProbe() *Probe {
	p := newProbe(c.ctx, c.ctx.probe)
	c.ctx.probe = p
	mark := c.markDiagnostics()
	p.onRollback(func() { c.dropDiagnosticsSince(mark) })
	return p
}

// diagnosticMark holds the lengths of the checker's diagnostic lists at one moment, errs and
// staticSlots. markDiagnostics takes one.
type diagnosticMark struct{ errs, slots int }

func (c *checker) markDiagnostics() diagnosticMark {
	return diagnosticMark{errs: len(c.errs), slots: len(c.staticSlots)}
}

// dropDiagnosticsSince removes each diagnostic and each 'static-slot requirement recorded
// since mark was taken.
func (c *checker) dropDiagnosticsSince(mark diagnosticMark) {
	c.errs = c.errs[:mark.errs]
	// resolveStaticSlots empties the list, which leaves it shorter than mark when it ran since.
	c.staticSlots = c.staticSlots[:min(mark.slots, len(c.staticSlots))]
}

// trialAndCommit tries each index in order, running its trial under a fresh child probe.
// The first trial that fits, with no fatal error and no 'static-slot requirement, wins. Its
// bound mutations commit, and the method returns (true, winIdx, winErrs, nil), where winIdx
// is the winning member's index and winErrs holds any warnings the winning trial produced.
// Every losing trial rolls back, so it leaves no bound behind. A warning does not count as
// failure, so a branch that succeeds while emitting one still wins. hasHardError draws that
// line.
//
// When no trial wins, the method returns false with winIdx -1 and each trial's result in
// trial order. The caller decides what to do with them. It can promote a shared failure or
// report the last trial's diagnostics. The union-super rule, for example, promotes a
// uniform BorrowEscapeError when every trial reports one.
//
// This is the single path for the speculative candidate trials a subtyping decision runs,
// so the probe push-and-pop discipline lives in one place. Its caller is the normal-form
// layer's constrainImplied, which trials the candidate pairs a meet against a join leaves
// to choose between. Each trial body owns its own coinductive seen clone, since only the caller
// holds the constraint key.
func (c *Context) trialAndCommit(order []int, trial func(idx int) []SolverError) (committed bool, winIdx int, winErrs []SolverError, trials []trialResult) {
	queued := len(c.staticSlots)
	for _, idx := range order {
		p := newProbe(c, c.probe)
		c.probe = p
		result := trialResult{errs: trial(idx)}
		result.slots = slices.Clone(c.staticSlots[queued:])
		c.probe = p.parent
		if result.fits() {
			// Commit keeps the winning trial's bounds, and with them the goals it closed
			// coinductive assumptions on, since the caller keeps that derivation.
			p.Commit()
			return true, idx, result.errs, nil
		}
		// Discard rolls the losing trial's bounds back and restores shallowestAssumed with them,
		// so a rejected trial informs neither the caller's bounds nor its promotion check.
		p.Discard()
		trials = append(trials, result)
	}
	return false, -1, nil, trials
}

// trialMutatesBounds trials sub <: super under a throwaway probe, reporting whether it succeeded
// and whether it recorded a bound, so `5 <: T` gives (true, true) and `5 <: number` (true, false).
func (c *Context) trialMutatesBounds(sub, super soltype.Type, seen *seenPairs, mutCtx bool) (ok, mutated bool) {
	queued := len(c.staticSlots)
	p := newProbe(c, c.probe)
	c.probe = p
	errs := c.constrain(sub, super, seen.Clone(), mutCtx)
	ok = !hasHardError(errs) && len(c.staticSlots) == queued
	mutated = p.mutatedBounds()
	c.probe = p.parent
	p.Discard()
	return ok, mutated
}

// trialBindsWatched trials sub <: super under a throwaway probe, reporting whether it succeeded
// and whether it recorded a bound on any of the watched variables. It is trialMutatesBounds
// narrowed to a chosen set, for a caller that cares which side of the constraint a binding
// landed on rather than whether one happened at all.
//
// The bound lists are read after constrain returns and before the probe rolls them back, the
// same window trialMutatesBounds and trialCaptures read in. The trial is discarded either way,
// so no bound survives on any type the caller handed in.
func (c *Context) trialBindsWatched(sub, super soltype.Type, watch []*soltype.TypeVarType) (ok, bound bool) {
	widths := make([]int, len(watch))
	for i, v := range watch {
		widths[i] = len(v.LowerBounds) + len(v.UpperBounds)
	}
	queued := len(c.staticSlots)
	p := newProbe(c, c.probe)
	c.probe = p
	errs := c.constrain(sub, super, newSeenPairs(), false)
	ok = !hasHardError(errs) && len(c.staticSlots) == queued
	for i, v := range watch {
		if len(v.LowerBounds)+len(v.UpperBounds) != widths[i] {
			bound = true
			break
		}
	}
	c.probe = p.parent
	p.Discard()
	return ok, bound
}

// trialCaptures trials `sub <: super` under a throwaway probe and reports what each variable in vars
// picked up, or ok=false when the trial failed. A conditional's `infer` reduction calls it with one
// fresh variable per `infer` clause standing in the pattern, so the constraint that decides the
// branch is also what infers the captures — the same read constrain performs for any other subtype
// check, rather than a second structural walk that would have to know every type kind.
//
// The bounds are read after constrain returns and before the probe rolls them back, the window
// trialMutatesBounds reads p.mutatedBounds() in. The trial is discarded either way, so no bound
// survives on any type the caller handed in.
func (c *Context) trialCaptures(sub, super soltype.Type, vars []*soltype.TypeVarType, seen *seenPairs) ([]soltype.Type, bool) {
	p := newProbe(c, c.probe)
	c.probe = p
	// A function's lifetime does not decide a branch, so a 'static-slot requirement the trial
	// queues does not fail it.
	ok := !hasHardError(c.constrain(sub, super, seen, false))
	var captured []soltype.Type
	if ok {
		captured = make([]soltype.Type, len(vars))
		for i, v := range vars {
			captured[i] = capturedBound(v)
		}
	}
	c.probe = p.parent
	p.Discard()
	return captured, ok
}

// capturedBound reads the type one `infer` variable was inferred to. A variable in a covariant
// pattern position collects the matched types as lower bounds, so the capture is their union: a name
// written at two tuple positions matched against `[number, string]` captures `number | string`. A
// variable in a contravariant position, such as the parameter of a function pattern, collects upper
// bounds instead, so the capture is their meet. A variable the constraint never bounded, which an
// optional-property pattern matched against an object lacking that property produces, is
// unconstrained, so the capture is `unknown`.
//
// It builds through newUnion and newIntersection with a nil Context, so their subsumption never
// calls constrain while a trial is still open.
func capturedBound(v *soltype.TypeVarType) soltype.Type {
	if len(v.LowerBounds) > 0 {
		return newUnion(nil, v.LowerBounds)
	}
	if len(v.UpperBounds) > 0 {
		return newIntersection(nil, v.UpperBounds)
	}
	return &soltype.UnknownType{}
}

// trialUnderProbe trials `sub <: super` under a discard-only probe and returns
// the trial's errors and 'static-slot requirements, leaving no bound behind.
// fits on the result says whether it succeeded. The seen-set starts fresh and
// the mut context at false, so the trial is a self-contained covariant read
// check.
func (c *Context) trialUnderProbe(sub, super soltype.Type) trialResult {
	return c.trialUnderProbeSeen(sub, super, newSeenPairs())
}

// trialUnderProbeSeen is trialUnderProbe over a caller-supplied cycle-detection set rather than a
// fresh one, so a conditional's `Check <: Extends` branch probe closes a recursive alias through the
// same seen-set the enclosing constraint built up. A caller that discards the trial's failure must
// pass a Clone instead. The probe rolls the trial's bounds back, so the verdicts the trial memoized
// have to go with them.
func (c *Context) trialUnderProbeSeen(sub, super soltype.Type, seen *seenPairs) trialResult {
	queued, queuedSlots := len(c.pendingRigidLts), len(c.staticSlots)
	p := newProbe(c, c.probe)
	c.probe = p
	errs := c.constrain(sub, super, seen, false)
	c.probe = p.parent
	// The trial's bounds are about to roll back, and the rigid-lifetime checks it queued
	// with them, so what the sub required of a super binder's lifetimes is read now, on the
	// relation the trial has built so far. A violation is one of the trial's errors, blamed
	// by the caller like the rest. No mark is known here, so a relation to a lifetime
	// outside the binder is not judged, only a forcing to 'static and a relation between two
	// of the binder's own lifetimes.
	if trials := c.pendingRigidLts[queued:]; len(trials) > 0 {
		graph := buildLtBoundSet(occOf(rigidLifetimes(trials)))
		for _, pending := range trials {
			if requires, ok := pending.violation(graph); ok {
				errs = append(errs, &LifetimeBinderNotSatisfiedError{Name: requires.name, Requires: requires.text})
			}
		}
	}
	slots := slices.Clone(c.staticSlots[queuedSlots:])
	p.Discard()
	return trialResult{errs: errs, slots: slots}
}

// snapshotMapEntry registers, under the active probe (else a no-op), a closure
// that restores m[k] to its current value — or deletes the key if it is currently
// absent — so a discarded trial leaves m exactly as it was. Shared by the Info
// and Prov side-table writers (recordType, snapshotProv) so both roll back
// identically; a fix to the restore/delete semantics lands in one place.
func snapshotMapEntry[K comparable, V any](c *checker, m map[K]V, k K) {
	if c.ctx.probe == nil {
		return
	}
	prev, had := m[k]
	c.ctx.probe.onRollback(func() {
		if had {
			m[k] = prev
		} else {
			delete(m, k)
		}
	})
}

// closeProbe runs the probe's outcome (Commit when commit is true, else Discard)
// and restores the engine's active-probe pointer to the enclosing probe, so the
// current-probe pointer follows the open/close stack exactly.
func (c *checker) closeProbe(p *Probe, commit bool) {
	if commit {
		p.Commit()
	} else {
		p.Discard()
	}
	c.ctx.probe = p.parent
}
