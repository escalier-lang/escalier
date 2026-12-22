# Reference values a package exports

## 1. Overview

A package hands its importers values. Some are fresh, so the importer can own
them. Others are shared with the package, so the importer may only borrow them.
This document states how Escalier decides which is which, for three kinds of
package:

- An Escalier package, whose source states ownership.
- A TypeScript package read from its `.d.ts` files, which states none.
- The `std:*` and `web:*` pseudo-packages, which are generated from TypeScript's
  own `lib.*.d.ts` files.

A **reference value** here is a value with identity that more than one holder
can see: an array, a map, a set, an object or a class instance. A number or a
string is copied and raises none of these questions.

The rules rest on the ownership model in
[docs/09_ownership.md](../../docs/09_ownership.md). Three parts of it matter
most:

- An owned value has one holder, who may make it mutable or move it.
- A borrow reaches a value someone else owns, and comes in two kinds. An
  immutable borrow `&T` only reads the value and never becomes mutable. A
  mutable borrow `&mut T` may also change the value through that borrow.
  Neither kind can be moved or kept as an owned value, so passing a borrow where
  an owned value is expected is an error.
- A `'static` borrow, of either kind, reaches a value that lives for the rest of
  the program, such as module-level state.

Each section describes the behaviour Escalier should have. Every rule ends with
its status. "Implemented" means the compiler on `main` follows the rule. "To do"
names the issue that tracks the work.

## 2. Escalier packages

An Escalier package's signatures carry ownership, because the checker infers it
from the source. An importer sees the same types the package's own code does.
No heuristic is needed.

### 2.1 Module-level values

The module owns each module-level value. Every use of a module-level binding,
in a function body, in another initializer or in an importer, reads it through
a `'static` borrow. A `val` gives an immutable borrow and a `val mut` gives a
mutable one:

```esc
export val xs: Array<number> = [1, 2]          // users see &'static Array<number>
export val mut counts: Array<number> = []      // users see &'static mut Array<number>
```

Since every use is a borrow, no use can move the value. Each of these is
rejected:

- Moving it inside a function body. `fn f() { val m = xs }` reports
  `cannot move module-level value 'xs' inside a function. Borrow it with &xs`.
  Implemented, by PR #2211.
- Calling a method that takes `self` by value. `fn f() { return tok.consume() }`
  reports `cannot move module-level value 'tok' inside a function. The method
  'consume' takes self by value, so calling it moves 'tok'`. Implemented, which closed
  issue #2232.
- Binding it to a `val mut` at module level. `val mut ys = xs` reports
  ``cannot move module-level value 'xs' into a `mut` binding, since the module
  keeps it. Borrow it with &xs``. Implemented.
- Passing it to an owned parameter. `fn f() { take(xs) }` is rejected.
  Implemented, by PR #2521, which reports the move with the inside-a-function
  message above. To do, PR #2215, for a message that names the parameter:
  `cannot move module-level value 'xs' into an owned parameter. Make the
  parameter a borrow and pass &xs`.
- Moving it in another module-level initializer. `val ys = xs`, `Holder(xs)`,
  `take(xs)` and `{items: xs}` each hand `xs` to a second owner, and two such
  initializers can move the same value twice. To do, issue #2230 and issue #2231.
- Moving another package's value in an importer's top-level initializer.
  `val m = stats.counts` binds the array `stats` owns. To do, issue #2233.

Under the `'static` borrow rule, the last three cases fail the same check as the
first ones, with no separate checks for initializers or receivers. Issue #2234 tracks
the rule itself. Until it lands, each case is its own check.

A one-time handoff in an initializer, such as `val h = Holder(xs)`, is an error
under this rule. The author writes the value inline, as `Holder([1, 2])`, or
gives `Holder` a borrow parameter.

These patterns stay allowed:

- Reading or mutating module-level state through a borrow.
- Reassigning a `var` with a fresh value inside a function. The module takes
  ownership of the new value.
- Initializing a `val` from a fresh value or from a function's owned result.
- A module-level object that holds borrows of other module-level values, since
  the borrows are `'static`.
