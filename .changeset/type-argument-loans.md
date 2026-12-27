---
"@escalier/cli": patch
---

A call's result holds the borrows its type arguments carry. Given `class C<T> { v: T, constructor(&mut self, v: T) { self.v = v } }`, writing `o.x = 2` after `val r = C(&o)` reports `cannot assign to 'o.x' while it is borrowed as immutable` when `r` is used later. The same holds for a generic function such as `fn id<T>(x: T) -> T`, for a function with no return annotation such as `fn make(x) { return {a: x} }`, and for a move of `o` while `r` is in use. The write is accepted once `r` is no longer used.
