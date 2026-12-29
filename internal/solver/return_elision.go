package solver

import (
	"slices"
	"strconv"
	"strings"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/printer"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// returnLifetimes is the elision in force for a lifetime that a signature's return type
// leaves out, while the return type's own level resolves. A function type inside the return
// type is a signature of its own, so its positions are outside this elision.
type returnLifetimes struct {
	// inputs are the distinct input lifetimes, the ones the receiver, the parameters and the
	// type parameters' bounds hold at the signature's own level.
	inputs []soltype.Lifetime
	// boundsOnly is true when every one of the inputs comes from the bound of a type parameter.
	// A returned borrow then takes a fresh lifetime tied to them.
	boundsOnly bool
	// borrow is the lifetime a returned borrow written with no lifetime takes: the borrowed
	// receiver's lifetime, or else the one input lifetime. It is nil when neither picks one.
	borrow soltype.Lifetime
	// owners names each parameter whose type holds an input lifetime, for the error a
	// returned borrow reports when borrow is nil.
	owners []string
	// suggestion is the signature to suggest in that error, or the empty string when there
	// is none to suggest.
	suggestion string
	// reported is set once the error is reported, so a return type with several borrows
	// reports it once.
	reported bool
	// output names the output this elision resolves, "the return type" or "the thrown type",
	// for the error a borrow reports when borrow is nil.
	output string
	// throwsSuggestion is the signature to suggest in that error for the throws clause, or
	// the empty string when there is none to suggest.
	throwsSuggestion string
	// binder holds the lifetime parameters elision gives the signature when the signature is a
	// function type, and is nil for any other signature.
	binder *elidedBinder
}

// elidedBinder is the list of lifetime parameters, each marked Elided, that a function type
// binds for the lifetimes it leaves out. It is built after the function type's parameters
// resolve, so named holds a parameter for each name of its `<…>` list they write.
type elidedBinder struct {
	named  []*soltype.LifetimeParam
	params []*soltype.LifetimeParam
}

// all returns the function type's whole binder, the named parameters first.
func (b *elidedBinder) all() []*soltype.LifetimeParam {
	return slices.Concat(b.named, b.params)
}

// param returns the binder's parameter for lt, or nil when it binds no such lifetime.
func (b *elidedBinder) param(lt soltype.Lifetime) *soltype.LifetimeParam {
	for _, lp := range b.all() {
		if soltype.Lifetime(lp.Var) == lt {
			return lp
		}
	}
	return nil
}

// throwsLifetimes returns the elision for the throws clause of the signature whose return
// type r is the elision for, or nil when r is nil because the signature has no input
// lifetime. A borrow the clause writes with no lifetime takes the same lifetime a returned
// borrow does, and reports its own error when elision picks none.
func (r *returnLifetimes) throwsLifetimes() *returnLifetimes {
	if r == nil {
		return nil
	}
	return &returnLifetimes{
		inputs:     r.inputs,
		boundsOnly: r.boundsOnly,
		borrow:     r.borrow,
		owners:     r.owners,
		suggestion: r.throwsSuggestion,
		output:     "the thrown type",
		binder:     r.binder,
	}
}

// newReturnLifetimes returns the elision for the return type of a signature whose receiver
// is receiver, nil for none, and whose parameters are params, written as recv and sig write
// them. head is how a suggested signature starts, such as `fn pick` for a function, `peek`
// for a method, or the empty string for `fn` alone. inScope holds the lifetime names an
// enclosing class or function binds, which a suggested lifetime must not reuse. implied holds the
// lifetimes that references to an interface or a type alias took without writing them, which a
// returned borrow takes only when there is no other input lifetime. typeParams are the
// signature's own. It returns nil when the signature has no input lifetime.
func newReturnLifetimes(
	receiver *soltype.FuncParam,
	params []*soltype.FuncParam,
	recv *ast.MethodReceiver,
	sig *ast.FuncSig,
	head string,
	inScope set.Set[string],
	implied set.Set[soltype.Lifetime],
	typeParams []*soltype.TypeParam,
) *returnLifetimes {
	r := &returnLifetimes{output: "the return type"}
	seen := map[soltype.Lifetime]bool{}
	// collect records the input lifetimes t holds and reports whether it holds one.
	collect := func(t soltype.Type) bool {
		c := &inputLifetimeCollector{}
		t.Accept(c, soltype.Negative)
		holds := false
		for _, lt := range c.lts {
			// 'static outlives every lifetime, so a returned borrow written with no lifetime
			// is never given it, and it does not count against the one-input rule.
			if _, static := lt.(*soltype.StaticLifetime); static {
				continue
			}
			holds = true
			if !seen[lt] {
				seen[lt] = true
				r.inputs = append(r.inputs, lt)
			}
		}
		return holds
	}
	if receiver != nil {
		collect(receiver.Type)
		if ref, ok := receiver.Type.(*soltype.RefType); ok {
			r.borrow = ref.Lt
		}
	}
	for i, p := range params {
		if collect(p.Type) && i < len(sig.Params) {
			written, _ := printer.Print(sig.Params[i].Pattern, printer.DefaultOptions())
			r.owners = append(r.owners, written)
		}
	}
	// A returned function may hold what a type parameter's bound allows, as the result of
	// `fn f<T: fn () -> number>(x: T) -> fn () -> number` does. A returned borrow takes the
	// receiver's or a parameter's lifetime over a bound's, so the bounds are added only once
	// borrow is settled.
	collectBounds := func() {
		for _, tp := range typeParams {
			if tp.UpperBound != nil {
				collect(tp.UpperBound)
			}
		}
	}
	// With no input lifetime, a returned borrow keeps a fresh lifetime that its uses decide,
	// since L1 lets a function return a borrow of its own local, as
	// `fn make() -> &{x: number} { val p = {x: 1} return &p }` does.
	if len(r.inputs) == 0 {
		collectBounds()
		if len(r.inputs) == 0 {
			return nil
		}
		r.boundsOnly = true
		return r
	}
	if r.borrow == nil {
		var candidates []soltype.Lifetime
		for _, lt := range r.inputs {
			if !implied.Contains(lt) {
				candidates = append(candidates, lt)
			}
		}
		if len(candidates) == 0 {
			candidates = r.inputs
		}
		if len(candidates) == 1 {
			r.borrow = candidates[0]
		}
	}
	if r.borrow == nil && len(r.owners) > 1 {
		r.suggestion = suggestLifetime(recv, sig, head, inScope, false)
		r.throwsSuggestion = suggestLifetime(recv, sig, head, inScope, true)
	}
	collectBounds()
	return r
}

// lifetimeNamesInScope returns the lifetime names bound where the checker is reading: those
// of the enclosing declaration, such as a class's `<'a>`, and those of enclosing functions.
func (c *checker) lifetimeNamesInScope() set.Set[string] {
	names := set.NewSet[string]()
	for _, scope := range []map[string]*soltype.LifetimeVar{c.namedLifetimes, c.declLifetimes, c.enclosingLifetimes} {
		for name := range scope {
			names.Add(name)
		}
	}
	return names
}

// returnBorrowLifetime returns the lifetime a borrow written with no lifetime takes at the
// return type's own level. It is a fresh lifetime tied to every input when all of them come from
// the bounds of type parameters. Under a throws clause's elision it is a fresh lifetime tied to every
// input. Otherwise, when elision picks none, it reports AmbiguousReturnLifetimeError
// against ann once and returns a fresh lifetime at lvl.
func (c *checker) returnBorrowLifetime(ann ast.Node, lvl int) soltype.Lifetime {
	r := c.retLts
	if r.borrow != nil {
		return r.borrow
	}
	if r.boundsOnly {
		// The result may borrow what an argument holds, as `x.p` does in
		// `fn f<T: J>(x: T) -> &{x: number} { return x.p }`.
		lt := c.ctx.freshLifetime(lvl)
		c.tieToInputs(lt)
		return lt
	}
	if !r.reported {
		r.reported = true
		c.report(&AmbiguousReturnLifetimeError{Output: r.output, Owners: r.owners, Suggestion: r.suggestion, Node: ann})
	}
	return c.ctx.freshLifetime(lvl)
}

// signatureHead returns how a signature suggested for node starts: `fn name` for a function
// declaration, the member's name for a method, and the empty string otherwise.
func signatureHead(node ast.Node, memberName string) string {
	if d, ok := node.(*ast.FuncDecl); ok {
		return "fn " + d.Name.Name
	}
	if memberName != "" {
		return memberName
	}
	return ""
}

// tieToInputs makes each input lifetime outlive lt, the lifetime of a function type the
// return type writes with no lifetime, so the returned function may hold any of the inputs.
// An input the signature leaves unnamed is made equal to lt, which a caller cannot tell
// apart from outliving it, since a borrow's lifetime may shrink at a call. The signature
// then renders one lifetime shared by those inputs and the result, as
// `fn <'a>(a: &'a Flat, b: &'a Flat) -> 'a fn () -> number`. A named input keeps its own
// lifetime and outlives lt, and 'static outlives every lifetime already.
func (c *checker) tieToInputs(lt soltype.Lifetime) {
	named := map[soltype.Lifetime]bool{}
	for _, v := range c.namedLifetimes {
		named[v] = true
	}
	for _, in := range c.retLts.inputs {
		if _, static := in.(*soltype.StaticLifetime); static {
			continue
		}
		c.ctx.constrainLt(in, lt)
		if !named[in] {
			c.ctx.constrainLt(lt, in)
		}
	}
}

// returnFuncLifetime returns the lifetime of a function type the return type writes with no
// lifetime. lt is a fresh lifetime. Inside a function type's return type it is the one input
// lifetime when there is one, or lt bound as a parameter every input outlives. When the function
// type does not bind one of several inputs, as 'x in
// `f: fn (a: &'x T, b: &T) -> fn () -> U` under an enclosing `<'x>`, no bound can say that input
// outlives lt, so it reports AmbiguousReturnLifetimeError against ann once. Otherwise it is lt
// tied to the inputs by tieToInputs.
func (c *checker) returnFuncLifetime(ann ast.Node, lt soltype.Lifetime) soltype.Lifetime {
	r := c.retLts
	if r.binder == nil {
		c.tieToInputs(lt)
		return lt
	}
	if len(r.inputs) == 1 {
		return r.inputs[0]
	}
	bound := make([]*soltype.LifetimeParam, len(r.inputs))
	for i, in := range r.inputs {
		if bound[i] = r.binder.param(in); bound[i] == nil {
			if !r.reported {
				r.reported = true
				c.report(&AmbiguousReturnLifetimeError{Output: r.output, Owners: r.owners, Suggestion: "", Node: ann})
			}
			return lt
		}
	}
	for _, lp := range bound {
		lp.Bounds = append(lp.Bounds, lt)
	}
	r.binder.params = append(r.binder.params, &soltype.LifetimeParam{Var: lt.(*soltype.LifetimeVar), Elided: true})
	return lt
}

// resolveReturnAnn resolves ann, a signature's return type, under the elision r gives a
// lifetime the return type leaves out.
func (c *checker) resolveReturnAnn(scope *Scope, ann ast.TypeAnn, lvl int, r *returnLifetimes) (soltype.Type, bool) {
	saved := c.retLts
	c.retLts = r
	defer func() { c.retLts = saved }()
	return c.resolveTypeAnn(scope, ann, lvl)
}

// suggestLifetime renders sig with a fresh lifetime added to its binder list, to the
// first parameter whose written type is a borrow with no lifetime, and to the return type,
// or to the throws clause when throws is set, which has to be such a borrow too. The lifetime is `'x`, or the first of `'x1`, `'x2`,
// and so on when sig or inScope already binds that name. recv is a method's receiver, nil for none, which leads
// the parameter list. head starts the rendering, as `fn pick` or `peek`, and `fn ` stands
// in when it is empty. It returns the empty string when sig has no such parameter or return
// type.
func suggestLifetime(recv *ast.MethodReceiver, sig *ast.FuncSig, head string, inScope set.Set[string], throws bool) string {
	target := sig.Return
	if throws {
		target = sig.Throws
	}
	out, ok := target.(*ast.RefTypeAnn)
	if !ok || out.Lifetime != nil {
		return ""
	}
	render := func(n ast.Node) string {
		written, _ := printer.Print(n, printer.CompactOptions())
		return written
	}
	taken := set.NewSet[string]()
	for name := range inScope {
		taken.Add(name)
	}
	for _, lp := range sig.LifetimeParams {
		taken.Add(lp.Name)
	}
	fresh := "x"
	for i := 1; taken.Contains(fresh); i++ {
		fresh = "x" + strconv.Itoa(i)
	}
	withX := func(ref *ast.RefTypeAnn) string {
		copied := *ref
		copied.Lifetime = ast.NewLifetimeAnn(fresh, ast.Span{})
		return render(&copied)
	}
	binders := []string{"'" + fresh}
	for _, lp := range sig.LifetimeParams {
		binders = append(binders, "'"+lp.Name)
	}
	for _, tp := range sig.TypeParams {
		binders = append(binders, tp.Name)
	}
	params := make([]string, len(sig.Params))
	added := false
	for i, p := range sig.Params {
		name := render(p.Pattern)
		if p.Optional {
			name += "?"
		}
		switch ref, isRef := p.TypeAnn.(*ast.RefTypeAnn); {
		case isRef && ref.Lifetime == nil && !added:
			params[i] = name + ": " + withX(ref)
			added = true
		case p.TypeAnn != nil:
			params[i] = name + ": " + render(p.TypeAnn)
		default:
			params[i] = name
		}
	}
	if !added {
		return ""
	}
	// A borrowed receiver gives a returned borrow its lifetime, so only a consuming one
	// reaches here.
	if recv != nil {
		self := "self"
		if recv.Mut {
			self = "mut self"
		}
		params = append([]string{self}, params...)
	}
	if head == "" {
		head = "fn "
	}
	rendered := head + "<" + strings.Join(binders, ", ") + ">(" + strings.Join(params, ", ") + ")"
	if !throws {
		return rendered + " -> " + withX(out)
	}
	if sig.Return != nil {
		rendered += " -> " + render(sig.Return)
	}
	return rendered + " throws " + withX(out)
}

// inputLifetimeCollector gathers, in order, the lifetimes a type holds outside any function
// type's parameters and return: a borrow's lifetime, a function type's own lifetime, and a
// class's or alias's lifetime arguments.
type inputLifetimeCollector struct {
	lts []soltype.Lifetime
	// depth counts the function types around the type being visited.
	depth int
}

func (c *inputLifetimeCollector) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.RefType:
		c.add(t.Lt)
	case *soltype.FuncType:
		c.add(t.Lt)
		c.depth++
	case *soltype.ClassType:
		c.add(t.Lt)
		for _, a := range t.LifetimeArgs {
			c.add(a)
		}
	case *soltype.AliasType:
		for _, a := range t.LifetimeArgs {
			c.add(a)
		}
	}
	return soltype.EnterResult{}
}