- Any expression as an initializer. `FindCycles` in
  `internal/dep_graph/cycles.go` reports a value cycle that an initializer
  reaches, so no initializer reads a value before it is set.

Several mutable borrows of one module-level value don't conflict, since Rule 3 in
`planning/lifetimes/requirements.md` allows several mutable references to one
value.

### 2.2 Function returns

The inferred return type says whether the caller owns the result:

```esc
export val xs: Array<number> = [1, 2]
export val mut counts: Array<number> = []

export fn get() { return &xs }                            // fn () -> &Array<number>
export fn tally() { return &mut counts }                  // fn () -> &mut Array<number>
export fn fresh() { return [1, 2] }                       // fn () -> [1, 2]
export fn copyOf() -> Array<number> { return [...xs] }    // fn () -> Array<number>
export fn leak() -> Array<number> { return xs }           // rejected
```

- `get` returns an immutable borrow of module-level state. A caller can read the
  result but not make it mutable. Implemented.
- `tally` returns a mutable borrow. A caller can push to the array, but cannot
  move it or keep it as an owned value. Taking `&mut` of an immutable `val` is
  rejected. Implemented.
- `fresh` and `copyOf` build a new value on each call, so the caller owns it.
  Implemented.
- `leak` is rejected, since returning `xs` as owned would move it. Implemented.

A package author who wants callers to own a result returns a fresh value. One
who wants to share state returns a borrow, or exports the binding itself as
2.3 describes.

### 2.3 What an importer sees

An importer sees each function's inferred signature, and each module-level
value as the `'static` borrow from 2.1. With the declarations from 2.2 in a
package named `stats`:

```esc
import "stats"

val a = stats.get()                        // &Array<number>
val b = stats.tally()                      // &mut Array<number>
val c = stats.fresh()                      // [1, 2]
val d = stats.copyOf()                     // Array<number>

fn read() { val r = &stats.xs }            // r: &Array<number>
fn write() { val w = &mut stats.counts }   // w: &mut Array<number>
fn take() { val m = stats.counts }         // rejected
```

- Calls return the types 2.2 lists. Implemented.
- `read` takes an immutable borrow of `stats.xs`. Implemented.
- `take` is rejected with `cannot move module-level value 'stats.counts' inside
  a function. Borrow it with &stats.counts`. Implemented.
- `write` takes a mutable borrow of `stats.counts`, so an importer can change a
  `val mut` without an accessor function. To do, issue #2234. Today the importer
  reads `counts` without its `mut`, so `write` reports `cannot constrain
  immutable Array<number> <: mutable Array<number>`, and only a function such as
  `tally` lets an importer change it.
- Displayed types leave out `'static` where the borrow is implied, so hover and
  error messages show `&Array<number>`. To do, issue #2236.
- The generated `.d.ts` marks an immutable module-level value `readonly`, so
  TypeScript callers can't mutate it. To do, issue #2235. Today
  `export val nums = [5, 1.23, -1]` emits
  `export declare const nums: [5, 1.23, -1]`.

### 2.4 Scripts

A script's top-level bindings are locals of one body, not module-level values,
so 2.1 doesn't apply. A closure in a script that passes a top-level value to an
owned parameter takes the value, and a later use of it is a use-after-move.
Implemented on `main`. PR #2215 adds `TestScriptValuePassedToOwnedParam`, which
covers it.

### 2.5 Alternatives considered

Rust treats a `static` the same way. Every use of a `static` is a `&'static`
borrow, so `let v = XS;` reports `cannot move out of static item`. Escalier
differs in two places:

- Rust requires a constant initializer, and a value that allocates needs
  `LazyLock`. Rust has no code that runs before `main` and no order for
  initializing statics across crates. A JavaScript module runs on one thread in
  a fixed order, and the cycle check in 2.1 covers the remaining risk, so an
  Escalier initializer can be any expression.
- Rust requires a `static` to be `Sync`, and `static mut` needs `unsafe` at
  every use. Escalier allows a plain `&'static mut` borrow, since its borrow
  rules allow several mutable references to one value.

