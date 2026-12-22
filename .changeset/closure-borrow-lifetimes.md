---
"@escalier/cli": patch
---

A returned closure keeps the borrows it captures. `fn mk(p: &{x: number}) { return fn () { return p.x } }` infers `fn <'a>(p: &'a {x: number}) -> 'a fn () -> number`, so after `val h = mk(&o)`, moving `o` before the last use of `h` reports "cannot move 'o' while it is borrowed". A method read off a receiver without being called, as in `val g = v.get`, holds its receiver the same way, and `sink = v.get` into a module-level slot is rejected when `v` is a borrowed parameter. A call through a wrapper or a class instance that keeps a closure reports a conflict with what that closure writes, even when the wrapper's signature leaves the lifetimes unwritten.
