---
"@escalier/cli": patch
---

The warning for a type parameter that cannot change the type it is declared on says why. For `type Deep<T> = {a: Deep<{b: T}>}` it reads `type parameter T has no effect, because it is only passed on to other type arguments; Deep<number> and Deep<string> are the same type`.
