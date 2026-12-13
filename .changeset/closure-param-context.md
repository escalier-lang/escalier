---
"@escalier/cli": patch
---

An unannotated closure parameter takes its type from the function type the closure flows into before its body is checked. The contexts are a call argument, the initializer of an annotated binding, a store into a typed field or element, and the return of a function with a written return type. `Object.keys(p).map(fn (k, ...) { return p[k] })` now infers `Array<number>`, and a body that moves out of a borrowed parameter reports the error at the move. An overloaded callee types the parameter only when every arm that accepts the call agrees on its type.

A union field read through a borrow now borrows each object member, so `x.inner` with `inner: Box | null` reads as `&Box | null` and cannot fill an owned slot.
