---
"@escalier/cli": patch
---

`Object.keys` takes its argument through an immutable borrow, so an immutable binding is accepted. On an exact object such as `{x: number, y: number}` it returns `Array<"x" | "y">`, and on an inexact object it returns `Array<string>`.
