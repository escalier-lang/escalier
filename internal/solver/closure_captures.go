package solver

import (
	"slices"
	"strings"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/liveness"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// This file records what a closure captures from the body it is written in. A closure that
// moves a local it captures takes that local when the closure is written, as a Rust `move`
// closure does. The closure owns the value from then on, and its body moves it out on the
// first call, so a call of the closure moves the binding it is stored in, as D2 decides.
//
//	fn f() {
//		val a: Array<number> = [1]
//		val g = fn() -> Array<number> { return a }  // moves `a` into `g`
//		val m = g()                                 // moves `g`
//		val n = g()                                 // ERROR: use of moved value 'g'
//	}

// recordClosureCaptures records each local of the current body that `closure` captures, for
// the scope the closure is written in:
//
//   - It emits the capture's ownership events. A closure that moves a module-level name its
//     module's function captures is a ModuleLevelMoveError, which the move event reports.
//   - It records the type of the local's binding in the event table's captureTypes.
//
// A capture whose type has value semantics records no more than its events, since a closure
// holding a primitive cannot see a later change to the binding it copied. A capture from a
// body further out records nothing, since this body's tables do not track it.
func (c *checker) recordClosureCaptures(scope *Scope, closure ast.Func) {
	// A closure written at module top level has no enclosing body. No body tables exist to
	// record its captures in.
	if c.fn == nil {
		return
	}

	// moved maps each captured name the closure's body moves to the expression that moves it.
	moved := c.capturesMovedBy[closure]

	for _, capture := range c.closureCaptures(closure) {
		// Resolve the captured name to its binding in the scope the closure is written in. A
		// name with no VarID is not a local the liveness pass tracks.
		b, found := scope.GetValue(capture.Name)
		if !found || b.VarID <= 0 {
			continue
		}

		// Skip a capture declared in a body further out. Each body numbers its own locals, so
		// the VarID of an outer local either is missing from this body's names or names a
		// different local here.
		root := liveness.VarID(b.VarID)
		if name, ok := c.fn.varIDNames[root]; !ok || name != capture.Name {
			continue
		}

		// Emit the ownership events for the capture. The dataflow pass reads them to check
		// the closure's borrow of the local against other uses of it, and to apply the move
		// of a local the closure's body moves.
		if eventRef, ok := c.eventStmtRef(); ok {
			c.emitCaptureFlows(closure, root, bindingDecl(b), bindingType(b), capture.IsMutable, moved[capture.Name], eventRef)
		}

		// A closure that captures a value such as a `number` holds its own copy. A later
		// change to the local cannot reach it, so nothing more is recorded.
		if isValueType(bindingType(b)) {
			continue
		}

		// The dataflow pass reads the type to decide whether a retained closure writes an
		// owned local.
		if t := c.eventTable(); t != nil {
			t.captureTypes[root] = bindingType(b)
		}
	}
}

// setClosureRetention gives ft, the type of `closure`, a lifetime when the closure holds a
// borrow, so its type reads `'a fn`. The closure holds a borrow when it captures one of these
// from a body it is written in:
//
//   - A `var` binding, or a binding it writes. Each call reads or writes the binding itself.
//   - A binding whose value is not a value type, such as an object. The closure reads it
//     through a borrow.
//   - A value that holds a function with a lifetime other than 'static, in a union, an object
//     property, or a type argument, as shortFuncLifetimes finds. That function's lifetime must
//     outlive the closure's.
//
// A binding of a value type in a `val` is copied into the closure, and a module-level binding
// lives for the whole program, so neither makes the closure hold a borrow. The lifetime is
// fresh at lvl. ft must be the closure's own type, not yet shared with any other type.
//
// The lifetime joins closureBorrows with the first capture that holds a borrow, for a
// FuncKeptForStaticError to name.
//
// A `val` binding whose type is still a type variable, such as an unannotated parameter, may
// turn out to hold a value type or an object. The closure takes a lifetime for it, and the
// lifetime joins tentativeClosures with the variables still undecided, for resolveStaticSlots to
// read once they settle.
//
// When each borrow the closure holds is of a local of the body it is written in, the lifetime
// joins that body's frameClosures, for ownReturnedClosures to read.
func (c *checker) setClosureRetention(scope *Scope, lvl int, closure ast.Func, ft *soltype.FuncType) {
	// borrowed is the first capture that holds a borrow.
	var borrowed closureBorrow
	// allLocal says each capture that holds a borrow could be declared at module level
	// instead, as closureBorrow's local describes. Moving only some of them leaves the
	// closure borrowing the rest.
	allLocal := true
	retain := func(name string, b ValueBinding) {
		// Declaring the binding at module level ends the borrow only when its value is
		// neither a borrow nor a function that borrows, and holds no borrow from outside
		// the body.
		_, isLocal := bindingDecl(b).(*ast.VarDecl)
		value := schemeBody(b.Schemes[0])
		_, isRef := value.(*soltype.RefType)
		local := isLocal && !c.inScript() && c.fn != nil && !isRef &&
			len(shortFuncLifetimes(value)) == 0 && c.holdsOnlyFrameBorrows(value)
		allLocal = allLocal && local
		if ft.Lt == nil {
			ft.Lt = c.ctx.freshLifetime(lvl)
			borrowed = closureBorrow{name: name}
		}
	}
	framed := c.fn != nil
	// keepable says each capture the closure borrows is a `val` or `var` of the body it is
	// written in, rather than a parameter or a binding of a script's top level, and has a VarID
	// for keepCaptureLoans to find its loans by.
	keepable := c.fn != nil && !c.inScript()
	// direct says some capture is borrowed by the closure itself, rather than only through a
	// function the capture holds.
	direct := false
	// locals holds the locals the closure borrows, as closureBorrow describes.
	var locals borrowedLocals
	// definite says some capture holds a borrow whatever its type settles to, and undecided
	// holds the type variables of the other captures that may hold one.
	definite := false
	var undecided []*soltype.TypeVarType
	for _, capture := range c.closureCaptures(closure) {
		b, found := scope.GetValue(capture.Name)
		// A binding with no VarID and no declaration of its own, such as a global the
		// prelude declares, is not a local. A parameter read by another parameter's default
		// has a declaration but no VarID yet, since the body's locals are numbered later.
		if !found || len(b.Schemes) != 1 || b.ModuleLevel || (b.VarID <= 0 && bindingDecl(b) == nil) {
			continue
		}
		// The scheme's own type keeps an unsolved variable as a variable, where the binding's
		// display type would render it as `never`.
		held := schemeBody(b.Schemes[0])
		v, isVar := held.(*soltype.TypeVarType)
		readOnly := b.Kind != ast.VarKind && !capture.IsMutable
		byBorrow := c.capturesByBorrow(held)
		var heldLts []soltype.Lifetime
		if held != nil {
			heldLts = shortFuncLifetimes(held)
		}
		direct = direct || !readOnly || isVar || byBorrow
		if readOnly && isVar {
			undecided = append(undecided, v)
		} else if !readOnly || byBorrow {
			definite = true
		}
		retained := len(heldLts) > 0
		if !readOnly || isVar || retained || byBorrow {
			retain(capture.Name, b)
			// A returned closure takes a local it captures, but not what a borrow or a closure
			// inside the local borrows from outside the body.
			framed = framed && c.isFrameLocal(capture.Name, b) && c.holdsOnlyFrameBorrows(held)
			_, isVarDecl := bindingDecl(b).(*ast.VarDecl)
			keepable = keepable && isVarDecl && b.VarID > 0
			if b.VarID > 0 {
				locals.roots = append(locals.roots, liveness.VarID(b.VarID))
				if b.Kind == ast.VarKind {
					locals.vars = append(locals.vars, borrowedVar{root: liveness.VarID(b.VarID), writes: capture.IsMutable})
				}
			}
			// A closure the capture holds borrows its own locals, which go with it.
			for _, lt := range heldLts {
				if lv, isLtVar := lt.(*soltype.LifetimeVar); isLtVar {
					inner := c.closureBorrows[lv].locals
					locals.roots = append(locals.roots, inner.roots...)
					locals.vars = append(locals.vars, inner.vars...)
				}
			}
		}
		// Instantiating a generalized binding mints fresh variables, so a binding whose type
		// holds no function with a lifetime is skipped before that. Instantiation keeps the shape of
		// the type, so it cannot add one.
		if !retained {
			continue
		}
		for _, lt := range shortFuncLifetimes(c.bindingValue(lvl, b)) {
			retain(capture.Name, b)
			c.ctx.constrainLt(lt, ft.Lt)
			definite = true
		}
	}
	lt, isVar := ft.Lt.(*soltype.LifetimeVar)
	if !isVar {
		return
	}
	if borrowed.name != "" {
		borrowed.viaFuncs = !direct
		borrowed.local = allLocal
		borrowed.keepable = keepable && framed
		borrowed.locals = locals
		if c.closureBorrows == nil {
			c.closureBorrows = map[*soltype.LifetimeVar]closureBorrow{}
		}
		c.closureBorrows[lt] = borrowed
	}
	if !definite && len(undecided) > 0 {
		if c.tentativeClosures == nil {
			c.tentativeClosures = map[*soltype.LifetimeVar][]*soltype.TypeVarType{}
		}
		c.tentativeClosures[lt] = undecided
	}
	if framed {
		if c.fn.frameClosures == nil {
			c.fn.frameClosures = set.NewSet[*soltype.LifetimeVar]()
		}
		c.fn.frameClosures.Add(lt)
	}
}

// closureBorrow is the capture that makes a closure hold a borrow. name is the captured
// binding's name. local says every binding the closure borrows is a `val` or `var` of a function
// body, which could be declared at module level instead. viaFuncs says the closure holds a
// borrow only through functions it captures, whose lifetimes bound the closure's from below.
// keepable says every capture the closure borrows is a `val` or `var` of the body it is written
// in that holds no borrow from outside that body, so a slot can keep the closure for 'static by
// keeping those borrows for the rest of the program, as keepCaptureLoans describes. locals lists
// the locals the closure borrows, including those a closure it captures borrows.
type closureBorrow struct {
	name     string
	local    bool
	viaFuncs bool
	keepable bool
	locals   borrowedLocals
}

// borrowedLocals lists the locals a closure borrows. roots holds each one. vars holds the `var`
// bindings among them, which the closure reads or writes as bindings. Such a binding may hold a
// value type that no loan tracks.
type borrowedLocals struct {
	roots []liveness.VarID
	vars  []borrowedVar
}

// borrowedVar is a `var` binding a closure borrows. writes says the closure assigns to it.
type borrowedVar struct {
	root   liveness.VarID
	writes bool
}

// shortFuncLifetimes returns the lifetimes retentionLifetimes finds in t other than 'static. A
// function whose lifetime is 'static outlives any closure that captures it. A nil t holds
// none.
func shortFuncLifetimes(t soltype.Type) []soltype.Lifetime {
	if t == nil {
		return nil
	}
	return slices.DeleteFunc(retentionLifetimes(t), isStaticFuncLt)
}

// isFrameLocal reports whether b, the binding name resolves to, is a local of the body being
// walked rather than of a body further out. Each body numbers its own locals, so the VarID of
// an outer local either is missing from this body's names or names a different local here. A
// closure's body defines each of its captures as a parameter, so a capture is excluded too. A
// capture belongs to the body the closure is written in, and every call of the closure shares
// it.
func (c *checker) isFrameLocal(name string, b ValueBinding) bool {
	id := liveness.VarID(b.VarID)
	local, ok := c.fn.varIDNames[id]
	return ok && local == name && !c.fn.captureVarIDs.Contains(id)
}

// holdsOnlyFrameBorrows reports whether every borrow a value of type t holds is of a local of
// the current body. The walk reads each borrow, each function with a lifetime, and
// each class or alias lifetime argument in t, and the bounds of each type variable it reaches.
// It does not enter a function type, since a function's parameters and result are not values
// it holds. A function's lifetime must belong to a closure in the body's
// frameClosures, since a closure's lifetime does not record what it captures. Any other
// lifetime must satisfy isFrameLifetime. A borrow in a variable's upper bound says the value a
// caller supplies is a borrow, so it is never a borrow of a local.
func (c *checker) holdsOnlyFrameBorrows(t soltype.Type) bool {
	if t == nil {
		return true
	}
	v := &frameBorrowVisitor{c: c, ok: true, vars: set.NewSet[*soltype.TypeVarType]()}
	t.Accept(v, soltype.Positive)
	return v.ok
}

// frameBorrowVisitor is the visitor holdsOnlyFrameBorrows runs.
type frameBorrowVisitor struct {
	c    *checker
	ok   bool
	vars set.Set[*soltype.TypeVarType]
	// upper is set while the walk reads a variable's upper bounds.
	upper bool
}

func (v *frameBorrowVisitor) EnterType(t soltype.Type, pol soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.RefType:
		if t.Lt != nil && (v.upper || !v.c.isFrameLifetime(t.Lt)) {
			v.ok = false
		}
	case *soltype.FuncType:
		if t.Lt != nil {
			lt, isVar := t.Lt.(*soltype.LifetimeVar)
			v.ok = v.ok && !v.upper && isVar && v.c.fn.frameClosures != nil && v.c.fn.frameClosures.Contains(lt)
		}
		return soltype.EnterResult{SkipChildren: true}
	case *soltype.ClassType:
		v.lifetimeArgs(t.LifetimeArgs)
	case *soltype.AliasType:
		v.lifetimeArgs(t.LifetimeArgs)
	case *soltype.TypeVarType:
		if !v.vars.Contains(t) {
			v.vars.Add(t)
			for _, b := range t.LowerBounds {
				b.Accept(v, pol)
			}
			upper := v.upper
			v.upper = true
			for _, b := range t.UpperBounds {
				b.Accept(v, pol)
			}
			v.upper = upper
		}
	}
	return soltype.EnterResult{}
}