Banning owned reference values at module level was rejected. Module-level
lookup tables, configuration objects, registries, caches and class instances
are common in JavaScript-style code, and a ban would push each of them into a
function or a lazily built value.

## 3. TypeScript packages

A `.d.ts` file says nothing about ownership. TypeScript lets any holder of an
array mutate it unless its type says `readonly`, and that keyword only promises
that this one view won't be used to mutate. It does not say whether anyone else
holds the value. `internal/dts_to_esc` converts each `.d.ts` into Escalier
declarations and picks an ownership for each position.

Each answer is a guess. The interop rules I1 to I3 in
`planning/ownership_rules/requirements.md` decide the guess where nothing else
does. I3 says an uncertain answer takes the form that rejects more programs, so
a wrong guess makes a call stricter than it needs to be, never unsound. An
override, described in 3.6, replaces any guess.

Once the conversion gives every position an ownership, a call into a TypeScript
package is checked the same way as a call into an Escalier package.

### 3.1 Consts

`export declare const items: readonly number[]` is a module-level value of the
package, so 2.1 applies. An importer reads it through a `'static` borrow, which
is immutable for a `const`. Implemented for function bodies. Top-level
initializers in the importer are to do, issue #2233.

### 3.2 Returns

A function's return type decides whether the caller owns the result.

| `.d.ts` return | Converted return | Status |
|---|---|---|
| `number[]`, with no array parameter it may share with | `Array<number>`, owned | Implemented |
| `readonly number[]`, `ReadonlyArray<number>` | `&'static Array<number>`, unless 3.3 judges it fresh | Implemented, PR #2213 |
| `ReadonlyMap<K, V>`, `ReadonlySet<T>` | `&'static Map<K, V>`, `&'static Set<T>`, unless 3.3 judges it fresh | Implemented, PR #2213 |
| `Items`, where `type Items = readonly number[]` | `&'static Items` | Implemented, PR #2220 |
| An object or tuple type that may share structure with an object or tuple parameter | `&'a mut T`, tied to that parameter | Implemented, PR #2365 |
| `number[]` that may share structure with an array parameter, as in `reverse(xs: number[]): number[]` | `&'a mut Array<number>`, tied to that parameter | To do, issue #2222 |

The guess for a mutable `T[]` return with no array parameter is that the
function builds it fresh. A package that keeps the array needs an override that
declares `&'static mut Array<T>`.

An array return that may share structure with an array parameter is tied to
that parameter, the same as an object return. It depends on array parameters
becoming borrows under 3.4. Under I3 this also borrows the result of a function
that builds a fresh array from its argument, such as `slice` or `concat`. That
is stricter than needed but sound, and an override or a fresh-return signal
like those in 3.3 makes the result owned.

The readonly borrow applies at any depth of the return type.
`Promise<readonly number[]>` becomes `Promise<&'static Array<number>>`, and
`{ items: readonly number[] }` becomes `{items: &'static Array<number>}`. It
applies to methods, statics, overload arms and function-typed consts. Awaiting
the promise keeps the borrow. Implemented.

The borrow does not apply inside a parameter list. In
`onItems(cb: () => readonly number[]): void`, the array is the return type of
`cb`, which the caller writes and hands to the package, so it stays owned.
Implemented.

A reference to an alias resolves the way TypeScript looks a name up. It tries
the namespace the reference is written in, then each enclosing namespace, and a
qualified reference such as `ro.Items` resolves. Implemented.

A readonly collection in an interface field is borrowed the same way as a
readonly return. To do, issue #2320.

`val mut m = d.make()` on a borrowed result is reported at the binding, since a
borrow's mutability belongs to its type and the `mut` has no effect. To do,
issue #2223. Today the first error appears at the first write.

### 3.3 Fresh versus shared readonly returns

A readonly return that builds a new collection on each call becomes owned.
Every other readonly return stays an immutable `'static` borrow. To do, issue #2219.

```ts
export declare function range(n: number): readonly number[];   // fresh, so owned
export declare function getItems(): readonly number[];         // shared, so borrowed
```

