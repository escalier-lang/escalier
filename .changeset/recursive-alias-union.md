---
"@escalier/cli": patch
---

Comparing two recursive type aliases finishes when the recursive reference sits in a union, as in `type L<T> = {v: T, next: L<T> | null}`. Assigning an `L<number>` to an `L<string>` reports `cannot constrain number <: string`, and assigning it to another list type with the same members is accepted. An alias whose argument grows at every step, such as `type S<T> = {v: T, next: S<{v: T}> | null}`, reports that the comparison reached the expansion limit.
