---
"@escalier/cli": patch
---

Storing a parameter whose interface or type alias leaves its lifetime out in a slot that keeps it for the whole program reports one error. With `interface I { m(&self) -> number }` and a module-level `declare var sink: I`, `fn f(i: I) -> undefined { sink = i }` reports only that the body keeps `i` for the whole program, with the fix ``write `I<'static>` ``.
