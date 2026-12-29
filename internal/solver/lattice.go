package solver

import (
	"slices"
	"sort"
	"strings"

	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// newUnion and newIntersection are the M6 PR1 smart constructors. They are
// the single mint path for UnionType and IntersectionType. Every site that
// builds a lattice node routes through them, so coalesced output, the
// shared-property meet in mergeObjectGroup, PR2's annotation input, and PR6's
// permissive borrow join all produce well-formed, deduplicated
// lattice nodes without re-spelling the rules.
//
// Normalization splits into a Context-free core and a Context-gated
// subsumed-member elimination step. The core covers flatten, lattice
// identities, ErrorType elision, dedup, and collapse. Every
// caller needs it. Subsumption runs only when the caller passes a Context,
// because the subtype test it uses calls c.constrain under a probe. combine
// and mergeObjectGroup pass nil. resolveTypeAnn from PR2 and joinBorrows from
// PR6 pass their checker's Context.
//
// Members keep the order they arrive in, so a union renders in the order its
// source wrote or its inference produced. `type T = A | (B & C)` renders
// `A | B & C`, and a `match` whose arms yield "yes" then "no" renders
// `"yes" | "no"`. equalType and compareType read the members in compareType
// order, so two unions over the same members compare equal whatever order each
// holds them in.
func newUnion(c *Context, parts []soltype.Type) soltype.Type {
	flat := flattenUnion(parts)
	pruned, hadError := pruneUnion(flat)
	pruned = dedup(pruned)
	pruned, top := absorbComplements(pruned)
	if top {
		return &soltype.UnknownType{}
	}
	if c != nil {
		pruned = subsumeMembers(c, pruned, unionDrops)
	}
	return collapseUnion(pruned, hadError)
}

// absorbComplements rewrites the members of a union that carry the complement of another
// member, by two identities:
//
//   - `A | (B & ~A)` is `A | B`. The values `~A` takes out of B are ones A admits, so the
//     union keeps them anyway. `/^\d+$/ | string & ~/^\d+$/` becomes `/^\d+$/ | string`,
//     which subsumption then reduces to `string`.
//   - `A | ~A` is `unknown`, since every value is in A or in its complement.
//
// It reports true when the union is `unknown`, and otherwise returns the members with each
// absorbed complement removed. A complement is absorbed only by a member equalType finds
// equal to its operand. Reuses the input slice when nothing changes.
func absorbComplements(parts []soltype.Type) ([]soltype.Type, bool) {
	if len(parts) < 2 {
		return parts, false
	}
	// hasOther reports whether a member other than parts[i] equals t.
	hasOther := func(i int, t soltype.Type) bool {
		for j, p := range parts {
			if j != i && equalType(p, t) {
				return true
			}
		}
		return false
	}
	var out []soltype.Type
	for i, p := range parts {
		switch p := p.(type) {
		case *soltype.NegationType:
			if hasOther(i, p.Inner) {
				return nil, true
			}
		case *soltype.IntersectionType:
			kept := filterDropped(p.Types, func(m soltype.Type) bool {
				n, isNeg := m.(*soltype.NegationType)
				return isNeg && hasOther(i, n.Inner)
			})
			if len(kept) != len(p.Types) {
				if out == nil {
					out = slices.Clone(parts)
				}
				out[i] = newIntersection(nil, kept)
			}
		}
	}
	if out == nil {
		return parts, false
	}
	// An intersection reduced to a single member can now equal another member.
	return dedup(out), false
}

// newIntersection is the meet twin of newUnion. An IntersectionType carries
// no exactness flag, since exactness is a property of the result rather than
// the meet, so the API is one argument shorter.
//
// TODO(#927): collapse an uninhabited intersection to never. Two members that no value satisfies
// together, such as `number & string`, survive the pipeline below, so a conditional capture that
// meets contravariant candidates renders `number & string` where TypeScript renders `never`.
func newIntersection(c *Context, parts []soltype.Type) soltype.Type {
	flat := flattenIntersection(parts)
	pruned, hadError := pruneIntersection(flat)
	pruned = dedup(pruned)
	if c != nil {
		pruned = subsumeMembers(c, pruned, intersectionDrops)
	}
	return collapseIntersection(pruned, hadError)
}

// newNegation is the complement twin of newUnion and newIntersection, the single
// mint path for a NegationType in coalesced output. Three operands have a
// complement the surface type set already names. It returns that name for them and
// wraps everything else.
//
//   - `~never` is `unknown`, since `never` admits no value and `unknown` admits
//     every one.
//   - `~unknown` is `never`, the same identity read the other way.
//   - `~~T` is T, since complementing twice returns the original set.
//
// It does NOT push the complement through a union or an intersection. `~(A | B)`
// is a faithful render of what the bound says, and De Morgan's law would only
// trade one node for two.
//
// normal.go's negate is the solver-internal twin. That one wraps unconditionally,
// because the parts it negates are already known to be neither lattice bound nor
// complement.
func newNegation(inner soltype.Type) soltype.Type {
	switch inner := inner.(type) {
	case *soltype.NeverType:
		return &soltype.UnknownType{}
	case *soltype.UnknownType:
		return &soltype.NeverType{}
	case *soltype.NegationType:
		return inner.Inner
	}
	return &soltype.NegationType{Inner: inner}
}

// flattenUnion splices nested UnionType members into the outer member list.
// The splice is recursive, so a UnionType whose members include another
// UnionType is fully unwrapped in one pass. When no member nests, the input
// slice is reused, so the common case pays no allocation.
//
// Recursion matters when a caller hands flatten an unnormalized member, such
// as a raw `&UnionType{Types: [...]}` constructed in a test or rebuilt by a
// visitor that bypasses newUnion. The smart constructor's own output is
// always flat, so a chain of normal newUnion calls would never trigger the
// recursive case, but the recursion keeps the flatness invariant true for
// every input.
func flattenUnion(parts []soltype.Type) []soltype.Type {
	if !anyUnion(parts) {
		return parts
	}
	flat := make([]soltype.Type, 0, len(parts))
	var splice func(p soltype.Type)
	splice = func(p soltype.Type) {
		u, ok := p.(*soltype.UnionType)
		if !ok {
			flat = append(flat, p)
			return
		}
		for _, m := range u.Types {
			splice(m)
		}
	}
	for _, p := range parts {
		splice(p)
	}
	return flat
}

// flattenIntersection is the meet twin of flattenUnion. The splice is
// recursive for the same reason: a raw or visitor-rebuilt IntersectionType
// whose members include another IntersectionType is fully unwrapped in one
// pass. There is no exactness flag to carry.
func flattenIntersection(parts []soltype.Type) []soltype.Type {
	if !anyIntersection(parts) {
		return parts
	}
	flat := make([]soltype.Type, 0, len(parts))
	var splice func(p soltype.Type)
	splice = func(p soltype.Type) {
		i, ok := p.(*soltype.IntersectionType)
		if !ok {
			flat = append(flat, p)
			return
		}
		for _, m := range i.Types {
			splice(m)
		}
	}
	for _, p := range parts {
		splice(p)
	}
	return flat
}

func anyUnion(parts []soltype.Type) bool {
	for _, p := range parts {
		if _, ok := p.(*soltype.UnionType); ok {
			return true
		}
	}
	return false
}

func anyIntersection(parts []soltype.Type) bool {
	for _, p := range parts {
		if _, ok := p.(*soltype.IntersectionType); ok {
			return true
		}
	}
	return false
}

// pruneUnion drops the union's lattice identity never, which is ⊥, and
// elides ErrorType. ErrorType is the join identity and the absorbing recovery
// sentinel. It is dropped unless every other member was also dropped, in
// which case the collapse step keeps a single ErrorType as the sole
// survivor. The hadError return signals that case to the collapse step.
//
// Reuses the input slice when nothing was dropped.
func pruneUnion(parts []soltype.Type) ([]soltype.Type, bool) {
	hadError := false
	drop := func(p soltype.Type) bool {
		if _, isNever := p.(*soltype.NeverType); isNever {
			return true
		}
		if _, isError := p.(*soltype.ErrorType); isError {
			hadError = true
			return true
		}
		return false
	}
	return filterDropped(parts, drop), hadError
}

// pruneIntersection is the meet twin of pruneUnion. It drops unknown, the
// identity of &, and elides ErrorType under the same sole-survivor rule.
func pruneIntersection(parts []soltype.Type) ([]soltype.Type, bool) {
	hadError := false
	drop := func(p soltype.Type) bool {
		if _, isUnknown := p.(*soltype.UnknownType); isUnknown {
			return true
		}
		if _, isError := p.(*soltype.ErrorType); isError {
			hadError = true
			return true
		}
		return false
	}
	return filterDropped(parts, drop), hadError
}

// filterDropped returns parts with every element the drop callback flagged
// removed, preserving order. It reuses the input slice when nothing was
// dropped, so the common case pays no allocation.
func filterDropped(parts []soltype.Type, drop func(soltype.Type) bool) []soltype.Type {
	firstDrop := -1
	for i, p := range parts {
		if drop(p) {
			firstDrop = i
			break
		}
	}
	if firstDrop < 0 {
		return parts
	}
	out := make([]soltype.Type, 0, len(parts)-1)
	out = append(out, parts[:firstDrop]...)
	for _, p := range parts[firstDrop+1:] {
		if !drop(p) {
			out = append(out, p)
		}
	}
	return out
}

func collapseUnion(pruned []soltype.Type, hadError bool) soltype.Type {
	if len(pruned) == 0 {
		// ErrorType absorbs, so a union whose every other member was pruned comes back
		// as the sole surviving error.
		if hadError {
			return &soltype.ErrorType{}
		}
		// Empty union ⇒ never, the identity of |.
		return &soltype.NeverType{}
	}
	if len(pruned) == 1 {
		// A single-member union collapses to that member.
		return pruned[0]
	}
	return &soltype.UnionType{Types: pruned}
}

func collapseIntersection(pruned []soltype.Type, hadError bool) soltype.Type {
	if len(pruned) == 0 {
		if hadError {
			return &soltype.ErrorType{}
		}
		// Empty intersection ⇒ unknown, the identity of &.
		return &soltype.UnknownType{}
	}
	if len(pruned) == 1 {
		return pruned[0]
	}
	return &soltype.IntersectionType{Types: pruned}
}

// subsumeMembers drops every member m for which drops(m, sibling) returns
// true for some kept sibling. The drops callback names the direction of the
// subtype check. A union drops m when m <: sibling, since the sibling is
// wider. An intersection drops m when sibling <: m, since the sibling is
// narrower and already constrains the value below m.
//
// The pass is concrete-gated. A member that still carries a free type
// variable is left alone, since trialling subtype against an inference
// variable could pin it speculatively. The trial uses a discard-only probe
// so a successful trial leaves no bound mutation behind.
//
// A free lifetime variable disqualifies a member the same way. Two borrows
// that differ only in lifetime, such as `&'a mut {x: number}` and
// `&'b mut {x: number}`, mutually subsume by a discardable lifetime
// constraint, so dropping one would silently lose a distinct lifetime the
// signature quantifies over. Gating on the lifetime sort keeps both borrows.
//
// A member naming an alias whose body is still being built is left alone too.
// Comparing against such an alias expands it to the ErrorType a nil Body yields,
// and ErrorType absorbs. In `interface L { next: L | undefined }` the trial
// `undefined <: L` would then succeed and drop `undefined` from the field.
//
// When two members mutually subsume, the survivor must be deterministic. The
// pass decides in compareType order, so newUnion([A, B]) and newUnion([B, A])
// drop the same member when A and B subsume each other but differ
// structurally. The members it keeps stay in the order they arrived in.
func subsumeMembers(c *Context, parts []soltype.Type, drops func(c *Context, m, sibling soltype.Type) bool) []soltype.Type {
	if len(parts) < 2 {
		return parts
	}
	// order lists the arrival indices in compareType order, and the pass walks
	// the members through it.
	order := make([]int, len(parts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return compareType(parts[order[i]], parts[order[j]]) < 0
	})
	// hasVar[i] is true when member i still carries a free type or lifetime
	// variable or names an alias under construction, so it is skipped by the
	// concrete gate below.
	//
	// Skipping only the members that name an alias under construction keeps
	// the guard narrow. The rest of the union still gets pruned, which is how
	// deferArgBounds handles the same hazard for bound checks. Two broader
	// fixes were set aside:
	//   - Deferring all subsumption until every body is filled would need a
	//     second pass that rewrites each stored body. checkProductive and the
	//     phantom-param passes would read unnormalized unions in between.
	//   - Making an unfilled alias fail every check instead of absorbing would
	//     change the answer for every early reader of a shell, not just this
	//     one. A failed trial is only safe here, where it means "keep the
	//     member".
	hasVar := make([]bool, len(parts))
	for i, p := range parts {
		hasVar[i] = !concreteMember(p) || namesAliasIn(p, c.buildingAliases)
	}
	dropped := set.NewSet[int]()
	for _, i := range order {
		if dropped.Contains(i) || hasVar[i] {
			continue
		}
		for _, j := range order {
			if i == j || dropped.Contains(j) || hasVar[j] {
				continue
			}
			if drops(c, parts[i], parts[j]) {
				dropped.Add(i)
				break
			}
		}
	}
	if dropped.Len() == 0 {
		return parts
	}
	out := make([]soltype.Type, 0, len(parts)-dropped.Len())
	for i, p := range parts {
		if !dropped.Contains(i) {
			out = append(out, p)
		}
	}
	return out
}

// subtypeHolds reports whether sub <: super, decided speculatively so the answer
// costs no bound. The trial runs under a discard-only probe, so a variable the
// decision reached keeps the bounds it had. Every display-time pass that compares
// one type against another asks through here.
func subtypeHolds(c *Context, sub, super soltype.Type) bool {
	return !hasHardError(c.trialUnderProbe(sub, super))
}

// concreteMember reports whether t carries no free type or lifetime variable. A
// member failing it is left out of every speculative comparison, for the two
// reasons subsumeMembers gives: trialling against an inference variable could pin
// it, and two members differing only in a lifetime variable would compare equal.
func concreteMember(t soltype.Type) bool {
	return !soltype.HasTypeVar(t) && !soltype.HasLifetimeVar(t)
}

// namesAliasIn reports whether t contains a reference to an alias whose qualified
// name is in names. It reads t alone and expands no alias. An empty names returns
// false without walking t.
func namesAliasIn(t soltype.Type, names set.Set[string]) bool {
	if names.Len() == 0 {
		return false
	}
	s := &aliasNameSeeker{names: names}
	t.Accept(s, soltype.Positive)
	return s.found
}

// aliasNameSeeker is the read-only visitor behind namesAliasIn. It stops
// descending once it has found a reference.
type aliasNameSeeker struct {
	names set.Set[string]
	found bool
}

func (s *aliasNameSeeker) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	if s.found {
		return soltype.EnterResult{SkipChildren: true}
	}
	if at, ok := t.(*soltype.AliasType); ok && s.names.Contains(at.Name) {
		s.found = true
		return soltype.EnterResult{SkipChildren: true}
	}
	return soltype.EnterResult{}
}

