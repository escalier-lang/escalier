package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// An accessor written with no lifetime takes the lifetime of the declaration around it.
func TestInferAnAccessorsLifetime(t *testing.T) {
	tests := map[string]struct {
		src  string
		want string
	}{
		"AGetter": {
			src:  "interface I { get v(&self) -> number }",
			want: "{'a get v() -> number, ...}",
		},
		"ASetter": {
			src:  "interface I { set v(&mut self, v: number) }",
			want: "{'a set v(v: number), ...}",
		},
		"AWrittenLifetime": {
			src:  "interface I<'a, 'b> { 'a get v(&self) -> number, 'b set v(&mut self, v: number) }",
			want: "{'a get v() -> number, 'b set v(v: number), ...}",
		},
		"SeveralDeclaredLifetimes": {
			src:  "interface I<'a, 'b> { get v(&self) -> number, p: &'a {x: number}, q: &'b {x: number} }",
			want: "{get v() -> number, p: &'a {x: number}, q: &'b {x: number}, ...}",
		},
		"ATypeAlias": {
			src:  "type I = {get v(&self) -> number}",
			want: "{'a get v() -> number}",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, types, errs := inferSource(t, tt.src)
			require.Empty(t, messagesWithSpan(t, errs))
			require.Equal(t, tt.want, types["I"])
		})
	}
}

// A class instance keeps the borrow its accessor goes through when it is typed as an interface.
func TestAnAccessorKeepsTheInstancesBorrow(t *testing.T) {
	tests := map[string]struct {
		src  string
		want []string
	}{
		"AGetterInAStaticSlot": {
			src: `
				interface I { get v(&self) -> number }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> number { return self.p.x },
				}
				declare var sink: I
				fn f(p: &{x: number}) -> undefined { sink = H(p) }
			`,
			want: []string{"9:13-9:25: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"ASetterInAStaticSlot": {
			src: `
				interface I { set v(&mut self, v: number) }
				class H<'a> {
					p: &'a mut {x: number},
					constructor(&mut self, p: &'a mut {x: number}) { self.p = p },
					set v(&mut self, v: number) { self.p.x = v },
				}
				declare var sink: I
				fn f(p: &mut {x: number}) -> undefined { sink = H(p) }
			`,
			want: []string{"9:13-9:29: the body keeps 'p' for the whole program, but the signature does not write its lifetime; write `'static` on its borrow"},
		},
		"AStaticBorrowInAStaticSlot": {
			src: `
				interface I { get v(&self) -> number }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> number { return self.p.x },
				}
				declare var sink: I
				fn f(p: &'static {x: number}) -> undefined { sink = H(p) }
			`,
		},
		"AParameterKept": {
			src: `
				interface I { get v(&self) -> number }
				declare var sink: I
				fn f(i: I) -> undefined { sink = i }
			`,
			want: []string{
				"4:38-4:39: `i` may hold borrows that do not live for 'static, but `sink` keeps it for 'static; pass a function that borrows nothing",
				"4:13-4:14: the body keeps 'i' for the whole program, but the signature does not write its lifetime; write `I<'static>`",
			},
		},
		"AWriteWhileTheInterfaceIsInUse": {
			src: `
				interface I { get v(&self) -> number }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> number { return self.p.x },
				}
				fn f() -> number {
					val mut o = {x: 1}
					val i: I = H(&o)
					o.x = 2
					return i.v
				}
			`,
			want: []string{"11:6-11:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AWriteWhileACallsResultIsInUse": {
			src: `
				interface I { get v(&self) -> number }
				declare fn mk(p: &{x: number}) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val i = mk(&o)
					o.x = 2
					return i.v
				}
			`,
			want: []string{"7:6-7:9: cannot assign to 'o.x' while it is borrowed as immutable"},
		},
		"AnArgumentForTheCall": {
			src: `
				interface I { get v(&self) -> number }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> number { return self.p.x },
				}
				declare fn show(i: &I) -> undefined
				fn f(p: &{x: number}) -> undefined { show(&H(p)) }
			`,
		},
		"AReturnedInterface": {
			src: `
				interface I { get v(&self) -> number }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> number { return self.p.x },
				}
				fn f(p: &{x: number}) -> I { return H(p) }
			`,
		},
		"AGetterThatReturnsAClassHoldingTheBorrow": {
			src: `
				class Box<T> { v: T, constructor(&mut self, v: T) { self.v = v } }
				interface I<T> { 'static get box(&self) -> Box<T> }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get box(&self) -> Box<&'a {x: number}> { return Box(self.p) },
				}
				fn f<'a>(p: &'a {x: number}) -> I<&'a {x: number}> { return H(p) }
			`,
		},
		"AGetterThatExposesTheBorrow": {
			src: `
				interface I<'a> { 'static get v(&self) -> &'a {x: number} }
				class H<'a> {
					p: &'a {x: number},
					constructor(&mut self, p: &'a {x: number}) { self.p = p },
					get v(&self) -> &'a {x: number} { return self.p },
				}
				fn f<'a>(p: &'a {x: number}) -> I<'a> { return H(p) }
			`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, tt.src)
			require.Equal(t, tt.want, messagesWithSpan(t, errs))
		})
	}
}

// Two accessors that differ only in lifetime are different members, so neither a meet nor a join
// replaces the pair with one of them.
func TestAccessorsWithDifferentLifetimesStayApart(t *testing.T) {
	a, b := &soltype.LifetimeVar{ID: 1}, &soltype.LifetimeVar{ID: 2}
	getter := func(lt soltype.Lifetime, value soltype.Type) soltype.Type {
		return exactObj(&soltype.GetterElem{Name: "v", Type: value, Lt: lt})
	}
	setter := func(lt soltype.Lifetime, value soltype.Type) soltype.Type {
		return exactObj(&soltype.SetterElem{Name: "v", Param: &soltype.FuncParam{Type: value}, Lt: lt})
	}
	for name, accessor := range map[string]func(soltype.Lifetime, soltype.Type) soltype.Type{
		"Getter": getter, "Setter": setter,
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, equalType(accessor(a, num()), accessor(a, num())))
			require.Equal(t, 0, compareType(accessor(a, num()), accessor(a, num())))
			require.False(t, equalType(accessor(a, num()), accessor(b, num())))
			require.NotEqual(t, 0, compareType(accessor(a, num()), accessor(b, num())))

			c := &Context{}
			require.IsType(t, &soltype.IntersectionType{}, c.meetTypes(accessor(a, num()), accessor(b, str())))
			require.IsType(t, &soltype.UnionType{}, c.joinTypes(accessor(a, num()), accessor(b, str())))
			require.IsType(t, &soltype.ObjectType{}, c.meetTypes(accessor(a, num()), accessor(a, str())))
		})
	}
}

// An object type that spreads another one keeps the lifetimes of the accessors it writes.
func TestASpreadKeepsAnAccessorsLifetime(t *testing.T) {
	for name, accessor := range map[string]string{
		"Getter": "get v(&self) -> P[\"x\"]",
		"Setter": "set v(&mut self, v: P[\"x\"])",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, errs := inferSource(t, `
				type P = {x: number}
				type I = {...P, `+accessor+`}
				declare fn mk(p: &{x: number}) -> I
				fn f() -> number {
					val mut o = {x: 1}
					val i = mk(&o)
					o.x = 2
					return i.x
				}
			`)
			require.Equal(t, []string{"8:6-8:9: cannot assign to 'o.x' while it is borrowed as immutable"}, messagesWithSpan(t, errs))
		})
	}
}
