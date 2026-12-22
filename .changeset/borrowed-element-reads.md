---
"@escalier/cli": patch
---

Reading an element of a borrowed array, tuple or index signature yields a borrow of the element, as reading a field of a borrowed object does. `fn f(arr: &mut Array<{x: number}>) { arr[0].x = 2 }` checks clean. `fn g(arr: &Array<{x: number}>) -> {x: number} { return arr[0] }` is rejected with `cannot use borrowed &object as owned object`, since the array still owns the element. Binding or passing such an element needs the borrow written, as in `val p = &arr[0]`. An element of a value type such as `number` is copied. A `match` over a union read through a borrow, such as `match arr[0] { {x} => x, {y} => y }`, is exhaustive once its branches name every member. An object spread accepts a borrowed object whose fields are all value types, as in `{...arr[0], y: 1}`.