func (s *aliasNameSeeker) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// unionDrops returns true when union member m should be dropped because the
// sibling subsumes it. The check is m <: sibling.
func unionDrops(c *Context, m, sibling soltype.Type) bool {
	return subtypeHolds(c, m, sibling)
}

// intersectionDrops returns true when intersection member m should be
// dropped because the sibling subsumes it from below. The check is sibling
// <: m. The sibling is narrower, so it already implies m, and m is the wider
// one to discard.
func intersectionDrops(c *Context, m, sibling soltype.Type) bool {
	return subtypeHolds(c, sibling, m)
}

// subsumeFinal re-mints every UnionType and IntersectionType node in a finalized
// display type through newUnion / newIntersection with the ambient Context, so a
// member a concrete sibling subsumes is dropped. An inferred `1 | number` becomes
// `number`; an inferred `{x, ...} & {x, y, ...}` becomes `{x, y, ...}`.
//
// It is also where the disjointness-aware negation simplification runs, so an
// intersection carrying a complement is collapsed before subsumption runs over what
// is left. See simplify.go.
func (c *checker) subsumeFinal(t soltype.Type) soltype.Type {
	return t.Accept(&finalSubsumer{ctx: c.ctx}, soltype.Positive)
}

// finalSubsumer is the rewriting visitor behind subsumeFinal. It re-mints a
// lattice node in ExitType, after its children, so each member is itself
// already subsumed before the enclosing node runs its own subsumption.
type finalSubsumer struct{ ctx *Context }

