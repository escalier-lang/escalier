---
"@escalier/cli": patch
---

A closure that captures a local holding a closure parameter's value no longer reports a `'static` borrow when the context types that parameter as a value type. In `each(c, fn (x) { val y = x; sink = fn () { log(y) } })` with `each<T>(v: T, cb: fn (x: T) -> undefined)` and `c: number`, `y` is a `number` copied into the stored closure, so the assignment to `sink` reports nothing.
