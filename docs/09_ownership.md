# 09 Ownership

Escalier tracks, for every reference-shaped value, which binding **owns** it and
which bindings **borrow** it. This is what lets the compiler guarantee the
property [Mutability](08_mutability.md) states:

> No immutable reference ever observes a mutation. If a value is reachable
> through an immutable reference that is live at some point, then between the
> creation of that reference and its last use, the value is not mutated through
> any other path.

Correctness comes first: the invariant holds on every accepted program. Precision
is the secondary goal — among the programs that preserve it, reject as few as
possible.

## Owned and borrowed

At each point in the program, an object, tuple, array, or class instance is
either owned by a binding or borrowed from an owner. The distinction is written
in the type. A borrow's mutability is part of its type too. An owned value's
mutability is not, since it belongs to the binding that owns the value, so the
owned column below shows a binding.

| | owned | borrowed |
|---|---|---|
| **immutable** | `val p: {x: number}` | `&{x: number}` / `&'a {x: number}` |
| **mutable** | `val mut p: {x: number}` | `&mut {x: number}` / `&'a mut {x: number}` |

- **Owned** — the binding is the value's owner and the value's lifetime is the
  binding's own region.
- **Borrowed** — the value is a reference into storage owned elsewhere, valid
  only for the borrow's lifetime, written with a leading `&`.

Ownership and mutability are orthogonal. Ownership decides who is responsible for
the value and whether a transfer consumes the source. Mutability decides whether
writes are allowed.

Primitives, functions, and promises are **value types**. They are never wrapped
in a borrow, ownership does not apply to them, and they are freely duplicated.

## How ownership is decided

1. **Freshly produced values are owned, and immutable by default.** An object,
   tuple, or array literal and a class constructor call all yield a value the
   binding owns. Opt into mutability at the binding, as in `val mut p = ...` or
   a `mut p` parameter. A binding is mutable only when it is written `mut`, and
   `mut` never appears inside an owned type.
