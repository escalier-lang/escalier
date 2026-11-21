package solver

import (
	"fmt"
	"slices"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/liveness"
	"github.com/escalier-lang/escalier/internal/printer"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// This file holds the diagnostics of the exclusivity rules E2 and E3 in
// planning/ownership_rules/requirements.md, which the dataflow pass in ownership_dataflow.go
// reports, and the check that each borrow is written, as F4 states.
//
// Data a borrow can write through may not be reachable at the same time through a borrow that
// expects it to hold still. A mutable borrow beside an immutable one is the pair that breaks.
// The immutable view promises stability and the mutable view can take it away. Two mutable
// borrows of one value are allowed, since both views agree the data can change, and with one
// thread neither can observe a tear. Two immutable borrows are fine, since neither writes.

// BorrowAliasError reports two borrows of overlapping data live at once that disagree about
// whether it can change, so one can write through its view and the other expects it to hold
// still.
type BorrowAliasError struct {
	// First is the borrow already live and Second the one the error is blamed on, since it is
	// where the program first holds two views. Exactly one of them is mutable, since a
	// conflicting pair is one mutable borrow beside one immutable borrow.
	First  BorrowSide
	Second BorrowSide
	node   ast.Node
	first  ast.Span
}

// BorrowSide describes one of the two borrows a BorrowAliasError names.
type BorrowSide struct {
	// Place is what the borrow reaches, `x` for a whole binding and `x.a` for a field. The two
	// sides' places overlap and are often equal, but a borrow of a whole binding conflicts with
	// a borrow of one of its fields, and then naming only one of them leaves the reader hunting
	// for the other.
	Place string
	// Mut says whether a write can go through the borrow.
	Mut bool
	// Via names the closure a call may run, when the borrow is that closure's access to what it
	// captures during the call. It is a phrase closureVia or retainedVia returns, and is empty
	// for a borrow the program writes. Runs marks a closure the call is sure to run, because the
	// call's callee names it.
	Via  string
	Runs bool
	// Kept names the slot that keeps the borrow for the rest of the program, when it is a kept
	// closure's capture. It is a phrase closureVia or retainedVia returns, and is empty for any
	// other borrow.
	Kept string
}

func (*BorrowAliasError) isSolverError()        {}
func (e *BorrowAliasError) Span() ast.Span      { return e.node.Span() }
func (e *BorrowAliasError) Related() []ast.Span { return []ast.Span{e.first} }
func (e *BorrowAliasError) Message() string {
	first, second := e.First, e.Second
	// One place covers both borrows when they name the same data, so "it" is unambiguous.
	// Where the two differ the other place is named, since the reader cannot otherwise tell
	// which part of the binding the live borrow holds.
	held := "it is"
	if first.Place != second.Place {
		held = fmt.Sprintf("'%s' is", first.Place)
	}
	// A kept borrow names the slot that keeps it, after the kind of the borrow it describes.
	firstKind, secondKind := kindName(first.Mut), kindName(second.Mut)
	if first.Kept != "" {
		firstKind += " by " + first.Kept
	}
	if second.Kept != "" {
		secondKind += " for " + second.Kept
	}
	if second.Via != "" {
		if second.Mut {
			return fmt.Sprintf("this call %s %s, which writes '%s' while %s borrowed as %s", runsVerb(second.Runs), second.Via, second.Place, held, firstKind)
		}
		return fmt.Sprintf("this call %s %s, which reads '%s' while %s borrowed as %s", runsVerb(second.Runs), second.Via, second.Place, held, firstKind)
	}
	if first.Via != "" {
		if first.Mut {
			return fmt.Sprintf("cannot borrow '%s' as immutable in a call that %s %s, which writes it", second.Place, runsVerb(first.Runs), first.Via)
		}
		return fmt.Sprintf("cannot borrow '%s' as mutable in a call that %s %s, which reads it", second.Place, runsVerb(first.Runs), first.Via)
	}
	return fmt.Sprintf("cannot borrow '%s' as %s while %s borrowed as %s", second.Place, secondKind, held, firstKind)
}

// kindName returns how a message names the kind of a borrow.
func kindName(mut bool) string {
	if mut {
		return "mutable"
	}
	return "immutable"
}

// ContentsBorrowedError reports a call that takes a place mutably while a mutable borrow of
// the place's contents is live, and the call could remove what that borrow reaches. A borrow
// of the contents reaches a value stored in one of the place's slots rather than the place
// itself. `&mut arr[0]` is one, and so is the result of `first(&mut arr)` with
// `declare fn first<'a>(a: &'a mut Array<Flat>) -> &'a mut Flat`.
type ContentsBorrowedError struct {
	// Place names what the call takes mutably, `arr` for `arr.pop()`.
	Place string
	// Holder names what keeps the borrow of the contents live: a binding used after the call,
	// as in `'f'`, or a slot of a call that has not returned, as in `argument 1 of 'keep'`.
	// It is empty for a borrow that outlives the body, such as one the body returns.
	Holder string
	node   ast.Node
	borrow ast.Span
}

func (*ContentsBorrowedError) isSolverError()        {}
func (e *ContentsBorrowedError) Span() ast.Span      { return e.node.Span() }
func (e *ContentsBorrowedError) Related() []ast.Span { return []ast.Span{e.borrow} }
func (e *ContentsBorrowedError) Message() string {
	if e.Holder == "" {
		return fmt.Sprintf("cannot borrow '%s' as mutable for this call while a borrow of its contents is live", e.Place)
	}
	return fmt.Sprintf("cannot borrow '%s' as mutable for this call while %s borrows its contents", e.Place, e.Holder)
}

// ClosureArgWriteError reports a closure passed to a call that writes a place the call also
// borrows as mutable, through its receiver or another argument. The callee may run the closure
// while it holds that borrow. In
//
//	declare fn apply(target: &mut {x: number}, f: fn () -> undefined) -> undefined
//	fn go() -> undefined {
//		val mut p = {x: 1}
//		apply(&mut p, fn () { p.x = 2 })
//	}
//
// the closure is the 'f' passed to 'apply', it writes 'p.x', and the call borrows 'p' for
// 'target'.
type ClosureArgWriteError struct {
	// Closure is the name of the parameter the closure's argument fills, and Callee is the
	// name of the callee. Either is empty when the call does not name it.
	Closure string
	Callee  string
	// Place is the place the closure writes, and Borrowed the place the call borrows as
	// mutable. They overlap.
	Place    string
	Borrowed string
	// BorrowParam is the parameter that takes the mutable borrow, `self` for the receiver. It
	// is empty when the parameter has no name.
	BorrowParam string
	node        ast.Node
	borrow      ast.Span
}

func (*ClosureArgWriteError) isSolverError()        {}
func (e *ClosureArgWriteError) Span() ast.Span      { return e.node.Span() }
func (e *ClosureArgWriteError) Related() []ast.Span { return []ast.Span{e.borrow} }
func (e *ClosureArgWriteError) Message() string {
	closure := "the function"
	if e.Closure != "" {
		closure = fmt.Sprintf("the '%s'", e.Closure)
	}
	if e.Callee != "" {
		closure += fmt.Sprintf(" passed to '%s'", e.Callee)
	}
	held := "it"
	if e.Place != e.Borrowed {
		held = fmt.Sprintf("'%s'", e.Borrowed)
	}
	slot := ""
	if e.BorrowParam != "" {
		slot = fmt.Sprintf(" for '%s'", e.BorrowParam)
	}
	return fmt.Sprintf("this call may run %s, which writes '%s' while the call borrows %s as mutable%s", closure, e.Place, held, slot)
}

// MoveWhileBorrowedError reports a move of data a live borrow still reaches. After
// `val y = b` the new owner y holds the data, and a borrow taken from b still points at it.
type MoveWhileBorrowedError struct {
	// Place names the data moved, `x` for a whole binding and `x.a` for a field.
	Place string
	// Via names the closure the call may run, when the borrow is the write that closure makes
	// during the call, and is empty otherwise. It is a phrase closureVia or retainedVia returns.
	// ViaRuns marks a closure the call is sure to run, because the call's callee names it.
	Via     string
	ViaRuns bool
	// Kept names the slot that keeps the borrow for the rest of the program, when the borrow is
	// a kept closure's capture, and is empty otherwise. It is a phrase closureVia or retainedVia
	// returns.
	Kept   string
	move   ast.Node
	borrow ast.Span
}

func (*MoveWhileBorrowedError) isSolverError()        {}
func (e *MoveWhileBorrowedError) Span() ast.Span      { return e.move.Span() }
func (e *MoveWhileBorrowedError) Related() []ast.Span { return []ast.Span{e.borrow} }
func (e *MoveWhileBorrowedError) Message() string {
	if e.Via != "" {
		return fmt.Sprintf("cannot move '%s' in a call that %s %s, which writes it", e.Place, runsVerb(e.ViaRuns), e.Via)
	}
	if e.Kept != "" {
		return fmt.Sprintf("cannot move '%s' while it is borrowed by %s", e.Place, e.Kept)
	}
	return fmt.Sprintf("cannot move '%s' while it is borrowed", e.Place)
}

// runsVerb returns how a message says a call reaches a closure: "runs" when the call is sure
// to run it and "may run" otherwise.
func runsVerb(runs bool) string {
	if runs {
		return "runs"
	}
	return "may run"
}

// BorrowedValueWriteError reports a field write through the owner while an immutable borrow of
// the written data is live.
type BorrowedValueWriteError struct {
	// Place names the field written, `x.v` for `x.v = 5`.
	Place string
	// Kept names the slot that keeps the borrow for the rest of the program, when the borrow is
	// a kept closure's capture, and is empty otherwise. It is a phrase closureVia or
	// retainedVia returns.
	Kept   string
	write  ast.Node
	borrow ast.Span
}

func (*BorrowedValueWriteError) isSolverError()        {}
func (e *BorrowedValueWriteError) Span() ast.Span      { return e.write.Span() }
func (e *BorrowedValueWriteError) Related() []ast.Span { return []ast.Span{e.borrow} }
func (e *BorrowedValueWriteError) Message() string {
	if e.Kept != "" {
		return fmt.Sprintf("cannot assign to '%s' while it is borrowed as immutable by %s", e.Place, e.Kept)
	}
	return fmt.Sprintf("cannot assign to '%s' while it is borrowed as immutable", e.Place)
}

// MissingBorrowError is an error whose fix writes a borrow before the expression it reports.
// ImplicitBorrowArgError and ImplicitBorrowError implement it.
type MissingBorrowError interface {
	SolverError
	// Borrow returns the operator the expression needs written before it, `&` or `&mut`.
	Borrow() string
	// Expr returns the expression the borrow is written before. Its span is the error's span.
	Expr() ast.Expr
	// ShorthandKey returns the property name when Expr is the key of a shorthand property
	// such as `{f}`, and "" for any other expression. The borrow of a shorthand key is
	// written by spelling the property out, as in `{f: &f}`.
	ShorthandKey() string
}

// ImplicitBorrowArgError reports an argument filling a `&` or `&mut` parameter without a borrow
// written at the call.
type ImplicitBorrowArgError struct {
	// Written is the borrow the argument needs, `&` or `&mut`, taken from the parameter.
	Written string
	node    ast.Expr
}

func (e *ImplicitBorrowArgError) Borrow() string      { return e.Written }
func (e *ImplicitBorrowArgError) Expr() ast.Expr      { return e.node }
func (*ImplicitBorrowArgError) ShorthandKey() string  { return "" }
func (*ImplicitBorrowArgError) isSolverError()        {}
func (e *ImplicitBorrowArgError) Span() ast.Span      { return e.node.Span() }
func (e *ImplicitBorrowArgError) Related() []ast.Span { return nil }
func (e *ImplicitBorrowArgError) Message() string {
	return fmt.Sprintf("this argument is borrowed by the callee, so write the borrow: `%s`", e.Written)
}

// ImplicitBorrowError reports a value filling a `&` or `&mut` destination without a borrow
// written where it flows. The destination is a binding, a reassignment, a field or element
// store, a setter's parameter, a `return`, or an element of a literal. A call argument reports
// ImplicitBorrowArgError instead.
type ImplicitBorrowError struct {
	// Written is the borrow the value needs, `&` or `&mut`, taken from the destination's type.
	Written string
	node    ast.Expr
	// shorthandKey is what ShorthandKey returns.
	shorthandKey string
}

func (e *ImplicitBorrowError) Borrow() string       { return e.Written }
func (e *ImplicitBorrowError) Expr() ast.Expr       { return e.node }
func (e *ImplicitBorrowError) ShorthandKey() string { return e.shorthandKey }
func (*ImplicitBorrowError) isSolverError()         {}
func (e *ImplicitBorrowError) Span() ast.Span       { return e.node.Span() }
func (e *ImplicitBorrowError) Related() []ast.Span  { return nil }
func (e *ImplicitBorrowError) Message() string {
	return fmt.Sprintf("this value is borrowed by its destination, so write the borrow: `%s`", e.Written)
}

// OptionalChainBorrowError reports an optional chain that fills a borrow destination without a
// borrow written. The fix ImplicitBorrowError suggests does not apply, because a borrow of an
// optional chain such as `&h?.f` is not supported. The program binds the receiver first and
// borrows the plain read through it, as in `if val k = h { val d = &k.f }`.
type OptionalChainBorrowError struct {
	node ast.Node
}

func (*OptionalChainBorrowError) isSolverError()        {}
func (e *OptionalChainBorrowError) Span() ast.Span      { return e.node.Span() }
func (e *OptionalChainBorrowError) Related() []ast.Span { return nil }
func (e *OptionalChainBorrowError) Message() string {
	return "this optional chain is borrowed by its destination, and an optional chain cannot be borrowed, " +
		"so bind the receiver with `if val` and borrow the field through it"
}

// isFuncNode reports whether n is a function or closure.
func isFuncNode(n ast.Node) bool {
	_, ok := n.(ast.Func)
	return ok
}

// capturedLocal is a local of the current body that a closure captures.
type capturedLocal struct {
	root liveness.VarID
	// `mut` says the closure writes the local.
	mut bool
	// paths are the field paths under root that the closure reads or writes, as
	// capturedPaths finds them. An empty list means the closure captures the whole local.
	paths [][]placeSeg
}

// places returns each place under the local that the closure captures.
func (l capturedLocal) places() []movePlace {
	if len(l.paths) == 0 {
		return []movePlace{{root: l.root}}
	}
	out := make([]movePlace, len(l.paths))
	for i, path := range l.paths {
		out[i] = movePlace{root: l.root, path: path}
	}
	return out
}

// stmtReaches reports whether the statement at `to` can run after the statement at `from` in
// `cfg`. That holds for a later statement of the same block, and for any statement of a block the
// CFG reaches from `from`'s block.
func stmtReaches(cfg *liveness.CFG, from, to liveness.StmtRef) bool {
	if from.BlockID == to.BlockID && from.StmtIdx <= to.StmtIdx {
		return true
	}
	if cfg == nil || from.BlockID < 0 || from.BlockID >= len(cfg.Blocks) {
		return true
	}
	seen := set.NewSet[int]()
	pending := slices.Clone(cfg.Blocks[from.BlockID].Successors)
	for len(pending) > 0 {
		b := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if b.ID == to.BlockID {
			return true
		}
		if seen.Contains(b.ID) {
			continue
		}
		seen.Add(b.ID)
		pending = append(pending, b.Successors...)
	}
	return false
}

// writtenPlaceName renders target, the expression a write names, as written. When the
// printer cannot render target, it returns fallback.
func writtenPlaceName(target ast.Node, fallback string) string {
	if text, err := printer.Print(target, printer.DefaultOptions()); err == nil {
		return text
	}
	return fallback
}

// checkExplicitBorrowArgs reports an argument that fills a borrow parameter without a borrow
// written at the call. A borrow is where a second view of a value comes into existence, and
// every borrow rule keys on it, so the call site is where it should be visible. missingBorrow
// lists the arguments that need nothing written. An argument that is an object or tuple literal
// has each element checked against the parameter's matching slot, as at any other flow site.
//
// A method call's RECEIVER is not an argument and does not reach here. It keeps auto-borrowing,
// because the method's signature already names the mode: `bump(&mut self)` says the receiver is
// taken mutably, and `c.bump()` has no second reading for a written borrow to disambiguate.
func (c *checker) checkExplicitBorrowArgs(e *ast.CallExpr, fn *soltype.FuncType) {
	for i, arg := range e.Args {
		if i >= len(fn.Params) || fn.Params[i].Rest {
			// A rest parameter gathers its arguments into a value the callee owns, so none of
			// them fills a borrow slot. #1530 covers what the borrow rules still miss there.
			break
		}
		c.checkBorrowsWritten(arg, fn.Params[i].Type, true)
	}
}

// missingBorrow returns the borrow, `&` or `&mut`, that src needs written to fill a destination
// of type destT. A nil destT stands for a destination that takes its type from src, such as an
// unannotated binding. It returns false when src needs nothing written.
//
// Two sources need a borrow written:
//
//   - An owned value filling a borrow destination. The destination decides the mutability.
//   - A field read through a borrow that fieldReadThroughBorrow recognizes. It needs the borrow
//     written when it fills a borrow destination, a nil destT, or a destination typed by a type
//     variable, as a generic parameter is. A borrow destination decides the mutability, and
//     otherwise the receiver's borrow does.
//
// These sources need nothing:
//
//   - A borrow expression, `&e` or `&mut e`.
//   - Any other value whose own type is a borrow. `fn g(m: &mut T) { f(m) }` hands on a
//     borrow g holds rather than creating one.
//   - A value type, which has no borrow form.
//   - A value whose type has not settled on an owned shape. What it becomes decides whether a
//     borrow is missing, and the caller cannot wait for it.
//
// A field read through a borrow that fills an owned destination is left to the constraint
// that rejects a borrow in an owned slot, since a written borrow would not fill it either.
func (c *checker) missingBorrow(src ast.Expr, destT soltype.Type) (string, bool) {
	if src == nil {
		return "", false
	}
	if _, written := src.(*ast.BorrowExpr); written {
		return "", false
	}
	var mut, isBorrow bool
	if destT != nil {
		var borrow typeBorrow
		borrow, isBorrow = c.borrowOfType(destT)
		mut = borrow.mut
	}
	_, destIsVar := destT.(*soltype.TypeVarType)
	if readMut, isRead := c.fieldReadThroughBorrow(src); isRead && (destT == nil || destIsVar || isBorrow) {
		if !isBorrow {
			mut = readMut
		}
		return borrowOperator(mut), true
	}
	if !isBorrow || !c.isSettledOwned(c.info.TypeOf(src)) {
		return "", false
	}
	return borrowOperator(mut), true
}

// borrowOperator returns the operator that writes a borrow of the given mutability.
func borrowOperator(mut bool) string {
	if mut {
		return "&mut"
	}
	return "&"
}

// fieldReadThroughBorrow reports whether src is a member read through a borrow that yields a
// borrow of the field, and whether the receiver's borrow is `&mut`. With `line: &Line`, `line.start`
// is such a read when `start` is declared as an object, tuple, class instance, or alias of
// one. These reads yield something else and return false:
//
//   - A read off an owned receiver, which yields the owned field.
//   - A read of a field declared as a borrow, which hands on the field's own borrow.
//   - A read that ends at a value type or a function, which copies.
//   - A read off a receiver whose shape is not statically known, which has no declared field.
func (c *checker) fieldReadThroughBorrow(src ast.Expr) (bool, bool) {
	member, isMember := src.(*ast.MemberExpr)
	if !isMember || member.Prop == nil {
		return false, false
	}
	recvT, prop, declared := c.declaredReceiverField(member)
	if !declared {
		return false, false
	}
	_, recvMut, recvLt := soltype.UnwrapRef(recvT)
	if recvLt == nil {
		return false, false
	}
	fieldT := c.expandAliasChain(prop.Type)
	if _, fieldIsBorrow := c.borrowOfType(fieldT); fieldIsBorrow {
		return false, false
	}
	// A borrowed receiver carries a lifetime, so fieldBorrow mints none and its level
	// argument goes unread.
	if _, isRead := c.fieldBorrow(fieldT, nil, recvMut, recvLt, 0); !isRead {
		return false, false
	}
	// A field declared `mut` reads as `&mut` even through `&`. Writing `&mut r.f` needs a
	// `&mut` receiver, so the written borrow takes the receiver's mutability.
	return recvMut, true
}

// declaredReceiverField returns the receiver type member reads off and the field it reads,
// according to the declared types along member's chain. The receiver type has `null` and
// `undefined` removed. It returns false when a link's type or field is not known.
func (c *checker) declaredReceiverField(member *ast.MemberExpr) (soltype.Type, *soltype.PropertyElem, bool) {
	recvT := c.declaredRead(member.Object)
	if recvT == nil {
		return nil, nil, false
	}
	recvT, _ = definedReceiver(recvT)
	prop, declared := c.declaredField(recvT, member.Prop.Name)
	return recvT, prop, declared
}

// declaredRead returns the type the read e yields according to the declared types along its
// member chain, or nil when a link's type is not known. A link that is not a member read
// takes the type recorded for it. A member read takes its field's declared type, wrapped as
// fieldBorrow wraps it when the receiver is a borrow. An optional field or link reads as the
// field without the `undefined` it may add.
//
// The declared types name each link of a chain read through an immutable borrow, where the
// recorded types do not. With `h: &{f: {g: T}}`, the recorded type of `h.f` borrows a
// variable rather than `{g: T}`, so it declares no field `g` for `h.f.g` to read.
func (c *checker) declaredRead(e ast.Expr) soltype.Type {
	member, isMember := e.(*ast.MemberExpr)
	if !isMember || member.Prop == nil {
		t := c.info.TypeOf(e)
		if t == nil {
			return nil
		}
		return c.expandAliasChain(t)
	}
	recvT, prop, declared := c.declaredReceiverField(member)
	if !declared {
		return nil
	}
	fieldT := c.expandAliasChain(prop.Type)
	if _, recvMut, recvLt := soltype.UnwrapRef(recvT); recvLt != nil {
		if borrow, ok := c.fieldBorrow(fieldT, nil, recvMut, recvLt, 0); ok {
			return borrow
		}
	}
	return fieldT
}

// typeBorrow is the borrow a type stands for. A borrow member is a RefType carrying a
// lifetime, and a bare borrow is its own single member. mut marks a borrow whose borrow
// members are all `&mut`. anyMut marks one with at least one `&mut` borrow member. lt is the
// borrow's lifetime.
type typeBorrow struct {
	mut    bool
	anyMut bool
	lt     soltype.Lifetime
}

// borrowOfType returns the borrow a value of type t is, and false when t is not a borrow. t is
// a borrow when it is a RefType carrying a lifetime. A union is a borrow when it has at least
// one such member and every other member is a value type, as `&T | undefined` and
// `&T | number` are. An alias counts as what it names, at the top of t and as a member of the
// union. The borrow's lifetime is `'static` when any borrow member's is, and the first borrow
// member's otherwise.
func (c *checker) borrowOfType(t soltype.Type) (typeBorrow, bool) {
	// A type that is not a union is a borrow only when it is a RefType with a lifetime.
	t = c.expandAliasChain(t)
	u, isUnion := t.(*soltype.UnionType)
	if !isUnion {
		r, isRef := t.(*soltype.RefType)
		if !isRef || r.Lt == nil {
			return typeBorrow{}, false
		}
		return typeBorrow{mut: r.Mut, anyMut: r.Mut, lt: r.Lt}, true
	}

	// Fold each borrow member into out. mut starts true so it stays true only while every
	// borrow member is `&mut`.
	out := typeBorrow{mut: true}
	found := false
	for _, member := range u.Types {
		member = c.expandAliasChain(member)
		if r, isRef := member.(*soltype.RefType); isRef && r.Lt != nil {
			// A value of the union may be any of its members, so the borrow lasts as long as
			// its longest-lived member. `'static` outlives every other lifetime. Two lifetime
			// variables have no known order, so the first one stands for both.
			if !found || soltype.IsStaticLifetime(r.Lt) {
				out.lt = r.Lt
			}
			out.mut = out.mut && r.Mut
			out.anyMut = out.anyMut || r.Mut
			found = true
			continue
		}

		// Any member other than a borrow must be a value type, such as `undefined` or
		// `number`, which holds nothing a borrow could reach.
		if !c.holdsValueType(member) {
			return typeBorrow{}, false
		}
	}

	// A union of value types alone borrows nothing.
	if !found {
		return typeBorrow{}, false
	}
	return out, true
}

// isSettledOwned reports whether a value of type t is owned and its shape is known. A union
// counts when every member does. A read of a module-level binding inside a function types as a
// variable whose lower bound is the binding's type, so a variable counts when such a bound does.
func (c *checker) isSettledOwned(t soltype.Type) bool {
	if u, isUnion := c.expandAliasChain(t).(*soltype.UnionType); isUnion {
		return len(u.Types) > 0 && !slices.ContainsFunc(u.Types, func(member soltype.Type) bool {
			return !c.isSettledOwned(member)
		})
	}
	return c.holdsConcreteOwned(t, set.NewSet[*soltype.TypeVarType]())
}

// checkWrittenBorrow reports src when it fills a destination of type destT that borrows it
// without a borrow written, as checkBorrowsWritten does for a destination that is not a call
// argument. It returns whether anything in src was reported, and a caller records no alias or
// move for src when it was.
func (c *checker) checkWrittenBorrow(src ast.Expr, destT soltype.Type) bool {
	return c.checkBorrowsWritten(src, destT, false)
}

// immutableView returns t with each `&mut` borrow in a positive position rewritten to `&`. A
// borrow in a function's parameter keeps its mutability, since loosening it would make t ask
// more of a function, not less.
func immutableView(t soltype.Type) soltype.Type {
	return t.Accept(immutableViewVisitor{}, soltype.Positive)
}

type immutableViewVisitor struct{}

func (immutableViewVisitor) EnterType(soltype.Type, soltype.Polarity) soltype.EnterResult {
	return soltype.EnterResult{}
}

func (immutableViewVisitor) ExitType(t soltype.Type, pol soltype.Polarity) soltype.Type {
	if ref, ok := t.(*soltype.RefType); ok && ref.Mut && pol == soltype.Positive {
		return &soltype.RefType{Mut: false, Lt: ref.Lt, Inner: ref.Inner}
	}
	return t
}

// checkTarget returns the type a source is checked against for a destination of type destT.
// missing says the source was already reported for a borrow it left unwritten. The check then
// reads destT through immutableView, so it reports a wrong shape but not the mutability the
// missing borrow would have supplied.
func checkTarget(destT soltype.Type, missing bool) soltype.Type {
	if missing {
		return immutableView(destT)
	}
	return destT
}

// checkBorrowsWritten reports each value src produces that fills a destination of type destT
// without the borrow destT needs written. arg says src is a call argument, which selects
// ImplicitBorrowArgError over ImplicitBorrowError. It returns whether anything was reported,
// including an element of a literal in src.
//
// A conditional, `match`, `do`, or `try` produces the value of one of its branches, so each
// branch's result is checked on its own and reported where its borrow belongs. A value that
// needs no borrow of its own and is an object or tuple literal has each element checked
// against the slot of destT it fills.
func (c *checker) checkBorrowsWritten(src ast.Expr, destT soltype.Type, arg bool) bool {
	reported := false
	for _, r := range branchResults(src) {
		written, missing := c.missingBorrow(r, destT)
		if !missing {
			if c.checkLiteralElemBorrows(r, destT) {
				reported = true
			}
			continue
		}
		switch {
		case hasOptionalLink(r):
			// `&h?.f` is rejected as a borrow of an optional chain, so suggesting it would
			// trade this error for that one.
			c.report(&OptionalChainBorrowError{node: r})
		case arg:
			c.report(&ImplicitBorrowArgError{Written: written, node: r})
		default:
			c.report(&ImplicitBorrowError{Written: written, node: r})
		}
		if t := c.eventTable(); t != nil {
			t.unwritten.Add(r)
		}
		reported = true
	}
	if reported && c.fn != nil {
		if c.fn.unwrittenBorrows == nil {
			c.fn.unwrittenBorrows = set.NewSet[ast.Node]()
		}
		c.fn.unwrittenBorrows.Add(src)
	}
	return reported
}

// reportBorrowIntoOwned reports src when the value it produces, of type srcT, may be a borrow
// that fills an owned destination of type destT, as T6 states. It returns whether it
// reported. The flow out of a reported src reads as a plain read of its place, so the
// rejected borrow lends nothing.
func (c *checker) reportBorrowIntoOwned(src ast.Expr, srcT, destT soltype.Type) bool {
	ref := c.borrowMemberOf(srcT)
	if ref == nil {
		return false
	}
	c.report(&BorrowEscapeError{Sub: ref, Super: destT, site: src})
	if t := c.eventTable(); t != nil {
		t.unwritten.Add(src)
	}
	return true
}

// borrowMemberOf returns the borrow a value of type t may be, or nil when it is never one. A
// RefType with a lifetime is its own borrow, and a union returns its first such member, so
// `&{x: number} | null` returns `&{x: number}`.
func (c *checker) borrowMemberOf(t soltype.Type) *soltype.RefType {
	t = c.expandAliasChain(c.borrowBehindVar(t))
	members := []soltype.Type{t}
	if u, isUnion := t.(*soltype.UnionType); isUnion {
		members = u.Types
	}
	for _, m := range members {
		if ref, isRef := c.expandAliasChain(m).(*soltype.RefType); isRef && ref.Lt != nil {
			return ref
		}
	}
	return nil
}

// checkLiteralElemBorrows checks each element of an object or tuple literal src against the
// slot of destT that literalSlots matches it to, through checkWrittenBorrow, and returns
// whether any element was reported. `{f: p}` filling `{f: &T}` reports p. A borrow
// `&{f: p}` filling `&{f: &T}` is checked against the borrow's inner type. A nil destT gives
// every element a nil slot. Any other src, and an element whose slot destT does not name, is
// left alone.
func (c *checker) checkLiteralElemBorrows(src ast.Expr, destT soltype.Type) bool {
	if destT != nil {
		destT = c.expandAliasChain(destT)
	}
	if b, isBorrow := src.(*ast.BorrowExpr); isBorrow {
		if destT == nil {
			return c.checkLiteralElemBorrows(b.Arg, nil)
		}
		if ref, isRef := destT.(*soltype.RefType); isRef {
			return c.checkLiteralElemBorrows(b.Arg, ref.Inner)
		}
		return false
	}
	reported := false
	for _, el := range c.literalSlots(src, destT) {
		from := len(c.errs)
		if c.checkWrittenBorrow(el.value, el.slot) {
			reported = true
		}
		if !el.shorthand {
			continue
		}
		// A shorthand property `{f}` has no Value, so its key is the expression checked. The
		// error on that key records the property name for ShorthandKey.
		key := el.value.(*ast.IdentExpr)
		for _, e := range c.errs[from:] {
			if missing, ok := e.(*ImplicitBorrowError); ok && missing.node == ast.Expr(key) {
				missing.shorthandKey = key.Name
			}
		}
	}
	return reported
}

// literalSlot is one element of an object or tuple literal and the slot of a destination type
// it fills.
type literalSlot struct {
	// value is the expression the element produces. For a shorthand property `{f}` it is the
	// key f.
	value ast.Expr
	// slot is the type of the slot `value` fills. It is nil when the destination type is nil.
	slot soltype.Type
	// shorthand says the element is a shorthand property such as `{f}`.
	shorthand bool
}

// literalSlots returns the elements of the object or tuple literal lit, one level deep, each
// paired with the slot of destT it fills. Any other lit returns nil. An element whose slot
// destT does not name is left out, and a nil destT gives every element a nil slot. These rules
// match an element to its slot:
//
//   - A property whose key objKeyName names fills the field of that name, which declaredField
//     finds on destT.
//   - When destT is an `Array`, each element that is not a spread fills its element type.
//   - When destT is a tuple, each element fills the tuple slot at its position. The list stops
//     at the first spread, since no later element has a known slot.
func (c *checker) literalSlots(lit ast.Expr, destT soltype.Type) []literalSlot {
	switch lit := lit.(type) {
	case *ast.ObjectExpr:
		return c.objectLiteralSlots(lit, destT)
	case *ast.TupleExpr:
		return c.tupleLiteralSlots(lit, destT)
	}
	return nil
}

// objectLiteralSlots is literalSlots for an object literal.
func (c *checker) objectLiteralSlots(lit *ast.ObjectExpr, destT soltype.Type) []literalSlot {
	var out []literalSlot
	for _, elem := range lit.Elems {
		prop, isProp := elem.(*ast.PropertyExpr)
		if !isProp {
			continue
		}
		var slot soltype.Type
		if destT != nil {
			name, named := objKeyName(prop.Name)
			if !named {
				continue
			}
			field, found := c.declaredField(destT, name)
			if !found {
				continue
			}
			slot = field.Type
		}
		_, isIdent := prop.Name.(*ast.IdentExpr)
		out = append(out, literalSlot{value: prop.ValueExpr(), slot: slot, shorthand: prop.Value == nil && isIdent})
	}
	return out
}

// tupleLiteralSlots is literalSlots for a tuple or array literal.
func (c *checker) tupleLiteralSlots(lit *ast.TupleExpr, destT soltype.Type) []literalSlot {
	var elemT, target soltype.Type
	uniform := destT == nil
	if !uniform {
		target = soltype.CarrierOf(c.expandAliasChain(destT))
		elemT, uniform = c.ctx.arrayElem(target)
	}
	var out []literalSlot
	if uniform {
		for _, el := range lit.Elems {
			if _, spread := el.(*ast.ArraySpreadExpr); !spread {
				out = append(out, literalSlot{value: el, slot: elemT})
			}
		}
		return out
	}
	tuple, isTuple := target.(*soltype.TupleType)
	if !isTuple {
		return nil
	}
	for i, el := range lit.Elems {
		if _, spread := el.(*ast.ArraySpreadExpr); spread || i >= len(tuple.Elems) {
			break
		}
		out = append(out, literalSlot{value: el, slot: tuple.Elems[i]})
	}
	return out
}
