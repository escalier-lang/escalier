---
"@escalier/cli": patch
---

Indexing a type parameter `T` by a key whose type is bounded by `keyof T` infers the indexed-access type `T[K]`, so `fn pick<T, K: keyof T>(item: T, key: K) { return item[key] }` returns `T[K]`. A call such as `pick({name: "a", id: 1}, "name")` checks the key against the argument and has type `"a"`.
