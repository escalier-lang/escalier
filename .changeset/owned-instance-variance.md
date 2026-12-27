---
"@escalier/cli": patch
---

An owned class instance is checked against a type argument that only a `&mut self` method returns. Given `declare class Base<T> { next(&mut self) -> T }`, storing a `Base<number>` as a `Base<string>` reports `cannot constrain number <: string`. So does storing an `Array<number>` as an `Iterable<string>`, since `Iterator<T>` uses `T` only in its `&mut self` methods. An immutable borrow such as `&Base<number>` still fits `&Base<string>`, since it cannot call `next`. A call to `fn first<T>(xs: Iterable<T>) -> T` with an `Array<number>` returns a `number`.
