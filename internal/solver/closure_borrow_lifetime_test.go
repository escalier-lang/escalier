package solver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReturnedFuncHoldsCapturedBorrow covers the signature inferred for a function whose
// returned closure or method value holds a borrow. The result's lifetime is tied to each
// parameter whose borrow it holds, and to no other.
func TestReturnedFuncHoldsCapturedBorrow(t *testing.T) {
	const view = "class View { x: number, get(&self) -> number { return self.x }, set(&mut self) -> undefined { self.x = 2 } }\n"
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "closure over a borrowed parameter",
			src:  `fn f(p: &{x: number}) { return fn () { return p.x } }`,
			want: "fn <'a>(p: &'a {x: number}) -> 'a fn () -> number",
		},
		{
			name: "closure over a borrowed parameter with a written return type",
			src:  `fn f(p: &{x: number}) -> fn () -> number { return fn () { return p.x } }`,
			want: "fn <'a>(p: &'a {x: number}) -> 'a fn () -> number",
		},
		{
			name: "closure that writes a borrowed parameter",
			src:  `fn f(p: &mut {x: number}) { return fn () { p.x = 2 } }`,
			want: "fn <'a>(p: &'a mut {x: number}) -> 'a fn () -> undefined",
		},
		{
			name: "closure returned through a local",
			src: `fn f(p: &{x: number}) {
    val g = fn () { return p.x }
    return g
}`,
			want: "fn <'a>(p: &'a {x: number}) -> 'a fn () -> number",
		},
		{
			name: "closure in a returned object",
			src:  `fn f(p: &{x: number}) { return {cb: fn () { return p.x }} }`,
			want: "fn <'a>(p: &'a {x: number}) -> {cb: 'a fn () -> number}",
		},
		{
			name: "closure over one of two borrowed parameters",
			src:  `fn f(p: &{x: number}, q: &{x: number}) { return fn () { return p.x } }`,
			want: "fn <'a>(p: &'a {x: number}, q: &{x: number}) -> 'a fn () -> number",
		},
		{
			name: "closure over a parameter holding a borrow",
			src:  `fn f(p: {r: &{x: number}}) { return fn () { return p.r.x } }`,
			want: "fn <'a>(p: {r: &'a {x: number}}) -> 'a fn () -> number",
		},
		{
			name: "closure over a number read from a borrowed parameter",
			src: `fn f(p: &{x: number}) {
    val x = p.x
    return fn () { return x }
}`,
			want: "fn (p: &{x: number}) -> fn () -> number",
		},
		{
			name: "method value of a borrowed parameter",
			src:  view + `fn f(v: &View) { return v.get }`,
			want: "fn <'a>(v: &'a View) -> 'a fn () -> number",
		},
		{
			name: "method value read with a bracket",
			src:  view + `fn f(v: &View) { return v["get"] }`,
			want: "fn <'a>(v: &'a View) -> 'a fn () -> number",
		},
		{
			name: "method value of a call's result",
			src: view + `declare fn same(v: &View) -> &View
fn f(v: &View) { return same(v).get }`,
			want: "fn <'a>(v: &'a View) -> 'a fn () -> number",
		},
		{
			name: "method value of a local",
			src: view + `fn f() {
    val v = View(1)
    return v.get
}`,
			want: "fn () -> fn () -> number",
		},
		{
			name: "overloaded method value of a borrowed parameter",
			src: `declare class C { on(&self, s: string) -> undefined, on(&self, s: number) -> undefined }
fn f(c: &C) { return c.on }`,
			want: "fn <'a>(c: &'a C) -> ('a fn (s: string) -> undefined) & ('a fn (s: number) -> undefined)",
		},
		{
			name: "function field of a borrowed parameter",
			src: `interface I { m: fn () -> number }
fn f(c: &I) { return c.m }`,
			want: "fn (c: &I) -> fn () -> number",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			require.Empty(t, errs)
			require.Equal(t, tt.want, values["f"])
		})
	}
}

