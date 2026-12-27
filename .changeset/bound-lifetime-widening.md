---
"@escalier/cli": patch
---

A function that returns a borrow held by a type parameter's bound, when its signature ties the return type to another parameter, is an error. With `interface J { p: &{x: number} }`, `fn f<T: J>(x: T, q: &{x: number}) -> &{x: number} { return x.p }` reports that the bound of `T` flows into a return type that borrows only from `q`. Writing `fn f<'a, T: J<'a>>(x: T, q: &'a {x: number}) -> &'a {x: number}` fixes it.
