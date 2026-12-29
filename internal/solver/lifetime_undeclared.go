package solver

import (
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/set"
)

// checkLifetimeDeclarations reports the two directions in which a signature's named
// lifetimes and its `<…>` binder list can disagree:
//
//   - A used-but-undeclared lifetime. A `&'x` borrow or a bound right-hand side names
//     `'x` that no binder introduces, so `'x` is a forgotten declaration or a typo.
//   - A declared-but-unused binder. A `<'a>` that no borrow and no bound references.
//
// A use is any named lifetime the signature mentions that is not itself a binder. It is
// the lifetime of a `&'x` borrow and the right-hand side of a bound, since `'a: 'x` uses
// `'x`. The left-hand side of a bound is a binder, not a use. `'static` is the built-in
// bottom of the outlives lattice and is never undeclared, on either side.
//
// A nested `fn(…)` type is its own lifetime-quantifier scope. Its borrows are checked by
// its own resolveFuncTypeAnn pass, so an undeclared name inside one is not reported here. A
// name it writes without rebinding still counts as a use of this signature's binder, as the
// `'a` of `fn map<'a>(p: &'a T, f: fn (x: &'a T) -> U)` does inside `f`.
//
// A lifetime an enclosing declaration or function binds is in scope with no clause of this
// signature's own. c.declLifetimes holds the names a class, an interface or a type alias
// binds, which a member writing the declaration's `'a` needs. c.enclosingLifetimes holds an enclosing function's names, which a
// closure written in `fn outer<'a>` needs to write `'a fn () -> undefined`.
//
// Recovery is left to namedLifetime, which mints a fresh lifetime for an undeclared name
// so the signature stays well-formed. This scan only reports; it changes no resolution.
func (c *checker) checkLifetimeDeclarations(lifetimeParams []*ast.LifetimeParam, recv *ast.MethodReceiver, params []*ast.Param, ret, throws ast.TypeAnn) {
	// declared maps each binder name to its first binder node, the node the unused-binder
	// scan blames. declaredOrder is the deduplicated first-appearance order, which drives
	// deterministic suggestions and a single unused report per name even when a name is
	// bound more than once.
	declared := map[string]*ast.LifetimeParam{}
	declaredOrder := []string{}
	for _, p := range lifetimeParams {
		// A 'static left-hand side is not a bindable parameter; the parser rejects it.
		// This guard is defensive against a hand-built AST.
		if p.Name == "static" {
			continue
		}
		// A name bound twice binds nothing new. Report each repeat against the kept first
		// binder and dedup so the undeclared and unused scans see the name once.
		if first, seen := declared[p.Name]; seen {
			c.report(&DuplicateLifetimeParamError{Name: p.Name, Param: p, First: first})
			continue
		}
		declaredOrder = append(declaredOrder, p.Name)
		declared[p.Name] = p
	}

	// Collect every named-lifetime use in the signature's borrows and bound right-hand
	// sides.
	var col lifetimeUseCollector
	// A receiver's `&'a self` is a use like a parameter's `&'a T`.
	if recv != nil {
		if lt, ok := recv.Lifetime.(*ast.LifetimeAnn); ok {
			col.uses = append(col.uses, lt)
		}
	}
	for _, p := range params {
		if p.TypeAnn != nil {
			p.TypeAnn.Accept(&col)
		}
	}
	if ret != nil {
		ret.Accept(&col)
	}
	if throws != nil {
		throws.Accept(&col)
	}
	for _, p := range lifetimeParams {
		for _, b := range p.Bounds {
			if b.Name != "static" {
				col.uses = append(col.uses, b)
			}
		}
	}

	// A use with no `<…>` clause at all prompts adding one; a use under a clause suggests
	// the nearest declared name. Both are hard errors — hasClause shapes only the hint.
	hasClause := len(lifetimeParams) > 0
	used := set.NewSet[string]()
	for _, u := range col.uses {
		used.Add(u.Name)
		if _, ok := declared[u.Name]; ok {
			continue
		}
		// A name the enclosing declaration binds is in scope here without a clause of this
		// signature's own. The binder sits on `class Holder<'a>`, so a member writing `&'a`
		// is declared even though the member binds nothing. It marks no binder of this
		// signature used, since a member that rebinds the name lands in the declared map
		// above instead.
		if _, ok := c.declLifetimes[u.Name]; ok {
			continue
		}
		if _, ok := c.enclosingLifetimes[u.Name]; ok {
			continue
		}
		c.report(&UndeclaredLifetimeError{
			Name:        u.Name,
			Suggestions: nearestLifetimes(u.Name, declaredOrder),
			hasClause:   hasClause,
			span:        u.Span(),
		})
	}
	// A `'a` lifetime argument on a generic-alias reference marks a declared binder as used,
	// so `<'a>` on a function that only mentions 'a inside `Ref<'a, T>` is not flagged unused.
	// An undeclared one is not reported here. buildAliasInstance recovers it through
	// namedLifetime, and a non-alias reference such as `Promise<'a, T>` rejects the lifetime on
	// its own, so reporting it undeclared here would double up with misleading advice.
	for _, u := range col.refArgs {
		used.Add(u.Name)
	}
	for name := range col.nested {
		used.Add(name)
	}

	// The symmetric companion: a binder no use references is dead weight. Iterating
	// declaredOrder reports each unused name once and blames its first binder, even for a
	// name bound more than once.
	for _, name := range declaredOrder {
		if !used.Contains(name) {
			c.report(&UnusedLifetimeParamError{Name: name, Param: declared[name]})
		}
	}
}

