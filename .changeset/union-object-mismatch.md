---
"@escalier/cli": patch
---

An object rejected against a union of object types says why instead of reporting `cannot constrain object <: object | object`. Assigning `{tag: "c"}` to `{tag: "a", x: number} | {tag: "b"}` reports ``object matches no member of the union: `tag` is "c", expected "a" | "b"``. Assigning `{tag: "a"}` reports ``object does not match the union member with `tag` "a": object is missing property: x``. A union whose members share no literal tag reports both types in full, as in `cannot constrain {z: 5} <: {x: number} | {y: number}`.