func (s *finalSubsumer) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	return soltype.EnterResult{}
}

// ExitType subsumes a lattice node's members and rebuilds it only when something
// changed. The input is a coalesced display type, so it is already flattened,
// pruned, and deduped. newUnion's other normalization steps
// would be no-ops here, so only subsumeMembers runs. It removes members and never
// rewrites one, so comparing how many members came back against how many went in
// says whether anything changed, and the members themselves need no comparison.
// When nothing changed the original node is returned, preserving pointer identity
// up the spine.
func (s *finalSubsumer) ExitType(t soltype.Type, pol soltype.Polarity) soltype.Type {
	switch t := t.(type) {
	case *soltype.UnionType:
		kept := subsumeMembers(s.ctx, t.Types, unionDrops)
		if len(kept) == len(t.Types) {
			return t
		}
		return collapseUnion(kept, false)
	case *soltype.IntersectionType:
		members, changed, provedEmpty := simplifyNegations(s.ctx, t.Types)
		if provedEmpty {
			return &soltype.NeverType{}
		}
		kept := subsumeMembers(s.ctx, members, intersectionDrops)
		if !changed && len(kept) == len(t.Types) {
			return t
		}
		return collapseIntersection(kept, false)
	case *soltype.NegationType:
		// The operand was already rewritten by this walk, so a complement whose
		// operand collapsed to a lattice bound is folded here rather than left as the
		// meaningless `~never`. `~(string & ~string)` reads `unknown`.
		return foldNegation(t)
	}
	return t
}

