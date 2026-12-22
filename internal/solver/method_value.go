package solver

import (
	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// This file gives a method value the borrows it holds. A method value is a method read off a
// receiver without being called, as in `val g = v.get`. The read binds the receiver, so the
// value holds what the closure `fn () { return v.get() }` would hold.
//
//	class View { x: number, get(&self) -> number { return self.x } }
//	fn getter(v: &View) { return v.get }   // fn <'a>(v: &'a View) -> 'a fn () -> number

// bindMethodValue gives the method value that read yields its receiver's borrows. read is a
// member or index read in value position, object is its receiver expression, recv is the
// receiver's type, and value is the type the read yielded. It changes nothing when read did not
// resolve to a method of an instance.
//
// value takes a lifetime as setCaptureRetention describes. The method value also emits the
// capture of its receiver, so the dataflow pass checks its borrow the way it checks a
// closure's.
func (c *checker) bindMethodValue(scope *Scope, lvl int, read, object ast.Expr, recv, value soltype.Type) {
	if !c.info.IsMethodRead(read) || recv == nil {
		return
	}
	// An overloaded method reads as the intersection of its signatures. memberValue mints each
	// signature for this read, so setting a lifetime on one reaches no other read.
	var arms []*soltype.FuncType
	switch value := value.(type) {
	case *soltype.FuncType:
		arms = append(arms, value)
	case *soltype.IntersectionType:
		for _, t := range value.Types {
			if ft, ok := t.(*soltype.FuncType); ok {
				arms = append(arms, ft)
			}
		}
	}
	if len(arms) == 0 {
		return
	}

	self := c.methodValueSelfs[read]
	writes, consumes := false, false
	if self != nil {
		ref, isRef := self.Type.(*soltype.RefType)
		consumes = !isRef || ref.Lt == nil
		writes = isRef && ref.Mut
	}

	// A consuming method's receiver has moved into the value, so the value borrows nothing from
	// the binding and holds only what the receiver itself holds.
	if root, isIdent := chainOf(object, nil).root.(*ast.IdentExpr); isIdent && !consumes {
		c.setCaptureRetention(scope, lvl, []heldCapture{{name: root.Name, writes: writes, receiver: recv}}, arms[0])
	} else {
		c.setOwnedReceiverRetention(lvl, recv, arms[0])
	}
	for _, arm := range arms[1:] {
		arm.Lt = arms[0].Lt
	}

	// emitConsumedReceiver has already moved the receiver of a consuming method into the value.
	if !consumes {
		c.emitReceiverCapture(scope, read, object, recv, writes)
	}
}

// setOwnedReceiverRetention gives ft, a method value that owns its receiver, a lifetime that
// each borrow and each function recv holds must outlive. A method value owns its receiver when
// the receiver is no binding, as in `pick(&v).get`, or when the method consumes it. A receiver
// that holds neither leaves ft with no lifetime.
func (c *checker) setOwnedReceiverRetention(lvl int, recv soltype.Type, ft *soltype.FuncType) {
	held := append(shortFuncLifetimes(recv), borrowLifetimes(recv)...)
	if len(held) == 0 {
		return
	}
	lt := c.ctx.freshLifetime(lvl)
	ft.Lt = lt
	for _, h := range held {
		c.ctx.constrainLt(h, lt)
	}
	if c.fn != nil && c.holdsOnlyFrameBorrows(recv) {
		c.noteFrameClosure(lt)
	}
}

// emitReceiverCapture emits the capture of the receiver object, of type recv, by the method
// value read. writes marks a method that writes its receiver. The capture belongs to the
// closure methodClosure returns for read, which holds it until a flow site receives read.
func (c *checker) emitReceiverCapture(scope *Scope, read, object ast.Expr, recv soltype.Type, writes bool) {
	t := c.eventTable()
	if t == nil || c.holdsValueType(recv) {
		return
	}
	ref, ok := c.eventStmtRef()
	if !ok {
		return
	}
	place, isPlace := c.exprPlace(object)
	call, path, isCall := c.callResultOf(object)
	if (!isPlace && !isCall) || !c.firstEmit(read, captureRole, ref, 0) {
		return
	}
	closure := ast.NewFuncExpr(nil, nil, nil, nil, nil, false, nil, read.Span())
	t.methodClosures[read] = closure
	holder := eventHolder{target: tempTarget{node: closure}}
	if !isPlace {
		// The receiver is what a call returned, so the method value holds what the call's
		// result borrows.
		c.retargetCallRead(call, path, holder)
		return
	}
	if root, isIdent := chainOf(object, nil).root.(*ast.IdentExpr); isIdent {
		if b, found := scope.GetValue(root.Name); found && !isValueType(bindingType(b)) {
			t.captureTypes[place.root] = bindingType(b)
		}
	}
	c.emitValueFlow(place, nil, recv, closure, holder, &captureDest{writes: writes}, ref)
}

// methodClosure returns the closure that stands for the method value e in the event table, or
// nil when e is no method value whose receiver the table tracks. The closure has no body. It is
// the node the receiver's capture names, as a written closure is for its captures.
func (c *checker) methodClosure(e ast.Expr) *ast.FuncExpr {
	if t := c.eventTable(); t != nil {
		return t.methodClosures[e]
	}
	return nil
}
