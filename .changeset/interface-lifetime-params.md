---
"@escalier/cli": patch
---

An interface can declare lifetime parameters. With `interface I<'a> { 'a m(&self) -> number }`, a parameter `t: &I<'a>` accepts a closure or a class instance that holds a borrow, and storing one as `I<'static>` is still rejected. A lifetime that an interface or a type alias uses and does not declare is reported, so `interface I { 'a m(&self) -> number }` reports "lifetime 'a is used but not declared; add `<'a>` to the enclosing interface declaration". A call whose result has a method or a function with a lifetime keeps the matching argument borrowed: after `val r = mk(&o)`, where `mk` is `fn <'a>(p: &'a {x: number}) -> I<'a>`, writing `o.x` while `r` is in use is an error.
