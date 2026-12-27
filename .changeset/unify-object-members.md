---
"@escalier/cli": patch
---

A property fills a method, getter, or setter of an object type when its type allows it. `{m: fn (a: number) -> number}` is accepted where `{m(&self, a: number) -> number}` is expected, and `{x: number}` is accepted where `{get x(&self) -> number, set x(&mut self, v: number)}` is expected. A `readonly` property fills a getter and not a setter. A method still does not fill a property, and the error reads ``object declares member `m` as a method, not a property``.