A return that no signal decides stays a borrow. Treating a shared collection as
owned lets the caller mutate state the package still reads, which is unsound.
Treating a fresh one as a borrow only rejects a program that would have been
safe.

These signals are listed from strongest to weakest:

1. An explicit annotation. A per-package override file, or a JSDoc tag in the
   `.d.ts`, states the answer. Only this signal and signal 2 can make a getter or
   a property owned.
2. The package's JavaScript. When the package ships its source, an analysis
   of the function body can see whether each return builds a new collection,
   such as an array literal or the result of `map` or `slice`, or returns
   one the module holds. A body that only returns new collections is fresh,
   and one that returns a module-level or `this`-reachable collection is
   shared. To do, issue #2574, which tracks analysing third-party JavaScript
   for kept callbacks. The same analysis would answer this question.
3. The declaration form. A getter or a readonly property returns shared state.
   A method or a function may return either.
4. The parameters. A function with no parameters more likely returns state it
   holds. One that computes from its arguments more likely builds a new value.
   This signal alone never judges a return fresh, since `getItemsFor(id)` reads
   shared state too.
5. The name. A name that starts with `create`, `make`, `to`, `from`, `range`,
   `clone` or `copy` suggests a fresh value. A name that starts with `get` or
   names a field suggests a shared one.

A return is judged fresh only when signal 1 or 2 says so, or when signals 4 and
5 both point to a fresh value and signal 3 does not rule it out. `createItems()`
has a fresh-sounding name but no parameters, so it stays a borrow.
`createRange(n)` has both signals pointing to a fresh value, so it becomes
owned.

Issue #2219 is done when `internal/dts_to_esc/ref_rewrite.go` applies these signals.
A return judged fresh must be bindable with `val mut m: Array<number> = …`, and
one judged shared must still be rejected. Tests should cover both in
`TestNodeModulesImportRejectsUpgradingAReadonlyViewCall` and
`TestNodeModulesImportReadsAReadonlyCollection`.

### 3.4 Parameters

Each parameter is bare, an immutable borrow, a mutable borrow or owned. The
first rule below that gives an answer decides:

1. An override or a JSDoc tag states the form. To do, issue #2207 and issue #2222.
2. A value type keeps its bare type, under I2. That covers a primitive and a
   promise. Implemented, PR #2365.
3. A callback is a bare `fn` type, which the callee only calls during the call.
   `forEach(callbackfn: (value: T) => void)` converts to
   `forEach(callbackfn: fn (value: T) -> unknown)`. Implemented. A callback the
   callee keeps, as `addEventListener` and `setTimeout` do, is a `'static fn`.
   To do, issue #2573 for the Web APIs and issue #2574 for third-party JavaScript.
4. A reference type whose every reachable slot is `readonly` or a value type is
   an immutable borrow, under I1. `Readonly<{a: number}>` becomes
   `&Readonly<{a: number}>`. Implemented for object types. `readonly number[]`
   becomes `&Array<number>`. To do, issue #2222.
   A `readonly T[]` whose elements hold writable slots becomes
   `&Array<&mut T>`. The outer `&` freezes the array's slots and each element
   stays writable, which is what TypeScript's `readonly` allows.
   `readonly Todo[]` becomes `&Array<&mut Todo>`, and a caller passes
   `&mut todos`. A `&mut Array<T>` coerces to `&Array<&mut T>`, since the
   mutable borrow already grants writes to every element. A `&Array<T>` does
   not, since an immutable borrow freezes the elements too. To do, issue #2967.
5. A function or method name that says the callee keeps its argument makes the
   parameter a `'static` mutable borrow. The names are `register`, `add`,
   `set`, `push`, `append`, `insert`, `subscribe` and `on`.
   `register(handlers: Handler[])` converts to
   `fn (handlers: &'static mut Array<Handler>) -> void`. An override can narrow
   it to `&'static`. A caller passes a module-level value or a local the same
   way, and passing a local pins it, as 5.1 describes. To do, issue #2222 for
   the conversion and issue #2969 for pinning.