func (*frameBorrowVisitor) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// lifetimeArgs clears ok when one of lts is not a frame lifetime.
func (v *frameBorrowVisitor) lifetimeArgs(lts []soltype.Lifetime) {
	for _, lt := range lts {
		if !v.c.isFrameLifetime(lt) {
			v.ok = false
		}
	}
}

// isFrameLifetime reports whether lt belongs to the current body. It does when lt is a variable
// minted after the body's parameters resolved, and so is each of its lower bounds, read through
// their own lower bounds. A lifetime with a parameter's lifetime among its lower bounds borrows
// what the parameter borrows.
func (c *checker) isFrameLifetime(lt soltype.Lifetime) bool {
	seen := set.NewSet[*soltype.LifetimeVar]()
	pending := []soltype.Lifetime{lt}
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		v, isVar := cur.(*soltype.LifetimeVar)
		if !isVar || v.ID < c.fn.bodyLtMark {
			return false
		}
		if seen.Contains(v) {
			continue
		}
		seen.Add(v)
		pending = append(pending, v.LowerBounds...)
	}
	return true
}

// noteFrameClosureRead adds the lifetime of t, the value a read of b resolved to, to
// the current body's frameClosures when b holds a closure whose lifetime is already there.
// Reading a generalized binding copies its type with fresh lifetimes, and the copy is the same
// closure.
func (c *checker) noteFrameClosureRead(b ValueBinding, t soltype.Type) {
	if c.fn == nil || c.fn.frameClosures == nil || len(b.Schemes) != 1 {
		return
	}
	held, isFn := schemeBody(b.Schemes[0]).(*soltype.FuncType)
	if !isFn {
		return
	}
	heldLt, isVar := held.Lt.(*soltype.LifetimeVar)
	if !isVar || !c.fn.frameClosures.Contains(heldLt) {
		return
	}
	if read, isFn := t.(*soltype.FuncType); isFn {
		if readLt, isVar := read.Lt.(*soltype.LifetimeVar); isVar {
			c.fn.frameClosures.Add(readLt)
		}
	}
}