// TestFuncHoldingBorrowAtUse covers uses of a local while a function value holds a borrow of
// it, and asserts the full message, with its span, of each error. Each callee has a written
// signature, except the closures and method values under test.
func TestFuncHoldingBorrowAtUse(t *testing.T) {
	const view = `class View { x: number, get(&self) -> number { return self.x }, set(&mut self) -> undefined { self.x = 2 }, take(self) -> number { return self.x } }
declare fn see(v: &View) -> undefined
`
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "local moved while a returned function borrows it",
			src: `declare fn mk<'a>(p: &'a {x: number}) -> 'a fn () -> number
fn go() {
    val o = {x: 1}
    val h = mk(&o)
    val o2 = o
    h()
}`,
			want: []string{"5:14-5:15: cannot move 'o' while it is borrowed"},
		},
		{
			name: "local moved after a returned function's last call",
			src: `declare fn mk<'a>(p: &'a {x: number}) -> 'a fn () -> number
fn go() {
    val o = {x: 1}
    val h = mk(&o)
    h()
    val o2 = o
}`,
		},
		{
			name: "local moved while a function in a returned object borrows it",
			src: `declare fn mk<'a>(p: &'a {x: number}) -> {cb: 'a fn () -> number}
fn go() {
    val o = {x: 1}
    val h = mk(&o)
    val o2 = o
    h.cb()
}`,
			want: []string{"5:14-5:15: cannot move 'o' while it is borrowed"},
		},
		{
			name: "returned function that borrows a local stored into a module-level slot",
			src: `var sink: fn () -> number = fn () { return 0 }
declare fn mk<'a>(p: &'a {x: number}) -> 'a fn () -> number
fn go() {
    val o = {x: 1}
    sink = mk(&o)
}`,
			want: []string{"5:12-5:18: this function may hold borrows that do not live for 'static, but `sink` keeps it for 'static; pass a function that borrows nothing"},
		},
		{
			name: "wrapped closure called after the local it writes moved",
			src: `declare fn f(g: fn () -> undefined) -> fn () -> undefined
fn caller() {
    val mut o = {v: 0}
    val h = f(fn () { o.v = 1 })
    val o2 = o
    h()
}`,
			want: []string{"6:5-6:8: this call may run the 'g' that 'f' retains, which writes 'o' after it was moved"},
		},
		{
			name: "wrapped closure whose wrapper has a body",
			src: `fn f(g: fn () -> undefined) -> fn () -> undefined { return fn () { g() } }
fn caller() {
    val mut o = {v: 0}
    val h = f(fn () { o.v = 1 })
    val o2 = o
    h()
}`,
			want: []string{"6:5-6:8: this call may run the 'g' that 'f' retains, which writes 'o' after it was moved"},
		},
		{
			name: "borrow stored into a module-level slot before the local is used again",
			src: `var sink: &{x: number} = &{x: 0}
declare fn id(p: &{x: number}) -> &{x: number}
fn go() {
    val mut o = {x: 1}
    sink = id(&o)
    o.x = 2
    val o2 = o
}`,
			want: []string{"6:5-6:8: cannot assign to 'o.x' while it is borrowed as immutable", "7:14-7:15: cannot move 'o' while it is borrowed"},
		},
		{
			name: "borrow stored into a module-level slot",
			src: `var sink: &{x: number} = &{x: 0}
declare fn id(p: &{x: number}) -> &{x: number}
fn go() {
    val o = {x: 1}
    sink = id(&o)
}`,
		},
		{
			name: "method value of a borrowed parameter stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go(v: &View) -> undefined { sink = v.get }`,
			want: []string{"4:39-4:44: this closure borrows `v`, but `sink` keeps it for 'static; pass a function that borrows nothing"},
		},
		{
			name: "closure over a borrowed parameter stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go(v: &View) -> undefined { sink = fn () { return v.get() } }`,
			want: []string{"4:39-4:63: this closure borrows `v`, but `sink` keeps it for 'static; pass a function that borrows nothing"},
		},
		{
			name: "closure bound to a name and stored into a module-level slot",
			src: `var sink: fn () -> number = fn () { return 0 }
fn go(p: &{x: number}) -> undefined {
    val f = fn () { return p.x }
    sink = f
}`,
			want: []string{"4:12-4:13: `f` borrows `p`, but `sink` keeps it for 'static; pass a function that borrows nothing"},
		},
		{
			name: "closure over a named lifetime stored into a module-level slot",
			src: `var sink: fn () -> number = fn () { return 0 }
fn go<'a>(p: &'a {x: number}) -> undefined { sink = fn () { return p.x } }`,
			want: []string{"2:53-2:73: this closure borrows `p`, but `sink` keeps it for 'static; pass a function that borrows nothing"},
		},
		{
			name: "borrowed parameter stored beside a closure over it",
			src: `var sink: &{x: number} = &{x: 0}
fn go(p: &{x: number}) -> number {
    val f = fn () { return p.x }
    sink = p
    return f()
}`,
			want: []string{"2:10-2:22: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		{
			name: "closure over an owned local stored into a module-level slot",
			src: `var sink: fn () -> number = fn () { return 0 }
fn go() {
    val o = {x: 1}
    sink = fn () { return o.x }
}`,
		},
		{
			name: "method value of a module-level binding stored into a module-level slot",
			src: view + `val v = View(1)
var sink: fn () -> number = fn () { return 0 }
fn go() { sink = v.get }`,
		},
		{
			name: "method value of a 'static borrow stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go(v: &'static View) -> undefined { sink = v.get }`,
		},
		{
			name: "closure over a 'static borrow stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go(v: &'static View) -> undefined { sink = fn () { return v.x } }`,
		},
		{
			name: "consuming method value of an owned parameter stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go(v: View) -> undefined { sink = v.take }`,
		},
		{
			name: "consuming method value of a local stored into a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go() {
    val v = View(1)
    sink = v.take
}`,
		},
		{
			name: "method value of a local kept by a module-level slot",
			src: view + `var sink: fn () -> number = fn () { return 0 }
fn go() {
    val v: View = View(1)
    sink = v.get
    val v2 = v
}`,
			want: []string{"7:14-7:15: cannot move 'v' while it is borrowed by 'sink'"},
		},
		{
			name: "writing method value kept by a static parameter",
			src: view + `declare fn keep(f: 'static fn () -> undefined) -> undefined
fn go() {
    val mut v = View(1)
    keep(v.set)
    see(&v)
}`,
			want: []string{"7:9-7:11: cannot borrow 'v' as immutable while it is borrowed as mutable by the 'f' that 'keep' retains"},
		},
		{
			name: "local moved while a method value borrows it",
			src: view + `fn go() {
    val v = View(1)
    val g = v.get
    val v2 = v
    g()
}`,
			want: []string{"6:14-6:15: cannot move 'v' while it is borrowed"},
		},
		{
			name: "local moved after a method value's last call",
			src: view + `fn go() {
    val v = View(1)
    val g = v.get
    g()
    val v2 = v
}`,
		},
		{
			name: "method value chosen on a branch",
			src: view + `declare fn one() -> number
fn go(b: boolean) {
    val v = View(1)
    val g = if b { v.get } else { one }
    val v2 = v
    g()
}`,
			want: []string{"7:14-7:15: cannot move 'v' while it is borrowed"},
		},
		{
			name: "method value assigned to a var",
			src: view + `fn go() {
    val v = View(1)
    var g: fn () -> number = fn () { return 0 }
    g = v.get
    val v2 = v
    g()
}`,
			want: []string{"7:14-7:15: cannot move 'v' while it is borrowed"},
		},
		{
			name: "method value of a field leaves its sibling movable",
			src: view + `fn go() {
    val o = {v: View(1), w: View(2)}
    val g = o.v.get
    val w = o.w
    g()
}`,
		},
		{
			name: "writing method value called while the local is borrowed",
			src: view + `fn go() {
    val mut v = View(1)
    val b = v.set
    val r = &v
    b()
    see(r)
}`,
			want: []string{"7:5-7:6: this call runs 'b', which writes 'v' while it is borrowed as immutable"},
		},
		{
			name: "method value passed to a parameter that only calls it",
			src: view + `declare fn run(f: fn () -> undefined) -> undefined
fn go() {
    val mut v = View(1)
    run(v.set)
    val v2 = v
}`,
		},
		{
			name: "writing method value called through a wrapper after the local moved",
			src: view + `declare fn f(g: fn () -> undefined) -> fn () -> undefined
fn go() {
    val mut v = View(1)
    val h = f(v.set)
    val v2 = v
    h()
}`,
			want: []string{"8:5-8:8: this call may run the 'g' that 'f' retains, which writes 'v' after it was moved"},
		},
		{
			name: "consuming method value",
			src: view + `fn go() {
    val v = View(1)
    val g = v.take
    val v2 = v
}`,
			want: []string{"6:14-6:15: use of moved value 'v'"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, errs := inferAgainstTreeWithSpans(t, tt.src)
			require.Equal(t, tt.want, errs)
		})
	}
}

// Two calls of a constructor in the component that infers it do not tie each instance to the
// other call's argument. The constructor's parameter has an unwritten lifetime that must outlive
// 'a, and each call takes its own copy.
func TestConstructorCallsInOneComponentStayApart(t *testing.T) {
	tests := []struct {
		name string
		sig  string
		want []string
	}{
		{
			name: "second argument with no written lifetime",
			sig:  "pick<'c>(a: &'c {n: number}, b: &{n: number}) -> Box<'c>",
		},
		{
			name: "second argument with an unrelated lifetime",
			sig:  "pick<'c, 'd>(a: &'c {n: number}, b: &'d {n: number}) -> Box<'c>",
		},
		{
			name: "first argument with an unrelated lifetime",
			sig:  "pick<'c, 'd>(a: &'c {n: number}, b: &'d {n: number}) -> Box<'d>",
			want: []string{"4:17-4:19: the body requires 'c to outlive 'd, but the signature does not declare it; add the bound 'c: 'd"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, errs := inferAgainstTreeWithSpans(t, `class Box<'a> {
    r: &'a {n: number},
    constructor(&mut self, r: &{n: number}) { self.r = r },
    static `+tt.sig+` {
        val x = Box(a)
        val y = Box(b)
        return x
    },
}`)
			require.Equal(t, tt.want, errs)
		})
	}
}