func (c *inputLifetimeCollector) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type {
	if _, ok := t.(*soltype.FuncType); ok {
		c.depth--
	}
	return t
}

// add records lt when it sits at the signature's own level. A nil lifetime holds no borrow.
func (c *inputLifetimeCollector) add(lt soltype.Lifetime) {
	if lt == nil || c.depth > 0 {
		return
	}
	if _, anon := lt.(*soltype.AnonLifetime); anon {
		return
	}
	c.lts = append(c.lts, lt)
}

// AmbiguousReturnLifetimeError reports a borrow that a return type or a throws clause writes
// with no lifetime when elision picks none: the signature has no borrowed receiver, and its
// parameters hold no lifetime or more than one. Node is the borrow, which carries the blame
// span.
type AmbiguousReturnLifetimeError struct {
	// Output names the output that writes the borrow, "the return type" or "the thrown type".
	Output string
	// Owners names each parameter whose type holds an input lifetime.
	Owners []string
	// Suggestion is a signature that writes the lifetime, or the empty string for none.
	Suggestion string
	Node       ast.Node
}

func (*AmbiguousReturnLifetimeError) isSolverError()        {}
func (e *AmbiguousReturnLifetimeError) Span() ast.Span      { return e.Node.Span() }
func (e *AmbiguousReturnLifetimeError) Related() []ast.Span { return nil }
func (e *AmbiguousReturnLifetimeError) Message() string {
	var msg string
	switch len(e.Owners) {
	case 0, 1:
		msg = e.Output + " borrows, and the signature's inputs hold several lifetimes, " +
			"so elision cannot tell which it takes; write a lifetime"
	default:
		quoted := make([]string, len(e.Owners))
		for i, o := range e.Owners {
			quoted[i] = "'" + o + "'"
		}
		msg = e.Output + " borrows from " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " +
			quoted[len(quoted)-1] + ", and elision cannot tell which; write a lifetime"
	}
	if e.Suggestion != "" {
		msg += ", as in `" + e.Suggestion + "`"
	}
	return msg
}
