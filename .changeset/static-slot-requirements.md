---
"@escalier/cli": patch
---

An argument that holds several closures keeps the borrows of all of them when the parameter keeps the closures for `'static`. Given `declare fn reg(h: {a: 'static fn () -> undefined, b: 'static fn () -> undefined}) -> undefined`, a call `reg({a: fn () { p.x = 2 }, b: fn () { q.x = 2 }})` borrows both `p` and `q` as mutable for the rest of the program. A later `see(&p)` reports "cannot borrow 'p' as immutable while 'p.x' is borrowed as mutable by the 'h' that 'reg' retains", the way `see(&q)` does.