// sortedTypes returns a copy of parts ordered under compareType, leaving parts
// as it was. The sort is stable, so members compareType ranks equal keep their
// relative order.
func sortedTypes(parts []soltype.Type) []soltype.Type {
	out := append([]soltype.Type(nil), parts...)
	sort.SliceStable(out, func(i, j int) bool {
		return compareType(out[i], out[j]) < 0
	})
	return out
}

// compareType is the deterministic total order equalType and subsumeMembers read
// a union's or an intersection's members in. It is consistent with equalType:
// two equalType-equal types compare equal. The ordering ranks by a concrete-kind tag and tie-breaks
// structurally, so distinct types that print identically still compare
// strictly. Two RefTypes whose only difference is a pair of distinct unnamed
// LifetimeVars is the case that motivates avoiding a printer-string
// tie-break: under top-level Print they render the same string but they are
// not equalType-equal, and a string fallback would call them equal. The
// comparator never calls the printer.
func compareType(a, b soltype.Type) int {
	if equalType(a, b) {
		return 0
	}
	ka, kb := typeKindOrder(a), typeKindOrder(b)
	if ka != kb {
		return ka - kb
	}
	return compareSameKind(a, b)
}

// compareSameKind is the per-kind structural tie-breaker. The payload-free
// kinds NeverType, UnknownType, ErrorType, and UndefinedType cannot reach this
// function, because equalType already returned true for any two of them above.
// The remaining kinds compare by their fields in declaration order, with
// nested types recursing through compareType.
func compareSameKind(a, b soltype.Type) int {
	switch a := a.(type) {
	case *soltype.PrimType:
		b := b.(*soltype.PrimType)
		return int(a.Prim) - int(b.Prim)
	case *soltype.LitType:
		return compareLit(a.Lit, b.(*soltype.LitType).Lit)
	case *soltype.TypeVarType:
		b := b.(*soltype.TypeVarType)
		return a.ID - b.ID
	case *soltype.RefType:
		b := b.(*soltype.RefType)
		if a.Mut != b.Mut {
			return boolOrder(a.Mut) - boolOrder(b.Mut)
		}
		if c := compareLifetime(a.Lt, b.Lt); c != 0 {
			return c
		}
		return compareType(a.Inner, b.Inner)
	case *soltype.TupleType:
		b := b.(*soltype.TupleType)
		if a.Inexact != b.Inexact {
			return boolOrder(a.Inexact) - boolOrder(b.Inexact)
		}
		if c := len(a.Elems) - len(b.Elems); c != 0 {
			return c
		}
		return compareTypeSlice(a.Elems, b.Elems)
	case *soltype.ObjectType:
		b := b.(*soltype.ObjectType)
		if a.Inexact != b.Inexact {
			return boolOrder(a.Inexact) - boolOrder(b.Inexact)
		}
		return compareObjectFields(a, b)
	case *soltype.GeneratorType:
		b := b.(*soltype.GeneratorType)
		if a.Async != b.Async {
			return boolOrder(a.Async) - boolOrder(b.Async)
		}
		if c := compareType(a.Yield, b.Yield); c != 0 {
			return c
		}
		if c := compareType(a.Ret, b.Ret); c != 0 {
			return c
		}
		if c := compareType(a.Next, b.Next); c != 0 {
			return c
		}
		return compareType(a.ThrowsOrNever(), b.ThrowsOrNever())
	case *soltype.FuncType:
		b := b.(*soltype.FuncType)
		if a.Inexact != b.Inexact {
			return boolOrder(a.Inexact) - boolOrder(b.Inexact)
		}
		if c := compareLifetime(a.Lt, b.Lt); c != 0 {
			return c
		}
		if c := len(a.Params) - len(b.Params); c != 0 {
			return c
		}
		for i := range a.Params {
			if c := compareFuncParam(a.Params[i], b.Params[i]); c != 0 {
				return c
			}
		}
		if c := compareType(a.Ret, b.Ret); c != 0 {
			return c
		}
		// ThrowsOrNever reads both sides through the nil-is-never collapse, so two functions
		// differing only in whether the clause was written compare equal here.
		return compareType(a.ThrowsOrNever(), b.ThrowsOrNever())
	case *soltype.UnionType:
		b := b.(*soltype.UnionType)
		if c := len(a.Types) - len(b.Types); c != 0 {
			return c
		}
		return compareTypeSlice(sortedTypes(a.Types), sortedTypes(b.Types))
	case *soltype.IntersectionType:
		b := b.(*soltype.IntersectionType)
		if c := len(a.Types) - len(b.Types); c != 0 {
			return c
		}
		return compareTypeSlice(sortedTypes(a.Types), sortedTypes(b.Types))
	case *soltype.NegationType:
		// Two complements order by their operands, so the order over negated members mirrors
		// the order over the members themselves and `~number` precedes `~string`.
		return compareType(a.Inner, b.(*soltype.NegationType).Inner)
	case *soltype.SelfType:
		// Two `Self`s order by the class each was declared in, which is the only type they
		// carry. A `Self` and a bare class never reach here: typeKindOrder separates them.
		return compareType(a.Class, b.(*soltype.SelfType).Class)
	case *soltype.UniqueSymbolType:
		// Two unique symbols order by the id that tells them apart, the only thing either
		// carries.
		return a.ID - b.(*soltype.UniqueSymbolType).ID
	case *soltype.RegexType:
		// Two regex types order by every field their equality reads: the source, then the
		// groups positionally.
		b := b.(*soltype.RegexType)
		if a.Source != b.Source {
			return strings.Compare(a.Source, b.Source)
		}
		if c := len(a.Groups) - len(b.Groups); c != 0 {
			return c
		}
		for i := range a.Groups {
			if a.Groups[i].Name != b.Groups[i].Name {
				return strings.Compare(a.Groups[i].Name, b.Groups[i].Name)
			}
			if c := compareType(a.Groups[i].Type, b.Groups[i].Type); c != 0 {
				return c
			}
		}
		return 0
	case *soltype.ClassType:
		// Two class instances order by every field their equality reads: the qualified
		// name, the exactness flag, then the lifetime and type arguments positionally.
		// Reading the same fields is what keeps `compareType(a, b) == 0` and
		// `equalType(a, b)` answering together, so two instances of one class differing
		// only in their arguments hold a fixed position relative to each other.
		b := b.(*soltype.ClassType)
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Final != b.Final {
			return boolOrder(a.Final) - boolOrder(b.Final)
		}
		if c := compareLifetimeSlice(a.LifetimeArgs, b.LifetimeArgs); c != 0 {
			return c
		}
		return compareTypeSliceByLen(a.TypeArgs, b.TypeArgs)
	case *soltype.AliasType:
		// An alias reference orders by the fields its equality reads, the same three an
		// instance of a class orders by minus the exactness flag an alias does not carry.
		b := b.(*soltype.AliasType)
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if c := compareLifetimeSlice(a.LifetimeArgs, b.LifetimeArgs); c != 0 {
			return c
		}
		return compareTypeSliceByLen(a.TypeArgs, b.TypeArgs)
	}
	return 0
}

