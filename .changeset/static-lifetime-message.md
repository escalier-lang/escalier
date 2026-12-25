---
"@escalier/cli": patch
---

A closure rejected because an interface or a type alias writes a function with no lifetime is reported against that declaration. For `interface I { m(&self) -> number }` and `declare fn take(t: &I) -> number`, passing `&{m: fn () { return p.x }}` where `p` is a borrowed parameter reports "this closure borrows `p`, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing". The message for a type alias also suggests giving the alias a lifetime parameter.