2. **A parameter is owned or borrowed according to its annotation.** `p: &T` and
   `p: &mut T` borrow, and the caller keeps the value. A bare `p: T` is
   consuming: the signature declares an ownership transfer. A
   `mut p: T` parameter consumes its argument the same way and has the same type
   as `p: T`. The `mut` lets the body write the value it now owns. An
   unannotated parameter is inferred from whether the body lets the value escape.
   One whose members the body only returns, compares, or computes with, as in
   `return p.x` or `p.x + 1`, does not escape, so it is a borrow. A field read
   through it keeps the borrow, so `fn read(p) { return p.x }` infers as
   `fn <T0, 'a>(p: &'a {x: T0}) -> &'a T0`, and a caller cannot write through
   what `read(&b)` returns. A use that needs a value type, as `read(&b) + 1`
   does, copies the field out of the borrow. Any other use leaves the parameter
   owned, unless that use needs a borrow, as passing it straight to a `&`
   parameter in `g(p)` does. A parameter that escapes into a destination whose
   type leaves ownership open is a `'static` borrow when the body never writes
   it, as [What counts as escape](#what-counts-as-escape) describes. A function
   passed straight to a call takes its parameters' types from the callee's
   signature instead.
3. **A bare annotation is owned; a `&` annotation borrows.** This holds in every
   annotation position — a binding, a return type, a field, a parameter. So
   `val q: &{x: number} = &p` borrows `p` and leaves it usable, while
   `val q: {x: number} = p` moves `p` into `q` and consumes it. An owned value
   fills a `&` destination only with the borrow written, so
   `val q: &{x: number} = p` reports
   ``this value is borrowed by its destination, so write the borrow: `&` ``.
4. **A member read through a borrow borrows the field.** With `line: &Line`,
   `line.start` reads a borrow of `start` that lives as long as `line` does, so
   the read is written `&line.start`, or `&mut line.start` through a `&mut`
   receiver. `val s = line.start` reports
   ``this value is borrowed by its destination, so write the borrow: `&` ``.
   A read that ends at a value type copies and needs nothing written, as
   `line.start.x` does. A field declared as a borrow hands its borrow on, and a
   read off an owned receiver yields the owned field. A method receiver and a
   destructuring pattern borrow without the `&`, so `line.start.norm()` and
   `val {start} = line` need nothing written.
5. **Escape forces ownership and a lifetime.** A value that flows into storage
   outliving its current binding has its lifetime constrained to outlive the
   destination.

A binding can also borrow with the `&` alone and no annotation, which avoids
repeating the pointee's shape:

```esc
val q = &p       // q: &Point — immutable borrow
val r = &mut p   // r: &mut Point — mutable borrow; requires `val mut p`
```

Passing an **owned** value to a borrowing parameter takes the same `&` or `&mut`,
following Rust. The borrow is written at the call rather than inferred from the
signature, so a reader sees at the call site that the callee only borrows:

```esc
fn read(p: &{x: number}) -> number { return p.x }
fn bump(p: &mut {x: number}) { p.x = 1 }

fn go() {
    val mut p = {x: 0}
    bump(&mut p)
    val n = read(&p)
}
```

An argument that is *already* a borrow passes as-is; there is nothing to borrow
again.

**Method receivers are the exception.** Calling a method whose `self` is borrowed
needs no marker — `c.read()`, never `(&c).read()` — because the receiver's
mutability is already written on `self` in the method's own parameter list and
there is only ever one receiver to mark.

The call-site `&` is required. With an owned `p`, `read(&p)` is accepted and
`read(p)` reports
``this argument is borrowed by the callee, so write the borrow: `&` ``.

## Copy, borrow, move

At every site where a value flows from a source into a destination, the transfer
has one of three outcomes.

1. **Copy.** The source is a value type, so the transfer never consumes it. An
   immutable borrow is copyable too: copying one yields another immutable borrow
   of the same value.
2. **Borrow.** The destination takes a reference whose lifetime is bounded within
   the source's region. The source keeps ownership and stays usable.
3. **Move.** Ownership transfers out of the source binding, which is **consumed**.
   Any later use of it is a use-after-move error.

Binding a borrow never consumes it. Only owned values move.

### What counts as escape

Escape is the single trigger for a move. An owned value moves when it flows into:

- a longer-lived binding, such as a module-level or outer-scope one;
- a field or element of an object that outlives the source;
- a `return`, since the value outlives the call frame;
- an argument whose parameter the callee lets escape;
- a returned closure, capturing the value.

The escaping-argument case is the one that depends on the callee's body rather
than on its signature. `store` below writes its parameter into module-level
state, so the value has to outlive the call, and passing to it moves:

```esc
var sink: {x: number} = {x: 0}

fn store(p: {x: number}) { sink = p }

fn go() {
    val p = {x: 1}
    store(p)
    val n = p.x     // ERROR: use of moved value 'p'
}
```

A callee that only reads its parameter lets nothing escape, so its parameter is
a borrow. The call writes the borrow and leaves the source usable:

```esc
fn read(p) { return p.x }   // read: fn <T0, 'a>(p: &'a {x: T0}) -> &'a T0

fn go() {
    val p = {x: 1}
    val n = read(&p)
    val m = p.x     // p is still usable
}
```

Some destinations outlive the call but leave the ownership of what they hold
open. One is a parameter of a method called on a module-level binding whose type
is still being inferred, such as `set` on a `Map()` written with no type
arguments. An unannotated parameter passed whole to such a destination escapes,
and the body decides how:

- A parameter the body never writes is a `'static` borrow. The caller writes the
  borrow and can keep reading the value. A value-type argument such as a string
  copies and needs nothing written.
- A `mut` parameter, which the body may write, is owned. The call moves the
  argument.

```esc
import "std:map"

val mut seen = map.Map()

fn remember(value) { seen.set("last", value) }
// remember: fn <T0>(value: &'static T0) -> undefined

fn go() -> number {
    val opts = {retries: 3}
    remember(&opts)
    return opts.retries     // opts is still readable
}
```

Where the destination's type is owned, as with
`val mut seen: Map<string, {retries: number}> = Map()`, the parameter is owned
and the call moves the argument. A written parameter type overrides the
inference either way.

A value does **not** escape when it flows into a strictly shorter-lived
destination: a non-escaping argument or a local reborrow. Those are borrows, and
the source is retained.

Binding is the exception to that shape. A `val` or `var` binding of an owned
value moves it whatever its scope, because the new binding takes ownership rather
than borrowing for a while:

```esc
val p = {x: 0}
if true { val q = p }       // moves p, even though q dies first
p.x                         // ERROR: use of moved value 'p'
```

Annotate the destination `&` to borrow instead.

The escape verdict is read off the lifetime constraints rather than recomputed. A
value escapes exactly when its lifetime is forced to outlive its binding's scope.

### Use-after-move

```esc
val p = {x: 0}              // p owns a fresh value
storeGlobally(p)            // p escapes into global state — moved, p consumed
print(p.x)                  // ERROR: use of moved value 'p'
```

"Use" means reading, mutating through, calling a method on, moving again, or
borrowing. A move also requires the source to have no live borrow at the move
point, since the move would consume storage the borrow still points into.

The check runs as a post-pass over the control-flow graph, so a move on one
branch consumes the binding only on paths where it happens, and a move on a back
edge is still caught at a use above it.

### Affine, not linear

A value may be consumed **at most** once. A binding that is never moved is simply
dropped at the end of its scope. There is no obligation to move or explicitly
destroy anything, and no use-before-anything requirement. JavaScript is garbage
collected, so drops need no generated code.

## Flow sites

| Site | Outcome |
|---|---|
| `val` / `var` binding | Copy a value type, duplicate a borrow, move an owned value |
| Reassignment | Same decision as a binding; the old value is dropped |
| Field or element store | Move when the container outlives the source, borrowed containers included |
| `return` | Move, unless the value is a value type or an already-outliving borrow |
| Function argument | Borrow for a `&` parameter, written `&`/`&mut` at the call; move for a bare owned one |
| Closure capture | Move into a returned closure, borrow into any other; see [Closure captures](#closure-captures) |
| Destructuring | Per part, following the same rules |
| `match` arm bindings | Per part, consistent with destructuring |

Whether the container is owned or borrowed does not change the field-store row.
What matters is how long the container's storage lives, and a `&mut` container
borrows from something that already outlives the value being stored:

```esc
fn put(c: &mut {slot: {x: number}}, v: {x: number}) { c.slot = v }

fn go() {
    val mut c = {slot: {x: 0}}
    val v = {x: 1}
    put(&mut c, v)
    val n = v.x     // ERROR: use of moved value 'v'
}
```

An owned value's mutability belongs to the binding and defaults to immutable, so
moving into a plain `val` freezes it and `val mut` keeps it mutable. A borrow's
mutability belongs to its `&`/`&mut` type and is inherited on copy. It can be
narrowed by annotation but never widened, since a view cannot grant itself access
the owner withheld:

```esc
val mut p = {x: 0}

val q = &mut p
val r: &{x: number} = q        // OK — narrowing a mutable view to a read-only one

val s = &p
val t: &mut {x: number} = s    // ERROR: cannot constrain immutable object <: mutable object
```

### Closure captures

A closure reads or writes what it captures only while its body runs. Where the
closure goes decides how its captures are checked:

- A closure that stays in the body borrows its captures. Each call of it, and
  each call it is passed to, borrows them for that statement, mutably for a
  capture it writes. A write to a captured value between two calls is fine.
- A returned closure moves the owned values it captures, since nothing in the
  frame can reach them after the return.
- A closure stored into a caller-owned object, such as a field of a `&mut`
  parameter, borrows its captures. The caller can only call it after the
  function returns. The paths it hands the caller are checked like any stored
  borrow, so a second path out that disagrees with it is reported.
- A closure stored into module-level state, or into any slot written
  `'static fn` such as a parameter, a field, or a binding, is kept for the whole
  program. The slot keeps the closure's borrows of the locals it captures for
  the rest of the program too. Escalier compiles to JavaScript, so a local the
  closure borrows lives as long as the closure does.

The slot keeps a borrow of each place the closure names, such as `p.x`, and a
borrow of the whole local when the closure uses the local itself, as in
`see(&p)`. A place the closure only reads is borrowed immutably, and one it
writes or assigns to is borrowed mutably. A kept borrow is live at every later
point, like a `'static` borrow, so each later use in the body is checked
against it by the borrow rules:

- Beside a kept immutable borrow, a read or `&` borrow of an overlapping place
  is fine. A write, `&mut` borrow, or move of it is reported.
- Beside a kept mutable borrow, a read, write, or `&mut` borrow of an
  overlapping place is fine. An `&` borrow or a move of it is reported.
- A place that overlaps no kept borrow is unaffected. After a closure that
  reads only `p.y`, a write of `p.x` is fine.

```esc
var sink: fn () -> undefined = fn () {}
declare fn readIt(a: &{x: number}) -> undefined
declare fn log(n: number) -> undefined

fn reads() {
    val mut p = {x: 1}
    sink = fn () { log(p.x) }
    readIt(&p)    // fine, since both borrows of p are immutable
    p.x = 2       // ERROR: cannot assign to 'p.x' while it is borrowed as immutable by 'sink'
}

fn writes() {
    val mut p = {x: 1}
    sink = fn () { p.x = 2 }
    p.x = 3       // fine, since the owner may write beside a mutable borrow
    // ERROR: cannot borrow 'p' as immutable while 'p.x' is borrowed as mutable by 'sink'
    readIt(&p)
}
```

The slot keeps the closure's borrows when every local the closure borrows is a
`val` or a `var` of the body the closure is written in. A parameter belongs to
the caller, and a local holding a borrow from outside the body holds what the
body cannot keep for the rest of the program. A closure over either is rejected
at the store as a closure that borrows what the slot cannot keep.

A kept borrow is checked against the borrows live at the store as well. A
closure that writes `p`, stored while a `&p` that is used later is live, is
reported at the store.

#### Function lifetimes

A function type may hold borrows. Its lifetime bounds them and is written ahead
of `fn`, as in `'a fn () -> undefined` or `'static fn () -> undefined`. A
function is still a value: it is copied into a slot, and passing one needs no
written `&`. A function type takes no `&` at all, so `&fn () -> undefined` is
reported as a borrow of a type that cannot be borrowed.

A closure's lifetime comes from what it captures. A closure that captures
nothing, or only reads value types from `val` bindings, which it copies, holds
no borrow and fits any `fn` slot. So does a module-level function. A closure
that captures an object local, or reads or writes a captured `var`, borrows it,
and its lifetime is how long that local lives.

A `fn` written with no lifetime takes one by where it is written, the way an
elided `&` does:

- In a parameter, the lifetime is fresh and ends with the call. The body may
  call the function during the call but not keep it past the call.
- In a return type, the lifetime is fresh when the signature has an input
  lifetime, and the body's returns bound it, so a returned parameter ties the
  result to the argument. A signature with no input lifetime has nothing to
  borrow from, so its elided return type is `'static`.
- In a module-level binding's annotation or a class field, the lifetime is
  `'static`, and the slot holds only functions that borrow nothing. A field or an
  element type inside one of those is `'static` too.
- In an interface or a type alias, the lifetime is the declaration's own. See
  [Interface and type alias lifetimes](#interface-and-type-alias-lifetimes).
- In an annotation inside a body, the lifetime is fresh, as an elided `&` is.

A borrow a callback's parameter writes with no lifetime may have any lifetime,
so the callback cannot keep it past its own call. To let the callback return
its argument, name a lifetime of the enclosing function in it:

```esc
declare fn read<T, U>(b: &T, f: fn (x: &T) -> U) -> U
declare fn lend<'a, T, U>(b: &'a T, f: fn (x: &'a T) -> U) -> U

fn demo(p: &{n: number}) {
    read(p, fn (x) { return x.n })      // fine, since the number is copied
    read(p, fn (x) { return x })        // error: U cannot be a borrow of x
    lend(p, fn (x) { return x })        // fine, and the result borrows from p
}
```

```esc
import "std:console"

declare fn run(cb: fn () -> undefined) -> undefined
var sink: fn () -> undefined = fn () {}

fn setup() {
    val msg = "hello"
    sink = fn () { console.log(msg) }   // fine, since the closure copies msg
    val cfg = {msg: "hello"}
    val show = fn () { console.log(cfg.msg) }
    run(show)                           // fine, since run only calls show during the call
    sink = show                         // fine, since sink keeps show's borrow of cfg
    console.log(cfg.msg)                // fine, since show only reads cfg
}

fn record(p: {x: number}) {
    // ERROR: this closure borrows `p`, but `sink` keeps it for 'static; pass a
    // function that borrows nothing
    sink = fn () { console.log(p.x) }
}
```

A returned closure takes the locals it captures, so it holds no borrow once it
is returned. `fn mk() { val o = {x: 1}; return fn () { return o.x } }` returns a
`fn () -> 1` that fits a `'static` slot.

Callback parameters of a `.d.ts` declaration convert to `fn` with no lifetime,
since the declaration cannot say whether the callee keeps the callback. So
`forEach(callbackfn: (value: T) => void)` reads as
`forEach(callbackfn: fn (value: T) -> unknown)`, and a closure over locals
passes to it.

A slot written `'static fn` is the same as a module-level `fn` slot written
with no lifetime. It holds only a function that borrows nothing shorter than
the program, so a closure passed to it keeps its borrows of the locals it
captures for the rest of the program:

```esc
declare fn onClick(handler: 'static fn () -> undefined) -> undefined
declare fn forEachItem(f: fn () -> undefined) -> undefined
declare fn render(view: &{n: number}) -> undefined

fn setup() {
    val mut count = {n: 0}
    forEachItem(fn () { count.n = count.n + 1 })
    render(&count)    // fine, since forEachItem is done with its closure
    onClick(fn () { count.n = count.n + 1 })
    // ERROR: cannot borrow 'count' as immutable while 'count.n' is borrowed as
    // mutable by the 'handler' that 'onClick' retains
    render(&count)
}
```

Moving the last `render(&count)` into the handler makes `setup` check, since
nothing in `setup` uses `count` after `onClick` keeps the handler. A handler
that only reads `count` checks beside the last `render(&count)` too, and so does
a `render` that takes `&mut` instead. `move fn`
([#2585](https://github.com/escalier-lang/escalier/issues/2585)) will spell that
ownership out at the closure.

A closure passed to a `'a fn` parameter whose `'a` is not `'static` stays
reachable while a binding that shares `'a` is live. That binding is an argument
or receiver whose parameter type mentions `'a`, or the binding the call's result
initializes when the return type mentions `'a`. While one of them is live, each
call may run the closure:

```esc
class Button<'a> {
    onClick: 'a fn () -> undefined,
    click(&self) -> undefined { self.onClick() },
}

fn setup() {
    val mut count = {n: 0}
    val b = Button(fn () { count.n = count.n + 1 })
    render(&count)    // ERROR: this call may run the 'onClick' that 'Button' retains, which writes 'count' while it is borrowed as immutable
    b.click()
}
```

Moving `b.click()` above `render(&count)` makes `setup` check, since `b` is no
longer live at the render.

A method, a getter or a setter in an object type has a lifetime too, written
ahead of it as in `{'a m(&self) -> number}` or `{'a get v(&self) -> number}`.
Written without one, it takes the lifetime a `fn` takes in the same place. A
property holding a closure that borrows fills such a method for as long as the
borrow lives:

```esc
declare fn take(t: &{m(&self) -> number}) -> number

fn f(p: &{x: number}) -> number {
    return take(&{m: fn () { return p.x }})
}
```

A function's lifetime is checked like a borrow's lifetime. A function flows into
a `'a fn` slot only when its borrows live at least as long as `'a`. A parameter
written `fn` with no lifetime is kept for the call alone, so its body cannot pass
it on to a `'static` slot, store it where it outlives the call, or read it in an
`async` or generator body:

```esc
declare fn onClick(handler: 'static fn () -> undefined) -> undefined

fn f(g: fn () -> undefined) {
    // ERROR: 'g' may borrow values that live only during the call, but it is
    // stored where it lives for the whole program; write
    // `g: 'static fn () -> undefined` to keep it
    onClick(g)
}
```

Writing `g: 'static fn () -> undefined` lets `f` keep it. Returning `g`, or a
closure that calls it, ties its lifetime to the result, so `f` reads as
`fn <'a>(g: 'a fn () -> undefined) -> 'a fn () -> undefined`. Two parameters
that share a lifetime name it, as in
`fn runWith<'a>(f: 'a fn (x: number) -> number, p: &'a {x: number})`.

A lifetime a function names is in scope in the closures written in its body. In
`fn outer<'a>(p: &mut {cb: 'a fn () -> undefined})`, the closure
`fn (g: 'a fn () -> undefined) { p.cb = g }` checks, and the same closure with
`g: fn () -> undefined` suggests `` write `g: 'a fn () -> undefined` to keep it ``.
A closure that declares its own `<'a>` hides the enclosing `'a`.

#### Interface and type alias lifetimes

An interface or a type alias whose values can hold a borrow has a lifetime that
bounds every borrow such a value holds. The declaration can name it, or leave it
out:

```esc
interface Counter { count(&self) -> number }
interface Named<'a> { 'a count(&self) -> number }   // the same type, with the lifetime named
interface Point { x: number }                       // no lifetime, since it holds no borrow
```

A method, a getter, a setter, a function type or a `&` that the body writes with
no lifetime takes the declaration's. When the declaration names several
lifetimes, one written with none is `'static`, since nothing says which one
bounds it.

A reference may write the lifetime, as `Counter<'a>` or `Counter<'static>`. Left
out, it is filled in the way a function type's is:

```esc
declare fn read(c: &Counter) -> number              // lasts for the call
declare fn watch(p: &{x: number}) -> Counter        // holds the borrow of p
declare var current: Counter                        // Counter<'static>

fn keep(c: Counter<'static>) { current = c }        // a parameter that outlives the call
```

An interface or a type alias from the standard library or a `.d.ts` file has no
lifetime of its own. Its methods, accessors and function types are `'static`.

## Partial moves

Moving one field out of an owned object consumes that field's slot, not the whole
object.

```esc
val pair = {a: makeWidget(), b: makeWidget()}
storeGlobally(pair.a)      // moves pair.a out
print(pair.b.id)           // OK: pair.b is untouched
print(pair.a.id)           // ERROR: use of moved value 'pair.a'
```

Moves and borrows are tracked at the same path granularity, so `&obj.f` locks
only that path and a disjoint sibling `obj.g` stays independently usable. A path
the checker cannot prove disjoint, such as `arr[i]` versus `arr[j]`, falls back to
a container-level borrow.

## Borrow phases

A mutable owned value may be borrowed many times. Its borrows fall into two
phases that never overlap:

- multiple immutable borrows may be live at once, **or**
- multiple mutable borrows may be live at once,

but an immutable borrow's lifetime and a mutable borrow's lifetime for the same
value may never overlap. The owner's own write path counts as a mutable path.

Aliasing within one kind is free:

```esc
val mut a = {x: 1}
val b = &mut a       // mutable borrow
val c = &mut a       // a second one — allowed
b.x = 2
c.x = 3
```

Multiple simultaneous mutable borrows are safe because Escalier compiles to
single-threaded JavaScript. There is no data race to exclude, and the invariant
forbids only mixing the two kinds, not aliasing within one kind.

Mixing them is decided by *overlap*, not by which borrows exist. Running the
mutable phase to completion before the immutable one begins is fine:

```esc
fn sequential() {
    val mut p = {x: 0}
    val a = &mut p
    a.x = 1          // the mutable phase ends here
    val b = &p
    val n = b.x      // OK — the immutable phase starts after it
}
```

Interleaving them is not. Here `b` is read after a write through `a`, so an
immutable view observes a mutation:

```esc
fn overlapping() {
    val mut p = {x: 0}
    val b = &p
    val a = &mut p
    a.x = 1
    val n = b.x      // should be rejected — b is live across the write
}
```

`overlapping` above is accepted as written; exclusivity between two `&` borrows
of one value is specified but not yet enforced. See
[#794](https://github.com/escalier-lang/escalier/issues/794) and
[Mutability](08_mutability.md).

## Freezing and thawing

Freezing means moving a value into an immutable binding; thawing means moving it
into a `val mut` binding. Because `mut` is deep and uniform, both reach the whole
structure the value owns.

```esc
val mut g = build()
g.peers[0].value = 20     // OK — mutable to the leaves

val frozen = g            // freeze: consumes g, deeply immutable
// frozen.peers[0].value = 5   // ERROR

val mut thawed = frozen   // thaw: consumes frozen, mutable again
thawed.peers[0].value = 7
```

Neither transition costs anything at runtime. The value is unchanged, and only the
mutability of the binding that owns it changes. Soundness comes from the move: the freeze requires
every mutable path to be dead, and the thaw requires no live immutable observer.

The "only binding" requirement is load-bearing, and the checker enforces it by
tracking aliases across the freeze:

```esc
val mut g = build()
val first = g.peers[0]    // first: &mut Node — a live mutable path into the component
val frozen = g            // ERROR: a mutable path into the component is still live
first.value = 5           // the later use that keeps `first` live across the freeze
```

Thawing is not a faithful inverse for a value that mixes mutable and immutable
edges. The freeze makes every internal edge `&` and the thaw makes every internal
edge `&mut`, so an edge originally authored `&` comes back `&mut`. That is sound,
since the consuming move leaves the thawed binding the sole owner, but wider than
the author wrote.

## Lifetimes

A borrow's lifetime is inferred. It appears in a rendered type only when it is
**load-bearing** — when it connects an input to an output, or escapes to
`'static`.

```esc
fn f(p: &mut {x: number}) -> &{x: number} {
    val q: &{x: number} = p
    return q
}
// inferred: fn <'a>(p: &'a mut {x: number}) -> &'a {x: number}
```

A lifetime that connects nothing is dropped, leaving the bare `&{x: number}`. The
`&` marker itself is never hidden, so owned and borrowed are always
distinguishable in a displayed type.

Lifetimes may be named and bounded explicitly, which is what a body-less
declaration needs:

```esc
declare fn id<'a>(p: &'a {x: number}) -> &'a {x: number}
declare fn f<'a, 'b: 'a>(p: &'a {x: number}, q: &'b {x: number}) -> &'a {x: number}
```

`'a: 'b` reads "`'a` outlives `'b`". A declared lifetime that connects nothing is
elided from the rendered signature, and `'a: 'static` renders as `'static`
directly.

`'static` is the lifetime of a value that escapes into permanent storage. A
borrow forced to `'static` may never be the target of a mutability transition,
since an outside reference to it survives indefinitely.

### Displayed types are writable types

The governing rule for how any of this is rendered:

> A type annotation should match the inferred type. The displayed signature is
> always a valid annotation, and writing it back produces the same type.

The compiler fills in a type the program did not write only at an explicit hole,
such as the `_` in `fn () -> _ throws _`.

## How this compares to Rust

Escalier's ownership model is Rust's, with the aliasing rule relaxed and the
memory-safety motivation removed.

**What is the same**

- Values are owned by one binding, and ownership transfers on a move.
- A move consumes the source, and use after move is a compile-time error.
- Borrows are written `&` and `&mut`, with lifetimes inferred and elided where
  they connect nothing.
- Lifetimes are named `'a` and bounded `'a: 'b`, with `'static` for values that
  escape permanently.
- Ownership is affine: a value may be consumed at most once, with no obligation
  to consume it.
- Moves and borrows are tracked per path, so a field can be moved or borrowed
  while a disjoint sibling stays usable.
- An immutable borrow and a mutable one may never be live at the same time.

**What is different**

| | Escalier | Rust |
|---|---|---|
| Motivation | Preserving the immutability guarantee | Memory safety and data-race freedom |
| Multiple `&mut` | Allowed simultaneously | Forbidden; `&mut` is exclusive |
| Drops | None; the runtime is garbage collected | `Drop` runs at scope end |
| `Copy` trait | No such bound; primitives, functions, and promises are value types | `Copy`/`Clone` bounds on type parameters |
| Lifetimes as a kind | Ordinary types, so a type parameter can be instantiated at a borrow | A separate kind that must be threaded explicitly |
| Call-site borrows | `&` / `&mut` on the argument, none on a method receiver | The same |
| Mutability depth | Deep and uniform through owned structure | Per-reference, and interior mutability via `Cell`/`RefCell` |
| Freeze and thaw | A move into a `val` or `val mut` binding | No equivalent |
| Concurrency | Out of scope; the target is single-threaded | `Send`/`Sync` built on exclusive borrowing |

The multiple-`&mut` relaxation is the substantive one. Rust needs `&mut` to be
unique because two mutable references can race and because a live `&` must not
see a write through an aliased `&mut` in a compiled, unmanaged setting. Escalier
targets single-threaded JavaScript with a garbage collector, so neither concern
applies. What remains is the immutability guarantee, and that only requires the
two *kinds* of borrow never to overlap — not that mutable borrows be unique. So
`&mut`-to-`&mut` aliasing is legal, and it never consumes the source.

The lifetime-as-an-ordinary-type choice follows from the same simplification.
`&'a T` is a type like any other, so instantiating `fn id<T>(x: T) -> T` at a
borrow yields `fn (&'a U) -> &'a U` with no separate lifetime parameter to
thread. Explicit lifetime variables are needed only to relate two borrows that
elision cannot disambiguate.

There is deliberately no `Copy` bound. Generic code treats a type parameter as
non-duplicable, the conservative affine assumption, so a body may use a `T` value
at most once. A function that needs to reuse its argument takes it by `&T` and
reads through the borrow:

```esc
fn dup<T>(x: &T) -> [&T, &T] { return [x, x] }
```

Copying a reference is not a move, and the result is two immutable borrows of one
value, which the borrow-phase rule permits. A function that genuinely duplicates
an *owned* generic value is not expressible; it must be written against a
concrete value type or take a borrow.

A field typed `T` read through a borrow is a borrow of the field, so it cannot
fill an owned `T`. The caller would otherwise own a value that an object it only
borrowed still holds:

```esc
class Box<T> {
    value: T,
    take(&self) -> T { return self.value }     // error: cannot use borrowed &T as owned T
    read(&self) -> &T { return self.value }    // lends the field
    unwrap(self) -> T { return self.value }    // consumes the box
}
```

A bound whose every value copies, such as `T: ValueType` or `T: &{x: number}`,
lets `take` return `T`. An element read by index is not checked this way yet
([#2937](https://github.com/escalier-lang/escalier/issues/2937)).

## What ownership does not cover

Out of scope by design:

- **Concurrency and data races.** Excluding them would require Rust-style
  exclusive borrowing, which Escalier deliberately gives up.

Specified above but not yet enforced:

- **Borrows of a local passed to a `'static` parameter**
  ([#2584](https://github.com/escalier-lang/escalier/issues/2584)). A `&local`
  argument to a `&'static` parameter is accepted, though nothing checks the
  local's later uses. A closure that borrows a local and fills a `'static fn`
  slot keeps its borrow of the local for the rest of the program, which covers
  the closure half of the issue.
- **Call-only parameters reached indirectly.** A parameter whose function type
  is written with no lifetime is checked only when the type is the parameter's
  whole annotation. A function type inside one, such as the `cb` field of
  `o: {cb: fn () -> undefined}` or a member of a union, gets a lifetime that ends
  with the call, but the body may keep it past the call unreported. So may a
  parameter bound by a destructuring pattern.
- **Closures over a borrowed parameter**
  ([#2565](https://github.com/escalier-lang/escalier/issues/2565)). A closure
  that captures `p: &'p T` borrows it, but its lifetime is not tied to `'p`, so
  a returned one does not keep `p` borrowed.
- **Function slots inferred from a closure that borrows nothing.** An
  unannotated `var`, or an object literal's field, that starts with such a
  closure takes its type, which holds no borrow. Assigning a closure that
  borrows to it later is rejected until the slot is annotated with a function
  type.
- **Callbacks inside a `.d.ts` interface.** A callback property or a method of
  an interface converts to one with no lifetime, which is `'static` there. A
  closure that borrows a local is rejected there even when the callee only
  calls it during the call.
- **Retained closures reached indirectly.** A closure is found in a parameter
  type only when the type is written out. One behind a type alias, such as
  `Cb<'static>` for `type Cb<'a> = 'a fn () -> undefined`, is not. A result
  that keeps a closure is tracked only when it initializes or is assigned to a
  binding whole, so a result placed in an array or destructured is not. A
  binding whose lifetime is related to the retention lifetime by a declared
  bound, rather than equal to it, is not read as holding the closure.
- **Element stores**
  ([#1268](https://github.com/escalier-lang/escalier/issues/1268)). `t[i] = x`
  is rejected as unsupported rather than treated as an escape.
- **Reassignment clearing a move**
  ([#1269](https://github.com/escalier-lang/escalier/issues/1269)). Reassigning
  a `var` after it was moved gives it a fresh value, but the analysis still
  reads the binding as moved, so a use after re-initialization is reported
  spuriously.

The other escape sites — a longer-lived binding, a field store, a `return`, and a
consuming argument — do consume their source.
