---
"@escalier/cli": patch
---

A call's result keeps an argument borrowed when a type parameter stands for the argument's borrow. With `fn id<T>(x: T) -> T { return x }`, writing to `o.x` while the result of `id(&o)` is in use is an error. The same holds for a bound such as `T: &{x: number}`, a result that wraps the argument, and an instance of a generic class.
