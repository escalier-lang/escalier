---
"@escalier/cli": patch
---

A method in an object type carries a lifetime that bounds the borrows it holds, written `{'a m(&self) -> number}`. A method written without one takes the lifetime a `fn` type takes in the same place, so `take(&{m: fn () { return p.x }})` is accepted for `declare fn take(t: &{m(&self) -> number}) -> number` where `p` is a borrowed parameter. A parameter's method may then hold a short borrow, so passing `t: &{m(&self) -> number}` on to an interface, whose methods are `'static`, needs `t: &{'static m(&self) -> number}`.