6. Any other reference type is a mutable borrow, under I3. That covers an
   object, a class instance, a tuple and an array.
   `count(o: {n: number})` converts to `fn (o: &mut {n: number}) -> number`,
   and a caller writes `d.count(&mut o)`. Implemented for objects, class
   instances and tuples. To do for arrays, issue #2222. `applyBorrowDefaults` in
   `internal/dts_to_esc/borrow_defaults.go` borrows a parameter only when the
   package declares its type as an object, and `Array` comes from the standard
   library, so `sortInPlace(xs: number[])` still converts to an owned
   `Array<number>`.

A rest parameter, a `this` parameter, a constructor parameter and a setter
parameter keep their types as written. Implemented. Receivers follow their own
policy. `Classify` in `internal/dts_to_esc/mutability.go` decides whether a
method mutates `self`, using a `get` prefix rule and other name heuristics below
user and built-in overrides. Implemented, with the policy open in issue #577 and issue #500.

Under these rules a module-level value reaches a package parameter the same way
it reaches an Escalier one:

```esc
import "lod" as lod

val mut xs: Array<number> = [1, 2]

fn f() {
    lod.sortInPlace(&mut xs)   // a mutable borrow parameter, from rule 6
    lod.register(&mut xs)      // a 'static mutable borrow parameter, from rule 5
}
```

On `main`, an owned package parameter takes its argument the same way an
Escalier one does. The call moves a local argument, and a module-level
argument is rejected as 2.1 describes. PR #2215, which is open, exempts
package calls from that rejection, since a package parameter's ownership is a
guess, and still checks a borrow the argument carries for escaping the
caller's frame. Issue #2222 is done when the conversion applies
the rules above, package calls no longer need that exemption, and tests cover
an immutable borrow, a mutable borrow and an owned parameter with the caller
errors each one produces.

### 3.5 Lifetimes

A borrowed return is tied to the parameter it may borrow from. Otherwise it is
`'static`.

- An object return that may share structure with an object parameter takes a
  lifetime parameter shared with that parameter. Implemented, PR #2365.
- A return whose type matches an array parameter's element type aliases that
  parameter. `first<T>(xs: readonly T[]): T` returns a borrow tied to `xs`. To
  do, issue #2964. Phase 12 of `planning/lifetimes/implementation_plan.md`
  lists the rules.
- A method that returns `this` aliases its receiver. To do, issue #2965.

### 3.6 Overrides

An override restates a package's declaration in Escalier syntax, and the stated
types replace the converted ones. It can give a return, a parameter or a
receiver any ownership, mutability and lifetime. One override file per package
answers all three. `planning/interop_mutability/requirements.md` defines the
format:

- Override files are `.esc` files under an `overrides/` directory next to a
  `package.json`.
- The consuming project's own `overrides/` wins over overrides a dependency
  ships in `node_modules/<dep>/overrides/`, and both win over the built-in
  overrides bundled with the compiler.
- An `override declare module "x" { ... }` block patches the exports of
  package `x`. `override declare global { ... }` patches globals.

```esc
override declare module "some-lib" {
  export fn range(n: number) -> Array<number>             // fresh, so owned
  export fn getItems() -> &'static mut Array<Item>        // shared and mutable
  export fn register(handlers: Array<Handler>) -> void    // keeps handlers
  export fn sortInPlace(xs: &mut Array<number>) -> void   // mutates xs
  export fn first<'a, T>(xs: &'a Array<T>) -> &'a T       // borrows from xs
}
```

Loading override files is to do, issue #2207. `OverrideLookup` in
`internal/dts_to_esc/mutability.go` has no implementation, so every caller
passes a nil store. A mutable `'static` borrow return, as `getItems` declares
above, is the only way a converted package can hand out shared state its
callers may change, since no `.d.ts` spelling implies it.

## 4. The standard library

The `std:*` and `web:*` pseudo-packages are generated from TypeScript's
`lib.*.d.ts` files and committed under `internal/interop/data`. They go through
a different path from npm packages, and some of section 3 does not apply.