// reportDuplicateLifetimeParams reports each parameter in params that repeats an earlier name.
func (c *checker) reportDuplicateLifetimeParams(params []*ast.LifetimeParam) {
	first := map[string]*ast.LifetimeParam{}
	for _, p := range params {
		if kept, seen := first[p.Name]; seen {
			c.report(&DuplicateLifetimeParamError{Name: p.Name, Param: p, First: kept})
			continue
		}
		first[p.Name] = p
	}
}

// checkDeclLifetimes reports each lifetime an interface or a type alias writes that its own
// `<…>` list does not bind. written holds the annotations in the declaration's body and
// `extends` clause. The bounds of both parameter lists are checked too. A signature inside
// written is checked where it resolves. binder names the declaration's kind for the message.
//
// c.declLifetimes must hold the declaration's own lifetimes.
func (c *checker) checkDeclLifetimes(binder string, ltParams []*ast.LifetimeParam, typeParams []*ast.TypeParam, written []ast.TypeAnn) {
	var col lifetimeUseCollector
	for _, p := range ltParams {
		for _, b := range p.Bounds {
			col.addLifetime(b)
		}
	}
	for _, p := range typeParams {
		for _, ann := range []ast.TypeAnn{p.UpperBound, p.LowerBound, p.Default} {
			if ann != nil {
				ann.Accept(&col)
			}
		}
	}
	for _, ann := range written {
		ann.Accept(&col)
	}
	c.reportUndeclaredDeclLifetimes(binder, ltParams, &col)
}

// reportUndeclaredDeclLifetimes reports each use in col that c.declLifetimes does not hold.
// ltParams is the declaration's `<'a>` list, which the message draws its suggestions from, and
// binder names the declaration's kind.
func (c *checker) reportUndeclaredDeclLifetimes(binder string, ltParams []*ast.LifetimeParam, col *lifetimeUseCollector) {
	declaredOrder := make([]string, 0, len(ltParams))
	for _, p := range ltParams {
		declaredOrder = append(declaredOrder, p.Name)
	}
	for _, u := range slices.Concat(col.uses, col.refArgs) {
		if _, ok := c.declLifetimes[u.Name]; ok {
			continue
		}
		c.report(&UndeclaredLifetimeError{
			Name:        u.Name,
			Suggestions: nearestLifetimes(u.Name, declaredOrder),
			hasClause:   len(ltParams) > 0,
			binder:      binder,
			span:        u.Span(),
		})
	}
}

// lifetimeUseCollector walks a signature's type annotations and records each `&'x`
// borrow's lifetime and each `'x fn` function type's lifetime as a use, keeping the
// LifetimeAnn node so the check reads its name and blames its span. It descends through
// nested borrows and object, tuple, and union annotations. A nested function annotation owns its
// own lifetime scope, so a name written inside one lands in nested instead, unless that
// annotation or one between binds the name itself.
//
// A borrow's `&'x` lifetime lands in uses, which drives both the undeclared and unused scans.
// A `'a` lifetime argument on a referenced type, the `'a` in `Ref<'a, T>`, lands in refArgs
// instead, which drives only the unused scan. The split keeps a genuine undeclared borrow an
// error while letting an alias argument recover through namedLifetime without an extra,
// misleading report, since a non-alias reference such as `Promise<'a, T>` rejects the lifetime
// on its own. The `'x Point` prefix form does not resolve onto a referenced type, so it interns
// nothing and is not collected.
type lifetimeUseCollector struct {
	ast.DefaultVisitor
	uses    []*ast.LifetimeAnn
	refArgs []*ast.LifetimeAnn
	nested  set.Set[string]
	// rebound holds, for each function annotation around the one being visited, the names its
	// `<…>` clause binds.
	rebound [][]*ast.LifetimeParam
}

