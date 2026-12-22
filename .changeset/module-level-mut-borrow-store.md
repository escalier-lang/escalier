---
"@escalier/cli": patch
---

A `&mut` borrow can be stored into a module-level `&mut` binding. With `declare var sink: &mut {x: number}`, both `sink = &mut p` for a local `val mut p` and `sink = m` for a parameter `m: &'static mut {x: number}` check, and the source can still be written afterwards. A `&` borrow stored into such a binding is still rejected, and the error points at the source's type.
