---
"@escalier/cli": patch
---

A `val` whose initializer is a call generalizes the type variables of the result that nothing in it can store. With `fn makeId() { return fn (x) { return x } }`, `val g = makeId()` gives `g` the type `fn <T0>(x: T0) -> T0`. A result that can store a value, such as a closure that writes a map it captures, stays weak, and a function whose parameter flows into that weak binding reports an error that asks for a written type on the binding.