### 4.1 Readonly types

The generator merges each readonly twin into its mutable class. The members of
`ReadonlyArray<T>` join `class Array<T>` as `&self` methods, and a reference to
`ReadonlyArray<T>` becomes `Array<T>`. Implemented.

```ts
// lib.es5.d.ts
interface TemplateStringsArray extends ReadonlyArray<string> { ... }
// lib.es2020.intl.d.ts
function getCanonicalLocales(locale?: string | readonly string[]): string[];
```

```esc
// std:string
export declare interface TemplateStringsArray extends Array<string> { ... }
// std:intl
export declare fn getCanonicalLocales(locale?: string | Array<string>) -> Array<string>
```

### 4.2 Returns

A standard-library return is owned. The generator does not apply the readonly
borrow from 3.2 or the heuristics from 3.3. Implemented.

Most standard-library functions that return a collection build a new one, such
as `Array.prototype.map`, `Object.keys` and `Intl.getCanonicalLocales`. A
`'static` borrow on those would reject ordinary code like
`val mut keys: Array<string> = Object.keys(&mut o)`. The readonly rule stays
specific to `ConvertModuleWithOverrides`, the path npm packages take. The
standard library is small enough to review by hand, and a heuristic that
misjudges a standard-library function affects every Escalier program.

### 4.3 Shared values

A `readonly` property of a standard-library interface whose type is a
reference type is a `'static` borrow, since the runtime may hold the value and
change it. These are examples:

- `navigator.languages`, an array the browser holds.
- `node.childNodes`, a `NodeList` that changes as the document changes.
- `document.styleSheets`, a `StyleSheetList` the document holds.

```esc
val ts = ev.dataTransfer.types     // ts: &'static Array<string>
ts.push("x")                        // rejected
val mut mine = ts.slice()           // accepted: a fresh copy the caller owns
```

An overlay marks a property whose getter builds a fresh value on each read as
owned. An overlay is the override mechanism in `internal/dts_to_esc/overlay.go`
that the generator already applies. This follows 3.3, where a readonly return
from an npm package is a borrow unless a signal shows it is fresh. To do,
issue #2966.

An owned value that the holder may not make mutable would also be safe, but
Escalier lets an owner move an immutable value into a `val mut` binding, so it
would need an exception to that rule. The borrow needs none.

### 4.4 Parameters

Standard-library parameters follow rules 1 to 4 and 6 of 3.4. Rule 5's name
heuristic stays off, and an overlay marks each parameter the runtime keeps, such
as `Array.prototype.push`'s items and `Map.prototype.set`'s value. To do,
issue #2222. On `main`, a call into the prelude or a pseudo-package moves an
argument passed to an owned parameter, the same as an npm package call. PR
#2215 applies its package-call exemption to these calls too.

### 4.5 Regeneration

Any change to these rules regenerates `internal/interop/data`, and the fixtures
that print standard-library types change with it. Run both
`UPDATE_SNAPS=true go test ./...` and `UPDATE_FIXTURES=true go test ./cmd/...`
after regenerating, so snapshots and fixtures stay in sync.

## 5. Keeper parameters, pinning and effects

### 5.1 Pinning

A keeper parameter takes a `'static` borrow rather than an owned value, so a
caller keeps using what it registered. A module-level value already lives for
`'static`. A local becomes *pinned* when a borrow of it escapes into a
`'static` place. A pinned local can still be read and written, but it can't
be moved for the rest of its scope, because the `'static` borrow never ends.
An immutable borrow of it doesn't stop the other holder from writing, as 5.2
describes. The garbage collector keeps the value alive after the local's
frame returns. To do, issue #2969.

```esc
val mut extra: Array<Handler> = [auditHandler]
lod.register(&mut extra)     // extra is pinned
extra.push(otherHandler)     // accepted
return extra                 // rejected: cannot move 'extra': lod.register(&mut extra) keeps a borrow of it (line 2)
```

The same rule covers Escalier code, such as `registry.push(&mut local)` into a
module-level registry, and a `'static fn` closure that captures a local by
borrow. Pinning follows these rules:

