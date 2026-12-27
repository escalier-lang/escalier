---
"@escalier/cli": patch
---

A call's result keeps an argument borrowed when the borrow reaches it through a type parameter. With `interface J { p: &{x: number} }`, the result of `fn f<T: J>(x: T) { return x.p }` holds the borrow that `x` holds. Writing to `o.x` while the result of `f({p: &o})` is in use is an error.
