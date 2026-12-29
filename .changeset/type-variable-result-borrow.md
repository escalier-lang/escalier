---
"@escalier/cli": patch
---

A call's result keeps an argument borrowed when the borrow reaches it through a type parameter. With `interface J { p: &{x: number} }`, the result of `fn f<T: J>(x: T) { return x.p }` holds the borrow that `x` holds. Writing to `o.x` while the result of `f({p: &o})` is in use is an error. A call that stores one argument's borrow into another through a type parameter, as `declare fn put<T>(a: &mut {v: T}, b: &{v: T}) -> undefined` does, keeps the borrow for as long as the target is in use.