// ownReturnedClosures replaces each return of the current body with a copy in which every
// closure whose lifetime is in the body's frameClosures has no lifetime. Such a closure borrows
// only locals of the body, and a returned closure takes what it captures, as F3 states, so it
// holds no borrow once it is returned. A closure returned through a local, as in `return f`
// after `val f = fn () { … }`, is reached through the lower bounds of the local's type, and
// that return becomes the copies of those bounds. The closure's own type is left as it is,
// since the binding and the expression that made it still hold it. It must run before the
// returns are joined into the function's result.
func (c *checker) ownReturnedClosures() {
	if c.fn.frameClosures == nil {
		return
	}
	v := &returnedClosureOwner{frame: c.fn.frameClosures}
	for i, t := range c.fn.returns {
		if t != nil {
			c.fn.returns[i] = t.Accept(v, soltype.Positive)
		}
	}
}

// returnedClosureOwner is the visitor ownReturnedClosures runs.
type returnedClosureOwner struct {
	frame set.Set[*soltype.LifetimeVar]
}

func (v *returnedClosureOwner) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.TypeVarType:
		if owned, ok := v.ownedLowerBounds(t); ok {
			return soltype.EnterResult{Type: owned, SkipChildren: true}
		}
	case *soltype.FuncType:
		// A function's result is left as it is. A closure that a returned closure returns
		// borrows what the returned closure took, and every call of that closure shares it.
		return soltype.EnterResult{Type: v.owned(t), SkipChildren: true}
	}
	return soltype.EnterResult{}
}

