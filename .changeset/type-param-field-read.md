---
"@escalier/cli": patch
---

A field typed by a type parameter and read through a borrow is a borrow of the field, so it does not fill an owned `T`. `fn steal<T>(p: &{x: T}) -> T { return p.x }` and a method `read(&self) -> T { return self.value }` report `cannot use borrowed &T as owned T`, and so do reads through `&mut`, optional fields and destructured fields. Return `&T` to lend the field, take `self` to hand it over, or bound `T` by a type that copies, such as `T: ValueType`. An unannotated function that reads such a field through `&mut` infers `&mut T`, and destructuring an optional field through a borrow keeps `undefined` in its type.
