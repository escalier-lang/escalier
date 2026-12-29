---
"@escalier/cli": patch
---

A getter or a setter in an object type has a lifetime, as a method does. It can be written, as in `{'a get v(&self) -> number}`, or left out, in which case it takes the enclosing interface's or type alias's. A class instance whose getter or setter goes through a borrow then keeps that borrow when it is stored as the interface. With `interface I { get v(&self) -> number }` and a module-level `declare var sink: I`, storing an instance that holds the borrow of a parameter `p` in `sink` is an error, and writing to an object while an `I` that reads it is in use is an error.