func (*returnedClosureOwner) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }

// owned returns a copy of ft with no lifetime when its lifetime is in the frame, and ft
// otherwise.
func (v *returnedClosureOwner) owned(ft *soltype.FuncType) soltype.Type {
	lt, isVar := ft.Lt.(*soltype.LifetimeVar)
	if !isVar || !v.frame.Contains(lt) {
		return ft
	}
	copied := *ft
	copied.Lt = nil
	return &copied
}

// ownedLowerBounds returns the union of the owned copies of the functions that flow into tv,
// read through any variables among its lower bounds. It returns false when a lower bound is not
// a function, or when no lower bound is a closure in the frame, so tv stays as it is.
func (v *returnedClosureOwner) ownedLowerBounds(tv *soltype.TypeVarType) (soltype.Type, bool) {
	seen := set.NewSet[*soltype.TypeVarType]()
	pending := []*soltype.TypeVarType{tv}
	var parts []soltype.Type
	changed := false
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen.Contains(cur) {
			continue
		}
		seen.Add(cur)
		for _, lb := range cur.LowerBounds {
			switch lb := lb.(type) {
			case *soltype.TypeVarType:
				pending = append(pending, lb)
			case *soltype.FuncType:
				owned := v.owned(lb)
				changed = changed || owned != soltype.Type(lb)
				parts = append(parts, owned)
			default:
				return nil, false
			}
		}
	}
	if !changed {
		return nil, false
	}
	if len(parts) == 1 {
		return parts[0], true
	}
	return newUnion(nil, parts), true
}

// capturesByBorrow reports whether a closure reads a captured `val` binding of type t through a
// borrow. A value type such as a primitive or a promise is copied into the closure instead. A
// function is a value type too, and the lifetime on its type decides whether it holds a
// borrow.
func (c *checker) capturesByBorrow(t soltype.Type) bool {
	switch t := t.(type) {
	case nil, *soltype.FuncType:
		return false
	case *soltype.ClassType:
		return t.Name != c.ctx.promiseClass
	}
	return !isValueType(t)
}