// compareLifetimeSlice orders two lifetime-argument lists, shorter first and then
// positionally, the shape compareTypeSlice has for types.
func compareLifetimeSlice(a, b []soltype.Lifetime) int {
	if c := len(a) - len(b); c != 0 {
		return c
	}
	for i := range a {
		if c := compareLifetime(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

// compareTypeSliceByLen orders two type-argument lists, shorter first and then
// positionally. compareTypeSlice assumes equal lengths, which two references to one
// name need not have while a declaration's arity is still unresolved.
func compareTypeSliceByLen(a, b []soltype.Type) int {
	if c := len(a) - len(b); c != 0 {
		return c
	}
	return compareTypeSlice(a, b)
}

func compareTypeSlice(a, b []soltype.Type) int {
	for i := range a {
		if c := compareType(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

// compareFuncParam orders parameters by marker first. Rest comes first, then
// Optional, then Moved, then the parameter type. Pattern is intentionally
// ignored, since an inferred or unnamed pattern would otherwise discriminate
// two type-equal parameters.
func compareFuncParam(a, b *soltype.FuncParam) int {
	if a.Rest != b.Rest {
		return boolOrder(a.Rest) - boolOrder(b.Rest)
	}
	if a.Optional != b.Optional {
		return boolOrder(a.Optional) - boolOrder(b.Optional)
	}
	if a.Moved != b.Moved {
		return boolOrder(a.Moved) - boolOrder(b.Moved)
	}
	return compareType(a.Type, b.Type)
}

// compareObjectFields orders two objects member against member. Element order in
// the slice is presentation only, so each object's members are sorted by
// compareObjElem first, then compared position by position.
func compareObjectFields(a, b *soltype.ObjectType) int {
	if c := len(a.Elems) - len(b.Elems); c != 0 {
		return c
	}
	ae := sortedObjElems(a.Elems)
	be := sortedObjElems(b.Elems)
	for i := range ae {
		if c := compareObjElem(ae[i], be[i]); c != 0 {
			return c
		}
	}
	return 0
}

// sortedObjElems returns a copy of the members ordered by compareObjElem, so a
// comparison reads both objects in one canonical order without mutating either.
func sortedObjElems(elems []soltype.ObjTypeElem) []soltype.ObjTypeElem {
	out := append([]soltype.ObjTypeElem(nil), elems...)
	sort.SliceStable(out, func(i, j int) bool {
		return compareObjElem(out[i], out[j]) < 0
	})
	return out
}

// compareObjElem orders two object members by name, then by kind, then by the
// fields of that kind. Ordering a member by kind lets a getter and a setter that
// share one name sort into a fixed order, which the name alone cannot settle.
func compareObjElem(a, b soltype.ObjTypeElem) int {
	if c := stringCompare(soltype.ObjElemName(a), soltype.ObjElemName(b)); c != 0 {
		return c
	}
	if c := objElemKindOrder(a) - objElemKindOrder(b); c != 0 {
		return c
	}
	switch a := a.(type) {
	case *soltype.PropertyElem:
		b := b.(*soltype.PropertyElem)
		if a.Optional != b.Optional {
			return boolOrder(a.Optional) - boolOrder(b.Optional)
		}
		if a.Readonly != b.Readonly {
			return boolOrder(a.Readonly) - boolOrder(b.Readonly)
		}
		return compareType(a.Type, b.Type)
	case *soltype.MethodElem:
		b := b.(*soltype.MethodElem)
		if a.Static != b.Static {
			return boolOrder(a.Static) - boolOrder(b.Static)
		}
		return compareSignatures(a.Signatures, b.Signatures)
	case *soltype.GetterElem:
		b := b.(*soltype.GetterElem)
		if c := compareSelfParam(a.SelfParam, b.SelfParam); c != 0 {
			return c
		}
		if c := compareType(a.Type, b.Type); c != 0 {
			return c
		}
		if c := compareLifetime(a.Lt, b.Lt); c != 0 {
			return c
		}
		// ThrowsOrNever reads both sides through the nil-is-never collapse, so two
		// getters differing only in whether the clause was written compare equal.
		return compareType(a.ThrowsOrNever(), b.ThrowsOrNever())
	case *soltype.SetterElem:
		b := b.(*soltype.SetterElem)
		if c := compareSelfParam(a.SelfParam, b.SelfParam); c != 0 {
			return c
		}
		if c := compareType(a.Param.Type, b.Param.Type); c != 0 {
			return c
		}
		if c := compareLifetime(a.Lt, b.Lt); c != 0 {
			return c
		}
		return compareType(a.ThrowsOrNever(), b.ThrowsOrNever())
	case *soltype.ConstructorElem:
		return compareSignatures(a.Signatures, b.(*soltype.ConstructorElem).Signatures)
	case *soltype.CallableElem:
		return compareSignatures(a.Signatures, b.(*soltype.CallableElem).Signatures)
	case *soltype.SpreadElem:
		return compareType(a.Type, b.(*soltype.SpreadElem).Type)
	case *soltype.MappedElem:
		// A mapped member computes the whole member list rather than naming one field.
		// Ordering by its value type gives a stable key, and equalObjElem settles whether
		// two are truly equal.
		return compareType(a.Value, b.(*soltype.MappedElem).Value)
	}
	return 0
}

// compareSignatures orders two overload sets, shorter set first and then arm by arm. It is
// the canonical ordering for the two members that carry one, a method and a constructor.
func compareSignatures(a, b []*soltype.FuncType) int {
	if c := len(a) - len(b); c != 0 {
		return c
	}
	for i := range a {
		if c := compareType(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

// objElemKindOrder ranks the member kinds so compareObjElem can order two members
// that share a name but not a kind.
func objElemKindOrder(e soltype.ObjTypeElem) int {
	switch e.(type) {
	case *soltype.PropertyElem:
		return 0
	case *soltype.MethodElem:
		return 1
	case *soltype.GetterElem:
		return 2
	case *soltype.SetterElem:
		return 3
	case *soltype.ConstructorElem:
		return 4
	case *soltype.CallableElem:
		return 5
	case *soltype.SpreadElem:
		return 6
	case *soltype.MappedElem:
		return 7
	}
	return 8
}

// compareSelfParam orders two method or accessor receivers. A missing receiver
// sorts before a present one, and two present receivers order by compareFuncParam.
func compareSelfParam(a, b *soltype.FuncParam) int {
	if (a == nil) != (b == nil) {
		return boolOrder(a != nil) - boolOrder(b != nil)
	}
	if a == nil {
		return 0
	}
	return compareFuncParam(a, b)
}

func stringCompare(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func boolOrder(b bool) int {
	if b {
		return 1
	}
	return 0
}

// compareLit orders literal values within the LitType kind. NumLit comes
// first, then StrLit, then BoolLit; within a sort, values compare by their
// own ordering.
func compareLit(a, b soltype.Lit) int {
	ka, kb := litKindOrder(a), litKindOrder(b)
	if ka != kb {
		return ka - kb
	}
	switch a := a.(type) {
	case *soltype.NumLit:
		b := b.(*soltype.NumLit)
		switch {
		case a.Value < b.Value:
			return -1
		case a.Value > b.Value:
			return 1
		}
		return 0
	case *soltype.StrLit:
		return stringCompare(a.Value, b.(*soltype.StrLit).Value)
	case *soltype.BoolLit:
		b := b.(*soltype.BoolLit)
		return boolOrder(a.Value) - boolOrder(b.Value)
	}
	return 0
}

func litKindOrder(l soltype.Lit) int {
	switch l.(type) {
	case *soltype.NumLit:
		return 0
	case *soltype.StrLit:
		return 1
	case *soltype.BoolLit:
		return 2
	}
	return 3
}

// compareLifetime orders the lifetime forms a RefType.Lt can take. A nil
// lifetime, which marks an owned value, sorts first. Then 'static. Then
// LifetimeVar, ordered by ID.
func compareLifetime(a, b soltype.Lifetime) int {
	ka, kb := lifetimeKindOrder(a), lifetimeKindOrder(b)
	if ka != kb {
		return ka - kb
	}
	switch a := a.(type) {
	case nil:
		return 0
	case *soltype.StaticLifetime:
		return 0
	case *soltype.LifetimeVar:
		b := b.(*soltype.LifetimeVar)
		return a.ID - b.ID
	}
	return 0
}

func lifetimeKindOrder(lt soltype.Lifetime) int {
	switch lt.(type) {
	case nil:
		return 0
	case *soltype.StaticLifetime:
		return 1
	case *soltype.LifetimeVar:
		return 2
	}
	return 3
}

// typeKindOrder ranks a soltype concrete kind for compareType. The lattice
// bounds and the error sentinel come first, then TypeVarType, then primitives
// and literals, then the remaining structural kinds, then the lattice forms,
// and finally NullType and UndefinedType. NullType precedes UndefinedType, so
// `T0 | number | null | undefined` is the order compareType reads a union in.
//
// NegationType is ranked with UnionType and IntersectionType among the
// lattice forms. The slot makes the order over member lists holding
// negations stable, so `~A` sorts to one position whatever order the members
// were minted in.
func typeKindOrder(t soltype.Type) int {
	switch t.(type) {
	case *soltype.NeverType:
		return 0
	case *soltype.UnknownType:
		return 1
	case *soltype.ErrorType:
		return 2
	case *soltype.TypeVarType:
		return 3
	case *soltype.PrimType:
		return 4
	case *soltype.LitType:
		return 5
	case *soltype.RefType:
		return 6
	case *soltype.TupleType:
		return 7
	case *soltype.ObjectType:
		return 8
	case *soltype.GeneratorType:
		return 9
	case *soltype.FuncType:
		return 10
	case *soltype.UnionType:
		return 11
	case *soltype.IntersectionType:
		return 12
	case *soltype.NegationType:
		return 13
	case *soltype.NullType:
		return 14
	case *soltype.UndefinedType:
		return 15
	case *soltype.SelfType:
		return 16
	case *soltype.ClassType:
		return 17
	case *soltype.AliasType:
		return 18
	case *soltype.UniqueSymbolType:
		return 19
	case *soltype.RegexType:
		return 20
	case *soltype.FunctionTopType:
		return 21
	}
	// Every residual shares the last rank. compareSameKind asserts b to a's own type,
	// so a kind reaching that function needs a rank of its own here: two kinds sharing
	// one rank and both carrying a branch there would assert across them. The residuals
	// are safe because none of them has a branch.
	return 22
}
