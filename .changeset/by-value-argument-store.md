---
"@escalier/cli": patch
---

A call that may store an argument passed by value keeps what the argument borrows. With `declare fn put<T>(a: &mut {v: T}, b: T) -> undefined`, writing to `o.x` after `put(&mut a, &o)` while `a` is still in use reports `cannot assign to 'o.x' while it is borrowed as immutable`. The same holds for an owned object that holds a borrow, a rest parameter, an owned `self` receiver, and a method of a generic class such as `set(&mut self, x: T) -> undefined`. A signature does not say whether the function stores the argument, so a call that only reads it keeps the borrow too.