// movedCaptures maps the name of each local of the enclosing body that the current closure
// moves, wholly or in part, to the expression that moves it. A closure's captures are
// parameters of its body, so the closure moves one where its body's settled events move a
// place under it. Only a capture of a concrete owned type counts. The first move of a capture
// in the order the walk emitted them is the one returned. The current body must be a closure
// whose events are settled, since its captures are locals of the body that encloses it.
func (c *checker) movedCaptures() map[string]ast.Node {
	t := c.eventTable()
	if t == nil {
		return nil
	}

	var moved map[string]ast.Node
	for _, ev := range t.list() {
		mv, ok := ev.(*moveEvent)
		if !ok {
			continue
		}
		root := mv.place.root
		// A capture whose type is a bare type variable may hold a value type, so the closure
		// is not taken to move it.
		if !c.fn.captureVarIDs.Contains(root) || !c.isConcreteOwned(c.fn.varIDTypes[root]) {
			continue
		}
		name := c.fn.varIDNames[root]
		if _, seen := moved[name]; seen {
			continue
		}
		if moved == nil {
			moved = map[string]ast.Node{}
		}
		moved[name] = mv.node
	}
	return moved
}

// funcMovesCaptures reports whether decl declares a closure whose body moves a local it
// captures. decl is a script's `fn` declaration, or a `val`/`var` declaration whose initializer
// is the function expression.
func (c *checker) funcMovesCaptures(decl ast.Node) bool {
	if vd, ok := decl.(*ast.VarDecl); ok {
		decl = vd.Init
	}
	fn, ok := decl.(ast.Func)
	return ok && len(c.capturesMovedBy[fn]) > 0
}

// staticSlotReq requires a function type to fit a slot that keeps it for 'static, such as a
// `'static fn` parameter or a module-level binding annotated `fn () -> undefined`. sub is the
// source, whose lifetime is not 'static, and super is the slot's type. The function fits when it
// holds no borrow, or when each borrow it holds can be kept for the rest of the program.
//
// requireStaticSlot fills sub and super. takeStaticSlots fills the rest from the constraint site:
//
//   - site is the node the constraint was checked at.
//   - fn is the body the site is in, and nil outside one.
//   - value and keeper are what keptValue returns.
//   - store is the store to note in fn's event table when the slot keeps the source's borrows
//     and the table holds no store of value yet. It is nil for a call argument until
//     noteRetainedClosureArgs sets it.
type staticSlotReq struct {
	sub, super *soltype.FuncType

	site   ast.Node
	fn     *funcCtx
	value  ast.Expr
	keeper ast.Node
	store  *retainedStore
}

// requireStaticSlot queues the requirement that sub fits the 'static slot super and bounds sub's
// lifetime by 'static, so a call-only parameter or a signature's lifetime that reaches the slot
// is reported by its own check. The entry rolls back with the active probe.
func (c *Context) requireStaticSlot(sub, super *soltype.FuncType) {
	c.constrainLt(sub.Lt, soltype.Static)
	c.queueStaticSlots(&staticSlotReq{sub: sub, super: super})
}

// queueStaticSlots appends reqs to staticSlots. They roll back with the active probe.
func (c *Context) queueStaticSlots(reqs ...*staticSlotReq) {
	if c.probe != nil && len(reqs) > 0 {
		queueLen := len(c.staticSlots)
		// The checker may have taken the queue since, which leaves it shorter.
		c.probe.onRollback(func() { c.staticSlots = c.staticSlots[:min(queueLen, len(c.staticSlots))] })
	}
	c.staticSlots = append(c.staticSlots, reqs...)
}

// requeue puts the requirements of a discarded trial back on staticSlots and returns the trial's
// errors, for a caller that reports the trial's outcome as its own.
func (c *Context) requeue(r trialResult) []SolverError {
	c.queueStaticSlots(r.slots...)
	return r.errs
}

// takeStaticSlots moves each requirement the engine queued to the checker's staticSlots, with
// the constraint node n as its site.
func (c *checker) takeStaticSlots(n ast.Node) {
	reqs := c.ctx.staticSlots
	c.ctx.staticSlots = nil
	for _, req := range reqs {
		req.site, req.fn = n, c.fn
		req.value, req.keeper = c.keptValue(req)
		// noteRetainedClosureArgs builds the store of a call argument. An assignment or a
		// declaration gets its store here, since a slot it fills keeps the closure from then on.
		if via := slotVia(req.keeper); via != "" {
			if at, ok := c.eventStmtRef(); ok {
				req.store = c.newRetainedStore(retainedStore{via: via, expr: req.value, at: at})
			}
		}
		c.staticSlots = append(c.staticSlots, req)
	}
}

