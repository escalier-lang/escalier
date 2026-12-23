---
"@escalier/cli": patch
---

Reject a call that borrows a collection such as an array, map or set as mutable while a borrow of one of its elements is still live. A borrow of an object field or a tuple slot does not conflict, since no callee can remove one. The error names what holds the live borrow, such as `cannot borrow 'arr' as mutable for this call while 'f' borrows its contents` after `val f = first(&mut arr)`, or `while argument 1 of 'keep' borrows its contents` for `keep(first(&mut arr), arr.pop())`.
