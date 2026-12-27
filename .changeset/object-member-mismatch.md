---
"@escalier/cli": patch
---

An object that does not fill an object type because of one member reports that member instead of `cannot constrain object <: object`. Passing a `{ new (n: number) -> string }` where `{ (n: number) -> string }` is expected reports `object declares a construct signature, not a call signature`, and passing `{}` there reports `object is missing a call signature`. A named member of the wrong kind reports ``object declares member `m` as a property, not a method``.