// slotVia returns the phrase a diagnostic names a closure by that keeper, an assignment or a
// declaration, stores in a slot. It returns "" for any other node.
func slotVia(keeper ast.Node) string {
	switch keeper := keeper.(type) {
	case *ast.BinaryExpr:
		if text := placeText(keeper.Left); text != "" {
			return closureVia(strings.Trim(text, "`"))
		}
		return "the slot"
	case *ast.VarDecl:
		if ip, isIdent := keeper.Pattern.(*ast.IdentPat); isIdent {
			return closureVia(ip.Name)
		}
		return "the slot"
	}
	return ""
}

// staticSlotsOf returns the unresolved requirements that value, a value of the current body, fits
// a slot.
func (c *checker) staticSlotsOf(value ast.Expr) []*staticSlotReq {
	var out []*staticSlotReq
	for _, req := range c.staticSlots {
		if req.value == value && req.fn == c.fn {
			out = append(out, req)
		}
	}
	return out
}

// resolveStaticSlots decides each queued 'static-slot requirement by reading where the lifetime
// of its source comes from, as funcLtSources finds:
//
//   - A source reaching only call-only parameters and signature lifetimes is reported by
//     checkCallOnlyParams or the signature's lifetime checks, so the requirement is dropped.
//   - A closure in tentativeClosures whose captures all settled to value types copies them, so it
//     holds no borrow. A source reaching only such closures meets the requirement.
//   - A slot that can keep the borrows of every closure the source reaches keeps them, as
//     keepCaptures describes.
//   - Any other source is a FuncKeptForStaticError. An error that repeats the message and span of
//     one already reported is dropped.
//
// It also clears keeperOf. It must run once the enclosing component has solved, since a use later
// in a body can settle a captured type, and before the dataflow pass, which reads the stores
// keepCaptures marks.
func (c *checker) resolveStaticSlots() {
	reqs := c.staticSlots
	c.staticSlots = nil
	type diagnostic struct {
		span ast.Span
		msg  string
	}
	reported := set.NewSet[diagnostic]()
	if len(reqs) > 0 {
		// An earlier call may have reported the same error, so its reports are read back.
		for _, e := range c.errs {
			if kept, ok := e.(*FuncKeptForStaticError); ok {
				reported.Add(diagnostic{kept.Span(), kept.Message()})
			}
		}
	}
	for _, req := range reqs {
		src := c.funcLtSources(req.sub.Lt)
		src.closures = slices.DeleteFunc(src.closures, c.closureSettled)
		if len(src.closures) == 0 && !src.other {
			continue
		}
		if c.keepCaptures(req, src) {
			continue
		}
		req.dropStores()
		err := c.funcKeptError(req, src)
		d := diagnostic{err.Span(), err.Message()}
		if reported.Contains(d) {
			continue
		}
		reported.Add(d)
		c.errs = append(c.errs, err)
	}
	c.keeperOf = nil
}

// funcKeptError returns the error that reports req, whose source comes from src. It names the
// first borrowing capture of the first closure in src that has one.
func (c *checker) funcKeptError(req *staticSlotReq, src funcLtSourceSet) *FuncKeptForStaticError {
	err := &FuncKeptForStaticError{Sub: req.sub, Super: req.super, prov: c.prov, inferred: c.isInferredSlot(req)}
	err.source, err.keeper, err.site = c.funcKeptNames(req)
	for _, lt := range src.closures {
		if b, found := c.closureBorrows[lt]; found {
			err.borrowed, err.local = b.name, b.local
			break
		}
	}
	return err
}

// isInferredSlot reports whether req's slot has the type of a closure, which an unannotated
// binding took from its initializer, rather than a written type.
func (c *checker) isInferredSlot(req *staticSlotReq) bool {
	_, inferred := c.nodeOfType(req.super).(*ast.FuncExpr)
	return inferred
}

// keepCaptures reports whether req's slot can keep the borrows of each closure its source holds a
// borrow through, and marks the stores of the value it keeps when it can. It can when the source
// holds a borrow only through closures written in the body of the site whose captures are all
// keepable, as closureBorrow describes, and none of them is in tentativeClosures. The slot must
// also be a written type that an argument or an assigned value fills.
//
// The dataflow pass then keeps each loan the closures hold of those locals for the rest of the
// program, as keepCaptureLoans describes.
func (c *checker) keepCaptures(req *staticSlotReq, src funcLtSourceSet) bool {
	// A slot whose type an unannotated binding took from a closure keeps nothing for 'static.
	if req.fn == nil || req.keeper == nil || src.other || c.isInferredSlot(req) {
		return false
	}
	var locals borrowedLocals
	for _, lt := range src.closures {
		// Whether a tentative closure is keepable was judged before the types of its captures
		// settled, so a capture may hold a borrow from outside the body.
		if _, tentative := c.tentativeClosures[lt]; tentative {
			return false
		}
		b, found := c.closureBorrows[lt]
		if !found || !b.keepable || req.fn.frameClosures == nil || !req.fn.frameClosures.Contains(lt) {
			return false
		}
		locals.roots = append(locals.roots, b.locals.roots...)
		locals.vars = append(locals.vars, b.locals.vars...)
	}
	t := req.fn.events
	if t == nil || t.cfg == nil {
		return true
	}
	noted := false
	for _, store := range t.retained {
		switch {
		case store.expr != req.value:
		case store.call == nil || store.static:
			store.keep(locals)
			noted = true
		default:
			// The store holds the value for a lifetime such as 'a, which another slot of the
			// same parameter has. The closures in that slot still need it.
			store.keptRoots = append(store.keptRoots, locals.roots...)
		}
	}
	if !noted && req.store != nil {
		req.store.keep(locals)
		t.retained = append(t.retained, req.store)
	}
	return true
}

