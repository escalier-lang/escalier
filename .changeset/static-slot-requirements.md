---
"@escalier/cli": patch
---

An argument that holds several closures keeps the borrows of all of them when the parameter keeps the closures for `'static`. Given `declare fn reg(h: {a: 'static fn () -> undefined, b: 'static fn () -> undefined}) -> undefined`, a call `reg({a: fn () { p.x = 2 }, b: fn () { q.x = 2 }})` borrows both `p` and `q` as mutable for the rest of the program. A later `see(&p)` reports "cannot borrow 'p' as immutable while 'p.x' is borrowed as mutable by the 'h' that 'reg' retains", the way `see(&q)` does.

A parameter can have a `'static` slot beside a slot with a named lifetime, as `h` does in `declare fn reg<'a>(e: &'a mut Emitter, h: {a: 'static fn () -> undefined, b: 'a fn () -> undefined}) -> undefined`. A closure passed in the `b` slot stays reachable while `e` is live, also when the call keeps the borrows of the closure in the `a` slot. If the closure in `b` writes `q`, a call made while `e` is live and `q` is borrowed as immutable reports that it may run that closure.