func (v *lifetimeUseCollector) EnterTypeAnn(t ast.TypeAnn) bool {
	switch n := t.(type) {
	case *ast.RefTypeAnn:
		v.addLifetime(n.Lifetime)
		return true
	case *ast.TypeRefTypeAnn:
		// A lifetime argument on a referenced type counts as a use of a declared binder, so
		// `<'a>` used only inside `Ref<'a, T>` is not flagged unused. Record each into refArgs,
		// then descend into the type arguments for any nested borrow.
		for _, la := range n.LifetimeArgs {
			v.addRefArg(la)
		}
		return true
	case *ast.FuncTypeAnn:
		// The `'a` in `'a fn () -> R` sits outside the function type, so it is a use of this
		// signature's clause, and its own `<…>` clause scopes everything inside it.
		v.addLifetime(n.Lifetime)
		v.rebound = append(v.rebound, n.LifetimeParams)
		for _, p := range n.LifetimeParams {
			for _, b := range p.Bounds {
				v.addLifetime(b)
			}
		}
		return true
	default:
		return true
	}
}

func (v *lifetimeUseCollector) ExitTypeAnn(t ast.TypeAnn) {
	if _, ok := t.(*ast.FuncTypeAnn); ok {
		v.rebound = v.rebound[:len(v.rebound)-1]
	}
}

// addNested records a name written inside a function annotation, unless one of the function
// annotations around it binds that name. It reports whether the visitor is inside one.
func (v *lifetimeUseCollector) addNested(name string) bool {
	if len(v.rebound) == 0 {
		return false
	}
	for _, own := range v.rebound {
		if slices.ContainsFunc(own, func(p *ast.LifetimeParam) bool { return p.Name == name }) {
			return true
		}
	}
	if v.nested == nil {
		v.nested = set.NewSet[string]()
	}
	v.nested.Add(name)
	return true
}

// addLifetime records a borrow's lifetime as a use. A nil node is a bare `&` inferred
// borrow that carries no name, so it is skipped. `'static` is the outlives bottom and is
// never undeclared, so it is skipped too.
func (v *lifetimeUseCollector) addLifetime(node ast.LifetimeAnnNode) {
	switch n := node.(type) {
	case *ast.LifetimeAnn:
		if n.Name != "static" && !v.addNested(n.Name) {
			v.uses = append(v.uses, n)
		}
	}
}

// addRefArg records a generic-alias reference's lifetime argument as a use that only marks a
// declared binder used. A nil node carries no name and `'static` is never a binder, so both
// are skipped, matching addLifetime.
func (v *lifetimeUseCollector) addRefArg(node ast.LifetimeAnnNode) {
	switch n := node.(type) {
	case *ast.LifetimeAnn:
		if n.Name != "static" && !v.addNested(n.Name) {
			v.refArgs = append(v.refArgs, n)
		}
	}
}

// nearestLifetimes returns the declared siblings closest to name by Levenshtein edit
// distance, for an undeclared-lifetime typo suggestion. Only siblings within maxSuggest
// edits qualify, and among those only the minimum-distance ones are returned, in the
// siblings' first-appearance order. An empty result means no sibling is close enough to
// suggest. Lifetime names are short, often a single letter, so a small threshold keeps a
// `'c` typo pointing at `'a` or `'b` without suggesting an unrelated `'lifetime`.
func nearestLifetimes(name string, siblings []string) []string {
	const maxSuggest = 2
	best := maxSuggest + 1
	var out []string
	for _, s := range siblings {
		switch d := levenshtein(name, s); {
		case d < best:
			best = d
			out = []string{s}
		case d == best:
			out = append(out, s)
		}
	}
	if best > maxSuggest {
		return nil
	}
	return out
}

// levenshtein returns the edit distance between a and b, the least number of single-
// character insertions, deletions, or substitutions that turns one into the other. It
// runs the standard two-row dynamic program, keeping only the previous and current rows.
func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}