// dropStores removes each store of req's value into a module-level binding from the body's event
// table, since the store is itself an error. A call's stores stay, because the parameter's own
// lifetimes keep the argument there.
func (req *staticSlotReq) dropStores() {
	if req.fn == nil || req.fn.events == nil || req.value == nil {
		return
	}
	t := req.fn.events
	t.retained = slices.DeleteFunc(t.retained, func(store *retainedStore) bool {
		return store.expr == req.value && store.call == nil
	})
}

// keptValue returns the value req's slot receives, an argument or an assigned or declared
// value, and the call, assignment, or declaration that receives it. It returns nil for both
// when keeperOf names neither the source's own node nor req's site. An assignment that is the
// site stands for the value it assigns. The source's node comes first, since a rest argument is
// checked with the whole call as the site, and that call can itself be an argument of another
// call.
func (c *checker) keptValue(req *staticSlotReq) (ast.Expr, ast.Node) {
	site := req.site
	if assign, ok := site.(*ast.BinaryExpr); ok && assign.Op == ast.Assign {
		site = assign.Right
	}
	for _, n := range []ast.Node{c.nodeOfType(req.sub), site} {
		if e, isExpr := n.(ast.Expr); isExpr {
			if k, found := c.keeperOf[e]; found {
				return e, k
			}
		}
	}
	return nil, nil
}

// noteKeeper records keeper, a call, an assignment, or a declaration, as what keeps value,
// one of its arguments, the value it assigns, or the value it initializes, in keeperOf.
func (c *checker) noteKeeper(value ast.Expr, keeper ast.Node) {
	if value == nil {
		return
	}
	if c.keeperOf == nil {
		c.keeperOf = map[ast.Expr]ast.Node{}
	}
	c.keeperOf[value] = keeper
}

// funcKeptNames returns the phrases an error names req's source and the slot that keeps it by. The
// source is "`show`" when the blamed expression reads the binding `show`, "this closure" when
// it is a closure, and "this function" otherwise. The blamed expression is the node of the
// source's type, or the site when that node is missing or in another source, as Span blames.
// The keeper is the callee of a call, the target of an assignment, or the binding a
// declaration initializes, and "" otherwise.
//
// blamedSite is the site the error should blame. It is req's site, or the value an assigning site
// assigns, so the error blames the value.
func (c *checker) funcKeptNames(req *staticSlotReq) (source, keeper string, blamedSite ast.Node) {
	blamedSite = req.site
	site := req.site
	// An argument or an assigned value is checked with the value as the site, so the call
	// or the assignment it belongs to keeps it.
	if req.keeper != nil {
		site = req.keeper
	}
	switch site := site.(type) {
	case *ast.CallExpr:
		if name := calleeName(site.Callee); name != "" {
			keeper = "`" + name + "`"
		}
	case *ast.BinaryExpr:
		if site.Op == ast.Assign {
			keeper = placeText(site.Left)
			blamedSite = site.Right
		}
	case *ast.VarDecl:
		if ip, isIdent := site.Pattern.(*ast.IdentPat); isIdent {
			keeper = "`" + ip.Name + "`"
		}
	}
	blamed := blamedSite
	if n, ok := c.prov.NodeFor(req.sub); ok && (blamedSite == nil || n.Span().SourceID == blamedSite.Span().SourceID) {
		blamed = n
	}
	source = "this function"
	switch n := blamed.(type) {
	case *ast.IdentExpr:
		source = "`" + n.Name + "`"
	case *ast.FuncExpr:
		source = "this closure"
	}
	return source, keeper, blamedSite
}

// nodeOfType returns the node t's provenance names, or nil when it names none.
func (c *checker) nodeOfType(t soltype.Type) ast.Node {
	if n, ok := c.prov.NodeFor(t); ok {
		return n
	}
	return nil
}

// placeText renders a place written as a name or a chain of property reads, as "`registry.cb`",
// and returns "" for any other expression.
func placeText(e ast.Expr) string {
	var parts []string
	for {
		switch cur := e.(type) {
		case *ast.IdentExpr:
			parts = append([]string{cur.Name}, parts...)
			return "`" + strings.Join(parts, ".") + "`"
		case *ast.MemberExpr:
			parts = append([]string{cur.Prop.Name}, parts...)
			e = cur.Object
		default:
			return ""
		}
	}
}

