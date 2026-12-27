---
"@escalier/cli": patch
---

Comparing two recursive type aliases whose argument grows at every step is accepted when the aliases agree for every argument. With `type S<T> = {v: T, next: S<{v: T}> | null}` and `type A<T> = {v: T, next: A<{v: T}> | null}`, assigning an `S<number>` to an `A<number>` type-checks instead of reporting that the comparison reached the expansion limit. A comparison that depends on the arguments, such as `S<5>` to `A<number>`, can still reach the limit.