1. A pin follows lifetimes, not syntax. `val r = &mut extra; lod.register(r)`
   pins `extra` too.
2. A pin covers the containing value. Pinning `&mut o.items` also rejects a
   later move of `o`.
3. A pin through `&'static` also makes the local read-only from then on.
4. Only `'static` destinations pin. A borrow that escapes into a caller's
   shorter `'a` place stays an error.
5. Every error a pin causes names the pinning call, and hover shows the local
   as pinned.

### 5.2 Narrowing across calls

Whoever holds a `'static mut` borrow can write the value during any call. This
applies to a module-level `val mut` and to a pinned local. An immutable borrow
of such a value can't promise that nothing writes it, so it doesn't freeze the
value. A callee can't tell where its `&` came from, so a narrowed field of a
`&` parameter keeps its narrowed type only across calls that are `pure`.
To do, issue #2968. Pinning lands after this rule.

```esc
fn describe(e: &Entry) -> string {
    if e.kind == "file" {
        val n = basename(e.path)   // basename is pure: narrowing survives
        notify()                   // may run a handler that writes e
        return e.path              // rejected: e.kind is back to the full union
    }
    return ""
}
```

### 5.3 Effects

Each function has an inferred effect, the set of state its body may touch. For
now the set is either empty, written `pure`, or top, meaning the function may
touch any state. A function that reads or writes a module-level or pinned
value, calls a function value whose type has no effect annotation, or calls a
`.d.ts` function is top. `pure fn(...)` is allowed in types, so a callback
parameter can require a pure function, and it is never required on a
declaration. To do, issue #2970.

The effect is stored as a set so that later work can add elements between
empty and top without changing inference, subtyping or the narrowing check.
Kinds such as `throws` and locations such as `writes('a)`, named by lifetime,
are the next steps if real code shows `pure` alone ending too much narrowing.

## 6. Related issues and pull requests

- Issue #2207: loading interop override files for `.d.ts` packages.
- PR #2211: rejects moving a module-level value inside a function.
- PR #2213: returns an npm readonly collection as a `'static` borrow.
- PR #2215: names the parameter when a module-level value is passed to an owned
  parameter, and exempts package calls.
- PR #2521: reports module-level moves, including into an owned parameter.
- Issue #2219: telling a fresh readonly return from a shared one.
- PR #2220: borrows a readonly collection returned through a type alias.
- Issue #2222: the ownership and mutability of `.d.ts` parameters.
- Issue #2223: a diagnostic for `val mut` on a borrow, whose `mut` has no effect.
- Issue #2230: a module-level initializer can give one mutable value two owners.
- Issue #2231: a module-level value can be moved twice by module-level initializers.
- Issue #2232: a consuming method could move a module-level instance inside a
  function. Fixed on `main`.
- Issue #2233: an importer's top-level initializer can move another package's
  module-level value.
- Issue #2234: read every module-level reference value through a `'static` borrow.
- Issue #2235: emit an immutable module-level value as `readonly` in `.d.ts` output.
- Issue #2236: omit the implied `'static` when rendering a module-level value's
  borrow type.
- PR #2365: applies the value-type and uncertain-answer defaults in the declaration
  converter.
- Issue #2320: a readonly collection in an npm interface field can be pushed onto.
- Issue #2967: pass `&mut Array<T>` where `&Array<&mut T>` is expected.
- Issue #2968: end narrowing through a value a `'static mut` borrow reaches at calls.
- Issue #2969: pin a local when a borrow of it escapes into a `'static` place.
- Issue #2970: infer whether a function is `pure`.
- Issue #2573 and issue #2574: marking callbacks a callee keeps as `'static fn`.
- Issue #2964: tie a `.d.ts` return of an array's element type to that array parameter.
- Issue #2965: tie a `.d.ts` method that returns `this` to its receiver.
- Issue #2966: read a standard-library `readonly` property as a `'static` borrow.
- Issue #577 and issue #500: receiver mutability for `.d.ts` methods.