// closureSettled reports whether lt is the lifetime of a closure in tentativeClosures whose every
// type variable settled to a value type.
func (c *checker) closureSettled(lt *soltype.LifetimeVar) bool {
	vars, tentative := c.tentativeClosures[lt]
	if !tentative {
		return false
	}
	for _, v := range vars {
		// A variable no caller fills, as `val n = count()` holds, holds only the values
		// that flow into it, so its lower bounds decide it too.
		heldValues := !c.openVars.Contains(v) && c.holdsOnlyValueTypes(v, set.NewSet[*soltype.TypeVarType]())
		if !settlesToValueType(v) && !heldValues {
			return false
		}
	}
	return true
}

// funcLtSourceSet is what funcLtSources found a function lifetime to come from.
type funcLtSourceSet struct {
	// closures holds the lifetimes of the closures reached, the ones closureBorrows or
	// tentativeClosures holds.
	closures []*soltype.LifetimeVar
	// other says a source was reached that is neither a closure, a call-only parameter, nor a
	// lifetime a signature names, such as the lifetime of a declared function's result.
	other bool
}

// funcLtSources reads where the function lifetime lt comes from. The walk follows the lifetime
// an instantiation copied, the lifetime an extrusion proxied, and each lower bound. It stops at
// the lifetime of a closure that borrows a capture itself, at a call-only parameter's lifetime,
// and at a lifetime a signature names. A lifetime with no lower bound, no proxied origin, and no
// copy left to read counts as other. 'static is no source.
func (c *checker) funcLtSources(lt soltype.Lifetime) funcLtSourceSet {
	var out funcLtSourceSet
	seen := set.NewSet[*soltype.LifetimeVar]()
	pending := []soltype.Lifetime{lt}
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		v, isVar := cur.(*soltype.LifetimeVar)
		if !isVar {
			if !isStaticFuncLt(cur) {
				out.other = true
			}
			continue
		}
		if seen.Contains(v) {
			continue
		}
		seen.Add(v)
		// A closure that borrows only through functions it captures is read through to those
		// functions, so a call-only parameter it captures is reported by the parameter's check.
		cb, borrows := c.closureBorrows[v]
		_, tentative := c.tentativeClosures[v]
		if (borrows && !cb.viaFuncs) || tentative {
			out.closures = append(out.closures, v)
			continue
		}
		if _, callOnly := c.callOnlyDepth[v]; callOnly || c.isSignatureLt(v) {
			continue
		}
		next := slices.Clone(v.LowerBounds)
		origin, proxied := c.ctx.ltProxyOrigin[v]
		if proxied {
			next = append(next, origin)
		}
		// A copy an instantiation made is the same lifetime as the one it copies, so only a
		// copy not yet read leads anywhere new.
		copies := c.ctx.ltCopies[v]
		for _, copied := range copies {
			if !seen.Contains(copied) {
				next = append(next, copied)
			}
		}
		// A lifetime with no lower bound and no proxied origin is a source of its own, such as a
		// declared function's result lifetime, unless a copy of it has a source. The walk reads
		// that copy's sources, even when an earlier step already read the copy.
		if len(v.LowerBounds) == 0 && !proxied && !c.copyHasSource(v) {
			out.other = true
		}
		pending = append(pending, next...)
	}
	return out
}

// copyHasSource reports whether a lifetime that v is a copy of, or that is a copy of v, read
// through further copies, has a lower bound, a proxied origin, or is a lifetime funcLtSources
// classifies: a closure's, a call-only parameter's, or a signature's.
func (c *checker) copyHasSource(v *soltype.LifetimeVar) bool {
	seen := set.FromSlice([]*soltype.LifetimeVar{v})
	pending := slices.Clone(c.ctx.ltCopies[v])
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen.Contains(cur) {
			continue
		}
		seen.Add(cur)
		_, proxied := c.ctx.ltProxyOrigin[cur]
		_, borrows := c.closureBorrows[cur]
		_, tentative := c.tentativeClosures[cur]
		_, callOnly := c.callOnlyDepth[cur]
		if len(cur.LowerBounds) > 0 || proxied || borrows || tentative || callOnly || c.isSignatureLt(cur) {
			return true
		}
		pending = append(pending, c.ctx.ltCopies[cur]...)
	}
	return false
}

// settlesToValueType reports whether every value v can hold is a value type, because one of
// its upper bounds, read through any variables they name, is a value type. A subtype of a
// primitive is a primitive, so the bound decides it. A lower bound does not, since a caller
// may still pass a value the body never saw.
func settlesToValueType(v *soltype.TypeVarType) bool {
	seen := set.NewSet[*soltype.TypeVarType]()
	pending := []*soltype.TypeVarType{v}
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen.Contains(cur) {
			continue
		}
		seen.Add(cur)
		for _, ub := range cur.UpperBounds {
			if next, isVar := ub.(*soltype.TypeVarType); isVar {
				pending = append(pending, next)
			} else if isValueType(ub) {
				return true
			}
		}
	}
	return false
}
