# @escalier/cli

## 0.1.2

### Patch Changes

- a727348: `&obj.a`, where the field `a` holds a borrow, borrows the field's referent instead of the borrow itself. A written return type such as `-> &'a T` now accepts it, as the inferred signature said it would. A `&mut obj.a` through an immutable borrow in `a` reports an error.
- 0f5e5f5: End the `building: <pkg>` line before printing the package's errors, so each error starts on a line of its own instead of running on from the package path.
- c0bd4af: A class instance that holds a borrow keeps it when it is used as an interface or an object type. For `class Holder<'a>` with a field `p: &'a {x: number}` and a method `m`, storing `Holder(p)` in a module-level `var sink: I`, where `interface I { m(&self) -> number }`, reports "the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow". An interface's methods are `'static`, so passing such an instance to a parameter of type `&I` reports the same error. A parameter written `&{m(&self) -> number, ...}` accepts it.
- 73a1a94: An unannotated closure parameter takes its type from the function type the closure flows into before its body is checked. The contexts are a call argument, the initializer of an annotated binding, a store into a typed field or element, and the return of a function with a written return type. `Object.keys(p).map(fn (k, ...) { return p[k] })` now infers `Array<number>`, and a body that moves out of a borrowed parameter reports the error at the move. An overloaded callee types the parameter only when every arm that accepts the call agrees on its type.

  A union field read through a borrow now borrows each object member, so `x.inner` with `inner: Box | null` reads as `&Box | null` and cannot fill an owned slot.

- 5e28529: A module-level function or method may write `_` in its signature only in its error type, as in `throws _`, `throws Array<_>` or `Promise<T, _>`. A `_` anywhere else reports an error that suggests the inferred type to write, and an error-type `_` that infers a type holding a lifetime is rejected.
- 8545c36: Indexing a type parameter `T` by a key whose type is bounded by `keyof T` infers the indexed-access type `T[K]`, so `fn pick<T, K: keyof T>(item: T, key: K) { return item[key] }` returns `T[K]`. A call such as `pick({name: "a", id: 1}, "name")` checks the key against the argument and has type `"a"`.
- 71de8e5: A method in an object type carries a lifetime that bounds the borrows it holds, written `{'a m(&self) -> number}`. A method written without one takes the lifetime a `fn` type takes in the same place, so `take(&{m: fn () { return p.x }})` is accepted for `declare fn take(t: &{m(&self) -> number}) -> number` where `p` is a borrowed parameter. A parameter's method may then hold a short borrow, so passing `t: &{m(&self) -> number}` on to an interface, whose methods are `'static`, needs `t: &{'static m(&self) -> number}`.
- d7a446f: A closure parameter with no annotation now needs its context to supply a type. The context can be a call argument, an annotated binding, a store into a typed field, or the return of a function with a written return type. A parameter with neither reports `parameter 'p' has no type, and nothing the closure flows into supplies one`.
- 2ec60df: A `&mut` borrow can be stored into a module-level `&mut` binding. With `declare var sink: &mut {x: number}`, both `sink = &mut p` for a local `val mut p` and `sink = m` for a parameter `m: &'static mut {x: number}` check, and the source can still be written afterwards. A `&` borrow stored into such a binding is still rejected, and the error points at the source's type.
- 899cd96: A `mut` binding in a destructuring pattern no longer keeps `undefined` in its type when its default fills that case in, and it keeps the literal members of a union it widens.
- 2f2b30f: `Object.keys` takes its argument through an immutable borrow, so an immutable binding is accepted. On an exact object such as `{x: number, y: number}` it returns `Array<"x" | "y">`, and on an inexact object it returns `Array<string>`.
- dac1a68: An object that does not fill an object type because of one member reports that member instead of `cannot constrain object <: object`. Passing a `{ new (n: number) -> string }` where `{ (n: number) -> string }` is expected reports `object declares a construct signature, not a call signature`, and passing `{}` there reports `object is missing a call signature`. A named member of the wrong kind reports `` object declares member `m` as a property, not a method ``.
- a3db883: A closure rejected because an interface or a type alias writes a function with no lifetime is reported against that declaration. For `interface I { m(&self) -> number }` and `declare fn take(t: &I) -> number`, passing `&{m: fn () { return p.x }}` where `p` is a borrowed parameter reports "this closure borrows `p`, but method `m` of `I` has no lifetime, which means 'static there; pass a function that borrows nothing". The message for a type alias also suggests giving the alias a lifetime parameter.
- b8710bb: A property fills a method, getter, or setter of an object type when its type allows it. `{m: fn (a: number) -> number}` is accepted where `{m(&self, a: number) -> number}` is expected, and `{x: number}` is accepted where `{get x(&self) -> number, set x(&mut self, v: number)}` is expected. A `readonly` property fills a getter and not a setter. A method still does not fill a property, and the error reads `` object declares member `m` as a method, not a property ``.
- e912f2b: A function written to return a recursive alias that no finite value inhabits, such as `type Next = {next: Next}`, reports that a call to it never returns. This is the same report a function gets when its return type is inferred without a base case.
- 7949362: An object rejected against a union of object types says why instead of reporting `cannot constrain object <: object | object`. Assigning `{tag: "c"}` to `{tag: "a", x: number} | {tag: "b"}` reports `` object matches no member of the union: `tag` is "c", expected "a" | "b" ``. Assigning `{tag: "a"}` reports `` object does not match the union member with `tag` "a": object is missing property: x ``. A union whose members share no literal tag reports both types in full, as in `cannot constrain {z: 5} <: {x: number} | {y: number}`.

## 0.1.1

### Patch Changes

- 6e45d7d: License `@escalier/cli` and its binary packages under Apache-2.0 and `@escalier/runtime` under 0BSD, and ship the licence and third-party notices in each package.

## 0.1.0

### Minor Changes

- 9ac2d50: Ship the standard library's `.esc` files in `@escalier/cli`, so `escalier build` works outside the escalier repo. The `escalier` command points the binary at them through `ESCALIER_STDLIB_DIR` unless you set it yourself. `getStdlibDir()` returns their directory for tools that spawn the binary themselves. The platform packages now keep the binary's execute permission when `pnpm` packs them.
- a65ef7a: Run the native escalier binary from the matching `@escalier/cli-<platform>-<arch>` package instead of the wasm build. Set `ESCALIER_BINARY_PATH` to use a binary of your own. `getBinaryPath()` returns the path of the binary for tools that spawn it themselves.

### Patch Changes

- 5debb14: Start each compiled `bin/` script with `#!/usr/bin/env node`, so a package's `bin` commands run when npm, pnpm or yarn installs them.
- 6c92d5a: Fix `escalier build` on Windows, which compiled no files because it read source paths with backslashes.
