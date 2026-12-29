---
"@escalier/cli": patch
---

An interface or a type alias whose values can hold a borrow has a lifetime, which each reference can write or leave out. With `interface I { m(&self) -> number }`, a parameter `t: &I` accepts a closure or a class instance that holds a borrow, a return type `I` holds what the arguments borrow, and a module-level annotation or a class field `I` means `I<'static>`. Inferred types show the lifetime, as in `fn <'a>(t: &I<'a>) -> number`. A function that keeps a parameter `t: I` for the whole program is an error that suggests writing `I<'static>`. A `&` that an interface's body writes with no lifetime is tracked per value, so writing to the borrowed object while the value is in use is an error.
