---
"@escalier/cli": patch
---

A callback parameter written with an elided borrow, as in `f: fn (x: &T) -> U`, accepts a borrow of any lifetime, so the callback cannot return that borrow. Given `map<U>(&self, f: fn (x: &T) -> U) -> Box<U>`, passing `fn id<A>(x: A) -> A` on a `Box<{n: number}>` reports `this function keeps a borrow of its argument after it returns, but the type it is checked against does not say how long that borrow lives`. Returning a copied value such as `x.n` stays accepted. A callback type can also name a lifetime its enclosing function or method declares. With `map<U, 'a>(&'a self, f: fn (x: &'a T) -> U) -> Box<U>`, the same call is accepted and its result keeps the box borrowed. A function a callback returns keeps every argument it may hold borrowed, including through a written bound such as `fn <'a: 'r, 'b: 'r, 'r>(a: &'a T, b: &'b T) -> 'r fn () -> number`.
