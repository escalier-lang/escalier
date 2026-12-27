---
"@escalier/cli": patch
---

A class instance that holds a borrow keeps it when it is used as an interface or an object type. For `class Holder<'a>` with a field `p: &'a {x: number}` and a method `m`, storing `Holder(p)` in a module-level `var sink: I`, where `interface I { m(&self) -> number }`, reports "the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow". An interface's methods are `'static`, so passing such an instance to a parameter of type `&I` reports the same error. A parameter written `&{m(&self) -> number, ...}` accepts it.
