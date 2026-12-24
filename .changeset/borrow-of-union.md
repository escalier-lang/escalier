---
"@escalier/cli": patch
---

A borrow of a union borrows each member that can be borrowed and leaves value types bare, so `&mut ({x: number} | string)` is `&mut {x: number} | string` and `&(A | B)` is `&A | &B`. With `declare fn f(c: &mut ({x: number} | string)) -> undefined`, both `f(&mut p)` and `f("s")` are accepted. A `&mut T` parameter takes a value type directly, so `h("s")` is accepted with `declare fn h<T>(c: &mut T) -> undefined`. `&p` is accepted when `p` holds an object or a string. A borrow of an alias such as `type Shape = {x: number} | string` keeps the alias's name and accepts the same values. `&string` and `&mut string` are still errors.
