# @escalier/cli

## 0.1.2

### Patch Changes

- 0f5e5f5: End the `building: <pkg>` line before printing the package's errors, so each error starts on a line of its own instead of running on from the package path.
- 73a1a94: An unannotated closure parameter takes its type from the function type the closure flows into before its body is checked. The contexts are a call argument, the initializer of an annotated binding, a store into a typed field or element, and the return of a function with a written return type. `Object.keys(p).map(fn (k, ...) { return p[k] })` now infers `Array<number>`, and a body that moves out of a borrowed parameter reports the error at the move. An overloaded callee types the parameter only when every arm that accepts the call agrees on its type.

  A union field read through a borrow now borrows each object member, so `x.inner` with `inner: Box | null` reads as `&Box | null` and cannot fill an owned slot.

- 5e28529: A module-level function or method may write `_` in its signature only in its error type, as in `throws _`, `throws Array<_>` or `Promise<T, _>`. A `_` anywhere else reports an error that suggests the inferred type to write, and an error-type `_` that infers a type holding a lifetime is rejected.
- 8545c36: Indexing a type parameter `T` by a key whose type is bounded by `keyof T` infers the indexed-access type `T[K]`, so `fn pick<T, K: keyof T>(item: T, key: K) { return item[key] }` returns `T[K]`. A call such as `pick({name: "a", id: 1}, "name")` checks the key against the argument and has type `"a"`.
- 899cd96: A `mut` binding in a destructuring pattern no longer keeps `undefined` in its type when its default fills that case in, and it keeps the literal members of a union it widens.
- 2f2b30f: `Object.keys` takes its argument through an immutable borrow, so an immutable binding is accepted. On an exact object such as `{x: number, y: number}` it returns `Array<"x" | "y">`, and on an inexact object it returns `Array<string>`.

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
