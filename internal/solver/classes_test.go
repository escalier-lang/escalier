package solver

import (
	"testing"

	"github.com/escalier-lang/escalier/internal/soltype"
	"github.com/stretchr/testify/require"
)

// cls builds a non-generic class instance handle for the nominal constrain tests.
func cls(name string, final bool) *soltype.ClassType {
	return &soltype.ClassType{Name: name, Final: final}
}

// TestConstrainNominal exercises the C1 nominal constrain rule directly on the Context,
// registering ClassDefs by hand so it can cover cases source cannot yet produce — most
// importantly a `final` class, whose surface syntax the parser does not accept.
func TestConstrainNominal(t *testing.T) {
	// registerPoint seeds a two-field class `{x: number, y: number}` under name.
	registerPoint := func(c *Context, name string) {
		c.registerClass(name, &ClassDef{Body: exactObj(propElem("x", num()), propElem("y", num()))})
	}

	t.Run("same class succeeds", func(t *testing.T) {
		c := &Context{}
		registerPoint(c, "Point")
		require.Empty(t, Messages(c.Constrain(cls("Point", false), cls("Point", false))))
	})

	t.Run("different unrelated classes reject", func(t *testing.T) {
		c := &Context{}
		registerPoint(c, "Point")
		c.registerClass("Vec", &ClassDef{Body: exactObj(propElem("x", num()))})
		require.Equal(t,
			[]string{"cannot constrain Point <: Vec"},
			Messages(c.Constrain(cls("Point", false), cls("Vec", false))))
	})

	t.Run("subclass reaches superclass through the graph", func(t *testing.T) {
		c := &Context{}
		registerPoint(c, "A")
		c.registerClass("B", &ClassDef{
			Body:   exactObj(propElem("x", num()), propElem("y", num())),
			Supers: []*soltype.ClassType{cls("A", false)},
		})
		require.Empty(t, Messages(c.Constrain(cls("B", false), cls("A", false))))
		// The reverse never holds: a superclass instance is not one of its subclass.
		require.Equal(t,
			[]string{"cannot constrain A <: B"},
			Messages(c.Constrain(cls("A", false), cls("B", false))))
	})

	t.Run("transitive superclass across two edges", func(t *testing.T) {
		c := &Context{}
		c.registerClass("A", &ClassDef{Body: exactObj(propElem("x", num()))})
		c.registerClass("B", &ClassDef{Body: exactObj(propElem("x", num())), Supers: []*soltype.ClassType{cls("A", false)}})
		c.registerClass("C", &ClassDef{Body: exactObj(propElem("x", num())), Supers: []*soltype.ClassType{cls("B", false)}})
		require.Empty(t, Messages(c.Constrain(cls("C", false), cls("A", false))))
	})

	t.Run("class into inexact object projects the body", func(t *testing.T) {
		c := &Context{}
		registerPoint(c, "Point")
		require.Empty(t, Messages(c.Constrain(cls("Point", false), inexactObj(propElem("x", num())))))
	})

	t.Run("object into class rejects", func(t *testing.T) {
		c := &Context{}
		registerPoint(c, "Point")
		require.Equal(t,
			[]string{"cannot constrain object <: class Point"},
			Messages(c.Constrain(exactObj(propElem("x", num()), propElem("y", num())), cls("Point", false))))
	})
}

// TestConstrainNominalArgVariance covers the per-argument dispatch of the same-name
// rule. C1 treats every argument position as Invariant, so an argument must match in
// both directions; C2 replaces this with inferred variance.
func TestConstrainNominalArgVariance(t *testing.T) {
	newBox := func() *Context {
		c := &Context{}
		c.registerClass("Box", &ClassDef{
			TypeParams: []*soltype.TypeParam{{Name: "T", Var: &soltype.TypeVarType{ID: 100}}},
			Variance:   []Variance{Invariant},
			Body:       exactObj(propElem("value", &soltype.TypeVarType{ID: 100})),
		})
		return c
	}
	box := func(arg soltype.Type) *soltype.ClassType {
		return &soltype.ClassType{Name: "Box", TypeArgs: []soltype.Type{arg}}
	}

	t.Run("equal arguments succeed", func(t *testing.T) {
		c := newBox()
		require.Empty(t, Messages(c.Constrain(box(numLit(5)), box(numLit(5)))))
	})

	t.Run("invariant argument rejects a widening", func(t *testing.T) {
		c := newBox()
		// Box<5> <: Box<number> fails: the invariant position also demands number <: 5.
		require.Equal(t,
			[]string{"cannot constrain number <: 5"},
			Messages(c.Constrain(box(numLit(5)), box(num()))))
	})
}

// stubVarianceEnv settles the classes it maps by name and registers no alias.
type stubVarianceEnv map[string]*ClassDef

func (env stubVarianceEnv) settledClassDef(name string) (*ClassDef, bool) {
	def, ok := env[name]
	return def, ok
}

func (stubVarianceEnv) aliasBody(*soltype.AliasType) (soltype.Type, bool) {
	return nil, false
}

// TestInferBodyVariance covers C2's per-parameter variance measurement over a
// hand-built class body, so each occurrence shape is isolated: a field is an output
// position (covariant), a method value parameter is an input position (contravariant),
// both together are invariant, and a parameter used nowhere is bivariant. The method
// receiver `self` is excluded, so a method reading `self` does not drag its parameter to
// invariant.
//
// Each case asserts the measured vectors. want is the immutable view, wantOwned the view of an
// owned instance and wantMut the mutable view. wantOwned is left out where it equals want.
// The immutable and mutable views differ where a member an immutable reference cannot reach adds a
// position only the mutable view has: a non-`readonly` field's write, a setter, and a
// `mut self` method.
//
// The one other class settled is `Box<T>`, measured the way `class Box<T> { value: T }`
// measures: covariant immutably and invariant through `mut`.
func TestInferBodyVariance(t *testing.T) {
	settled := stubVarianceEnv{"Box": {
		Variance:      []Variance{Covariant},
		OwnedVariance: []Variance{Covariant},
		MutVariance:   []Variance{Invariant},
	}}
	// selfMethod builds a method whose receiver is the class instance at its own type
	// parameter, plus one value parameter and a return, so the walk sees a genuine `self`
	// it must exclude.
	selfMethod := func(name, cls string, tv *soltype.TypeVarType, param, ret soltype.Type) *soltype.MethodElem {
		self := &soltype.ClassType{Name: cls, TypeArgs: []soltype.Type{tv}}
		sig := &soltype.FuncType{
			SelfParam: &soltype.FuncParam{Pattern: &soltype.IdentPat{Name: "self"}, Type: self},
			Params:    []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: param}},
			Ret:       ret,
		}
		return &soltype.MethodElem{Name: name, Signatures: []*soltype.FuncType{sig}}
	}
	// boundedSelfMethod builds `name<U: tv>(&self, x: U) -> ret`, a method whose own binder
	// is bounded by the class's type parameter.
	boundedSelfMethod := func(name, cls string, tv *soltype.TypeVarType, ret soltype.Type) *soltype.MethodElem {
		u := &soltype.TypeVarType{ID: 2, UpperBounds: []soltype.Type{tv}}
		m := selfMethod(name, cls, tv, u, ret)
		m.Signatures[0].TypeParams = []*soltype.TypeParam{{Name: "U", Var: u, UpperBound: tv}}
		return m
	}
	// oneParam builds a single-type-parameter ClassDef so each case shares one var
	// pointer between the TypeParams entry and the body, matching how inferClassDecl
	// threads the same *TypeVarType through both.
	oneParam := func(build func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType)) *ClassDef {
		tv := &soltype.TypeVarType{ID: 1}
		body, supers := build(tv)
		return &ClassDef{
			TypeParams: []*soltype.TypeParam{{Name: "T", Var: tv}},
			Body:       body,
			Supers:     supers,
		}
	}
	// readonlyProp builds a `readonly` field, which no reference can write, so its write
	// view never reaches the mutable-view vector.
	readonlyProp := func(name string, t soltype.Type) *soltype.PropertyElem {
		return &soltype.PropertyElem{Name: name, Type: t, Readonly: true}
	}
	// mutSelfMethod builds a `mut self` method, which only a mutable reference reaches.
	// The receiver is a mutable borrow of the class instance, the shape `mut self`
	// desugars to.
	mutSelfMethod := func(name, cls string, tv *soltype.TypeVarType, param soltype.Type) *soltype.MethodElem {
		self := mutRef(&soltype.ClassType{Name: cls, TypeArgs: []soltype.Type{tv}})
		sig := &soltype.FuncType{
			SelfParam: &soltype.FuncParam{Pattern: &soltype.IdentPat{Name: "self"}, Type: self},
			Params:    []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: param}},
			Ret:       &soltype.UndefinedType{},
		}
		return &soltype.MethodElem{Name: name, Signatures: []*soltype.FuncType{sig}}
	}
	// mutSelfReturning is mutSelfMethod with a return type.
	mutSelfReturning := func(name, cls string, tv *soltype.TypeVarType, param, ret soltype.Type) *soltype.MethodElem {
		m := mutSelfMethod(name, cls, tv, param)
		m.Signatures[0].Ret = ret
		return m
	}
	tests := []struct {
		name      string
		def       *ClassDef
		want      []Variance
		wantOwned []Variance
		wantMut   []Variance
		// self is the class name the body's own references carry.
		self string
	}{
		{
			name: "field only is covariant, and invariant under mut",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(propElem("value", tv)), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			name: "readonly field is covariant in both views",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(readonlyProp("value", tv)), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Covariant},
		},
		{
			name: "method value parameter only is contravariant in both views",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(selfMethod("accept", "Consumer", tv, tv, &soltype.UndefinedType{})), nil
			}),
			want:    []Variance{Contravariant},
			wantMut: []Variance{Contravariant},
		},
		{
			// A `&self` method's value parameter is an input position like any other, so it
			// joins the field's output position and `T` is invariant in both views.
			name: "a field and a self method parameter are invariant in both views",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					propElem("value", tv),
					selfMethod("accept", "Cell", tv, tv, &soltype.UndefinedType{}),
				), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			name: "a self method taking and returning the parameter is invariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(selfMethod("echo", "Echo", tv, tv, tv)), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			// The shape `includes(&self, searchElement: T)` would give `Array<T>`. The input
			// counts in both views, so the lower-bounded form below is what keeps a class
			// covariant.
			name: "a readonly field and a self method parameter are invariant in both views",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					readonlyProp("value", tv),
					selfMethod("includes", "Bag", tv, tv, boolT()),
				), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			// A field whose type takes `T` as input can hold a consumer the instance was
			// built with, so its input position counts whatever the methods do.
			name: "a field holding a consumer of the parameter is invariant beside a return",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				consumer := &soltype.FuncType{
					Params: []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: tv}},
					Ret:    &soltype.UndefinedType{},
				}
				return exactObj(
					readonlyProp("sink", consumer),
					selfMethod("get", "Hub", tv, num(), tv),
				), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			name: "method returning the parameter is covariant despite the self receiver",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(selfMethod("get", "Box", tv, num(), tv)), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Covariant},
		},
		{
			// The shape a `-> Self` return resolves to: the return is the class's own handle,
			// carrying its type-parameter vars as arguments. It passes T on at the variance
			// being solved for, which the `readonly` field makes covariant. The receiver
			// holds the same handle and is still excluded, which is what keeps this from
			// collapsing to invariant.
			name: "method returning the class's own handle is covariant despite the self receiver",
			self: "Box",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				self := &soltype.ClassType{Name: "Box", TypeArgs: []soltype.Type{tv}}
				return exactObj(
					readonlyProp("value", tv),
					selfMethod("fill", "Box", tv, num(), self),
				), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Covariant},
		},
		{
			name: "a field write drags a method's covariant return to invariant under mut",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					propElem("value", tv),
					selfMethod("read", "Box", tv, num(), tv),
				), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			// A `mut` borrow is a read-write window on its pointee, so a parameter behind
			// one is invariant even when the field holding the borrow is `readonly`.
			name: "readonly field holding a mut borrow is invariant in both views",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				inner := &soltype.ClassType{Name: "Box", TypeArgs: []soltype.Type{tv}}
				return exactObj(readonlyProp("inner", mutRef(inner))), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			name: "parameter used nowhere is bivariant",
			def: oneParam(func(_ *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(propElem("n", num())), nil
			}),
			want:    []Variance{Bivariant},
			wantMut: []Variance{Bivariant},
		},
		{
			// The shape `Array<T>` has. `at(&self, index) -> T | undefined` is an output
			// position both views reach, and `push(&mut self, item: T)` an input position
			// only a mutable reference reaches. Folding the mutator into both views would
			// measure T invariant and leave `Array<1> <: Array<number>` rejected.
			name: "a mut self parameter drags a covariant return to invariant under mut only",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					selfMethod("at", "Array", tv, num(), tv),
					mutSelfMethod("push", "Array", tv, tv),
				), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			// One name may hold arms taking different receivers, so the split is per
			// signature. The `self` arm returns T and the `mut self` arm consumes it.
			name: "an overload set splits its arms by receiver",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				read := selfMethod("slot", "Cell", tv, num(), tv)
				write := mutSelfMethod("slot", "Cell", tv, tv)
				return exactObj(&soltype.MethodElem{
					Name:       read.Name,
					Signatures: []*soltype.FuncType{read.Signatures[0], write.Signatures[0]},
				}), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			// A setter is a write, so no immutable reference reaches it. A getter is a read
			// and both views do.
			name: "a setter is an input position only the mutable view has",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					&soltype.GetterElem{Name: "value", Type: tv},
					&soltype.SetterElem{Name: "value", Param: &soltype.FuncParam{Type: tv}},
				), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			// A parameter reachable only through a mutator is inert in the immutable view,
			// which reads as bivariant. Nothing an immutable reference can call names it.
			name: "a parameter only a mut self method names is bivariant in the immutable view",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(mutSelfMethod("push", "Sink", tv, tv)), nil
			}),
			want:    []Variance{Bivariant},
			wantMut: []Variance{Contravariant},
		},
		{
			// `next(&mut self) -> T`, as `Iterator` declares. The owner can call it, so the
			// return is an output position of an owned instance.
			name: "a parameter only a mut self method returns is covariant when owned",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(mutSelfReturning("next", "Iter", tv, num(), tv)), nil
			}),
			want:      []Variance{Bivariant},
			wantOwned: []Variance{Covariant},
			wantMut:   []Variance{Covariant},
		},
		{
			// `take(&mut self) -> T` beside `has(&self, x: T) -> boolean`. The immutable view
			// reads the input alone.
			name: "a mut self return beside a self input is invariant when owned",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(
					selfMethod("has", "Pool", tv, tv, boolT()),
					mutSelfReturning("take", "Pool", tv, num(), tv),
				), nil
			}),
			want:      []Variance{Contravariant},
			wantOwned: []Variance{Invariant},
			wantMut:   []Variance{Invariant},
		},
		{
			// `sort(&mut self, x: fn (x: T) -> undefined)`. The method calls the callback with a
			// `T`, so it hands one out.
			name: "a mut self callback parameter is an output position when owned",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				cb := &soltype.FuncType{
					Params: []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: tv}},
					Ret:    &soltype.UndefinedType{},
				}
				return exactObj(mutSelfMethod("sort", "List", tv, cb)), nil
			}),
			want:      []Variance{Bivariant},
			wantOwned: []Variance{Covariant},
			wantMut:   []Variance{Covariant},
		},
		{
			// `listener(&mut self, x: number) -> fn (x: T) -> undefined`. The returned function
			// takes a `T`, so the method's result puts `T` in an input position.
			name: "a function a mut self method returns is an input position when owned",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				out := &soltype.FuncType{
					Params: []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: tv}},
					Ret:    &soltype.UndefinedType{},
				}
				return exactObj(mutSelfReturning("listener", "Bus", tv, num(), out)), nil
			}),
			want:      []Variance{Bivariant},
			wantOwned: []Variance{Contravariant},
			wantMut:   []Variance{Contravariant},
		},
		{
			// `m<U: T>(&self, x: U) -> boolean`. A binder's upper bound is an input
			// position, so the bound alone makes `T` contravariant.
			name: "a parameter only a method binder's bound names is contravariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(boundedSelfMethod("m", "C", tv, boolT())), nil
			}),
			want:    []Variance{Contravariant},
			wantMut: []Variance{Contravariant},
		},
		{
			// `m<B>(&self, x: B) -> boolean where T: B`. A binder's lower bound is an output
			// position, so `T` is covariant.
			name: "a parameter only a method binder's lower bound names is covariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				b := &soltype.TypeVarType{ID: 2, LowerBounds: []soltype.Type{tv}}
				m := selfMethod("m", "C", tv, b, boolT())
				m.Signatures[0].TypeParams = []*soltype.TypeParam{{Name: "B", Var: b, LowerBound: tv}}
				return exactObj(m), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Covariant},
		},
		{
			// `m<U: T>(&self, x: U) -> T`. The bound is an input position and the return an
			// output position, so `T` is invariant the way it is for `echo(&self, x: T) -> T`.
			name: "a self method binder's bound beside a return is invariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(boundedSelfMethod("m", "C", tv, tv)), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			// `readonly f: <U: T>(x: U) -> T`. The held function takes `T` in through its bound
			// and gives it back through its return.
			name: "a held function's binder bound beside its return is invariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				u := &soltype.TypeVarType{ID: 2, UpperBounds: []soltype.Type{tv}}
				held := &soltype.FuncType{
					TypeParams: []*soltype.TypeParam{{Name: "U", Var: u, UpperBound: tv}},
					Params:     []*soltype.FuncParam{{Pattern: &soltype.IdentPat{Name: "x"}, Type: u}},
					Ret:        tv,
				}
				return exactObj(readonlyProp("f", held)), nil
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
		{
			// `m<U: T>(&mut self, x: U)` is a mutator, whose inputs always count.
			name: "a mut self method binder's bound beside a field is invariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				m := boundedSelfMethod("m", "C", tv, boolT())
				m.Signatures[0].SelfParam.Type = mutRef(&soltype.ClassType{Name: "C", TypeArgs: []soltype.Type{tv}})
				return exactObj(readonlyProp("value", tv), m), nil
			}),
			want:    []Variance{Covariant},
			wantMut: []Variance{Invariant},
		},
		{
			name: "parameter reaching a super is invariant",
			def: oneParam(func(tv *soltype.TypeVarType) (*soltype.ObjectType, []*soltype.ClassType) {
				return exactObj(propElem("value", tv)),
					[]*soltype.ClassType{{Name: "Base", TypeArgs: []soltype.Type{tv}}}
			}),
			want:    []Variance{Invariant},
			wantMut: []Variance{Invariant},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := inferBodyVariance(tt.def, tt.self, settled)
			require.Equal(t, tt.want, m.immut)
			wantOwned := tt.wantOwned
			if wantOwned == nil {
				wantOwned = tt.want
			}
			require.Equal(t, wantOwned, m.owned)
			require.Equal(t, tt.wantMut, m.mut)
		})
	}
}

// TestConstrainNominalVarianceDispatch drives constrain's per-position variance dispatch
// against a `mut` borrow. A mutable borrow selects the class's mutable-view vector rather
// than pinning every argument, so it tightens only the parameters a write through the
// borrow can reach:
//
//   - Box's parameter is a writable field, invariant in the mutable view, so `mut Box`
//     rejects the widening `Box<number>` accepts;
//   - Consumer's is a method value parameter, contravariant in both views, so `mut
//     Consumer` accepts the same narrowing an immutable Consumer does;
//   - Reader's is a method return, covariant in both views, so `mut Reader` accepts the
//     same widening an immutable Reader does.
//
// The ClassDefs carry both vectors directly, isolating constrain's dispatch from the
// inference that TestInferBodyVariance covers.
func TestConstrainNominalVarianceDispatch(t *testing.T) {
	numOrStr := &soltype.UnionType{Types: []soltype.Type{num(), str()}}
	newCtx := func() *Context {
		c := &Context{}
		boxVar := &soltype.TypeVarType{ID: 100}
		c.registerClass("Box", &ClassDef{
			TypeParams:    []*soltype.TypeParam{{Name: "T", Var: boxVar}},
			Variance:      []Variance{Covariant},
			OwnedVariance: []Variance{Covariant},
			MutVariance:   []Variance{Invariant},
			Body:          exactObj(propElem("value", boxVar)),
		})
		consumerVar := &soltype.TypeVarType{ID: 101}
		c.registerClass("Consumer", &ClassDef{
			TypeParams:    []*soltype.TypeParam{{Name: "T", Var: consumerVar}},
			Variance:      []Variance{Contravariant},
			OwnedVariance: []Variance{Contravariant},
			MutVariance:   []Variance{Contravariant},
		})
		readerVar := &soltype.TypeVarType{ID: 102}
		c.registerClass("Reader", &ClassDef{
			TypeParams:    []*soltype.TypeParam{{Name: "T", Var: readerVar}},
			Variance:      []Variance{Covariant},
			OwnedVariance: []Variance{Covariant},
			MutVariance:   []Variance{Covariant},
		})
		return c
	}
	box := func(arg soltype.Type) *soltype.ClassType {
		return &soltype.ClassType{Name: "Box", TypeArgs: []soltype.Type{arg}}
	}
	consumer := func(arg soltype.Type) *soltype.ClassType {
		return &soltype.ClassType{Name: "Consumer", TypeArgs: []soltype.Type{arg}}
	}
	reader := func(arg soltype.Type) *soltype.ClassType {
		return &soltype.ClassType{Name: "Reader", TypeArgs: []soltype.Type{arg}}
	}

	t.Run("covariant Box widens", func(t *testing.T) {
		c := newCtx()
		require.Empty(t, Messages(c.Constrain(box(num()), box(numOrStr))))
	})
	t.Run("mut Box is invariant", func(t *testing.T) {
		c := newCtx()
		require.Equal(t,
			[]string{"cannot constrain string <: number"},
			Messages(c.Constrain(mutRef(box(num())), mutRef(box(numOrStr)))))
	})
	t.Run("contravariant Consumer rejects a widening", func(t *testing.T) {
		c := newCtx()
		require.Equal(t,
			[]string{"cannot constrain string <: number"},
			Messages(c.Constrain(consumer(num()), consumer(numOrStr))))
	})
	t.Run("contravariant Consumer accepts a narrowing", func(t *testing.T) {
		c := newCtx()
		require.Empty(t, Messages(c.Constrain(consumer(numOrStr), consumer(num()))))
	})
	t.Run("mut Consumer accepts a narrowing", func(t *testing.T) {
		c := newCtx()
		require.Empty(t, Messages(c.Constrain(mutRef(consumer(numOrStr)), mutRef(consumer(num())))))
	})
	t.Run("mut Consumer rejects a widening", func(t *testing.T) {
		c := newCtx()
		require.Equal(t,
			[]string{"cannot constrain string <: number"},
			Messages(c.Constrain(mutRef(consumer(num())), mutRef(consumer(numOrStr)))))
	})
	t.Run("mut Reader accepts a widening", func(t *testing.T) {
		c := newCtx()
		require.Empty(t, Messages(c.Constrain(mutRef(reader(num())), mutRef(reader(numOrStr)))))
	})
	t.Run("mut Reader rejects a narrowing", func(t *testing.T) {
		c := newCtx()
		require.Equal(t,
			[]string{"cannot constrain string <: number"},
			Messages(c.Constrain(mutRef(reader(numOrStr)), mutRef(reader(num())))))
	})
}

// TestProjectClassBodyDoesNotMutateRegistry asserts that projecting a class instance never
// writes back to the shared ClassDef.Body. A generic class whose body mentions none of
// its type parameters projects through the substitution path, where ObjectType.Accept
// returns the registry Body unchanged; setting the projected exactness must land on a
// fresh copy, not on that shared object.
func TestProjectClassBodyDoesNotMutateRegistry(t *testing.T) {
	c := &Context{}
	body := exactObj(propElem("n", num())) // the body does not mention the type parameter
	c.registerClass("Phantom", &ClassDef{
		TypeParams: []*soltype.TypeParam{{Name: "T", Var: &soltype.TypeVarType{ID: 200}}},
		Variance:   []Variance{Invariant},
		Body:       body,
	})

	proj, ok := c.projectClassBody(&soltype.ClassType{Name: "Phantom", TypeArgs: []soltype.Type{num()}})
	require.True(t, ok)
	require.NotSame(t, body, proj) // a fresh wrapper, not the shared registry Body
	require.True(t, proj.Inexact)  // the non-final instance projects an inexact view
	require.False(t, body.Inexact) // the registry Body stays exact — never mutated
}

// nominalGraph registers the class hierarchy the nominal-meet cases share.
//
//	Shape           Vec     Printable      Loop ──┐
//	├── Point                   ▲           ▲     │
//	│   └── Pixel               │           └─────┘
//	├── Line                    │
//	└── Doc ── implements ──────┘
//
// It also registers one generic class per variance: covariant Reader, mutable-view
// invariant Box, contravariant Consumer, invariant Cell, and bivariant Ghost. Two
// further classes extend a generic one. `Wrapper<T> extends Reader<T>` substitutes
// its own argument into the edge, and `NumReader extends Reader<number>` fixes the
// argument at the declaration.
func nominalGraph() *Context {
	c := &Context{}
	for _, name := range []string{"Shape", "Vec", "Printable"} {
		c.registerClass(name, &ClassDef{})
	}
	c.registerClass("Point", &ClassDef{Supers: []*soltype.ClassType{cls("Shape", false)}})
	c.registerClass("Pixel", &ClassDef{Supers: []*soltype.ClassType{cls("Point", false)}})
	c.registerClass("Line", &ClassDef{Supers: []*soltype.ClassType{cls("Shape", false)}})
	c.registerClass("Doc", &ClassDef{
		Supers:     []*soltype.ClassType{cls("Shape", false)},
		Implements: []*soltype.ClassType{cls("Printable", false)},
	})
	// A class extending itself is not something the checker builds. Registering one here
	// asserts that the walk stops on a cyclic edge instead of recurring forever.
	c.registerClass("Loop", &ClassDef{Supers: []*soltype.ClassType{cls("Loop", false)}})
	// Pending is the shell the SCC pre-pass registers for a class in a mutually recursive
	// component, before its `extends` clause is resolved. BelowPending sits under it, so a
	// walk from there runs into the unresolved edge one step up.
	c.registerClass("Pending", &ClassDef{EdgesPending: true})
	c.registerClass("BelowPending", &ClassDef{Supers: []*soltype.ClassType{cls("Pending", false)}})

	generic := func(name string, immut, mut Variance, id int) {
		c.registerClass(name, &ClassDef{
			TypeParams:    []*soltype.TypeParam{{Name: "T", Var: &soltype.TypeVarType{ID: id}}},
			Variance:      []Variance{immut},
			OwnedVariance: []Variance{immut},
			MutVariance:   []Variance{mut},
		})
	}
	generic("Reader", Covariant, Covariant, 300)
	generic("Box", Covariant, Invariant, 301)
	generic("Consumer", Contravariant, Contravariant, 302)
	generic("Cell", Invariant, Invariant, 303)
	generic("Ghost", Bivariant, Bivariant, 304)

	wrapperVar := &soltype.TypeVarType{ID: 305}
	c.registerClass("Wrapper", &ClassDef{
		TypeParams:  []*soltype.TypeParam{{Name: "T", Var: wrapperVar}},
		Variance:    []Variance{Covariant},
		MutVariance: []Variance{Covariant},
		Supers:      []*soltype.ClassType{genericCls("Reader", wrapperVar)},
	})
	// Held carries borrowed data, so its instances differ by lifetime argument rather than
	// by type argument.
	c.registerClass("Held", &ClassDef{
		LifetimeParams: []*soltype.LifetimeParam{{Name: "a", Var: &soltype.LifetimeVar{ID: 410, Level: 1}}},
	})
	c.registerClass("NumReader", &ClassDef{
		Supers: []*soltype.ClassType{genericCls("Reader", num())},
	})
	return c
}

// borrowing builds an instance handle for a class that holds borrowed data, carrying one
// lifetime argument and no type arguments.
func borrowing(name string, lt soltype.Lifetime) *soltype.ClassType {
	return &soltype.ClassType{Name: name, LifetimeArgs: []soltype.Lifetime{lt}}
}

// genericCls builds an instance handle for a generic class at the given arguments.
func genericCls(name string, args ...soltype.Type) *soltype.ClassType {
	return &soltype.ClassType{Name: name, TypeArgs: args}
}

// TestGlbClass covers the nominal meet of two class tags. want is the annotation the
// fused tag renders under, and an empty want says the pair admits no exact fusion, so
// the intersection keeps both tags as separate atoms.
func TestGlbClass(t *testing.T) {
	numOrStr := &soltype.UnionType{Types: []soltype.Type{num(), str()}}
	// One lifetime shared by two tags, so the pair differs from the two-distinct-lifetimes
	// row only in which lifetime each argument names.
	sharedLt := &soltype.LifetimeVar{ID: 402, Level: 1}

	tests := []struct {
		name string
		a, b *soltype.ClassType
		want string
	}{
		{
			name: "one class met with itself is that class",
			a:    cls("Point", false), b: cls("Point", false),
			want: "Point",
		},
		{
			name: "a subclass met with its superclass is the subclass",
			a:    cls("Point", false), b: cls("Shape", false),
			want: "Point",
		},
		{
			name: "the superclass may be written first",
			a:    cls("Shape", false), b: cls("Point", false),
			want: "Point",
		},
		{
			name: "a subclass two edges down still reaches",
			a:    cls("Pixel", false), b: cls("Shape", false),
			want: "Pixel",
		},
		{
			name: "two unrelated classes have no common instance",
			a:    cls("Point", false), b: cls("Vec", false),
			want: "never",
		},
		{
			name: "two siblings under one superclass are unrelated to each other",
			a:    cls("Point", false), b: cls("Line", false),
			want: "never",
		},
		{
			name: "a cyclic extends edge terminates and reports no relation",
			a:    cls("Loop", false), b: cls("Vec", false),
			want: "never",
		},
		{
			name: "an unregistered class settles nothing",
			a:    cls("Point", false), b: cls("Unregistered", false),
			want: "",
		},
		{
			name: "a class whose edges are still pending settles nothing",
			a:    cls("Pending", false), b: cls("Vec", false),
			want: "",
		},
		{
			name: "a pending class along the walk settles nothing for the class below it",
			a:    cls("BelowPending", false), b: cls("Vec", false),
			want: "",
		},
		{
			name: "an implemented interface is not above the class that implements it",
			a:    cls("Doc", false), b: cls("Printable", false),
			want: "never",
		},
		{
			name: "an interface is unordered against the superclass of an implementor",
			a:    cls("Shape", false), b: cls("Printable", false),
			want: "never",
		},
		{
			name: "two tags disagreeing on exactness stay separate",
			a:    cls("Point", true), b: cls("Point", false),
			want: "",
		},
		{
			name: "two tags disagreeing on a lifetime argument stay separate",
			a:    borrowing("Held", &soltype.LifetimeVar{ID: 400, Level: 1}),
			b:    borrowing("Held", &soltype.LifetimeVar{ID: 401, Level: 1}),
			want: "",
		},
		{
			name: "two tags sharing a lifetime argument fuse",
			a:    borrowing("Held", sharedLt), b: borrowing("Held", sharedLt),
			want: "Held<'l402>",
		},
		{
			name: "a covariant position meets its two arguments",
			a:    genericCls("Reader", num()), b: genericCls("Reader", numOrStr),
			want: "Reader<number>",
		},
		{
			name: "a covariant position may meet to never",
			a:    genericCls("Reader", num()), b: genericCls("Reader", str()),
			want: "Reader<never>",
		},
		{
			name: "a contravariant position joins its two arguments",
			a:    genericCls("Consumer", num()), b: genericCls("Consumer", str()),
			want: "Consumer<number | string>",
		},
		{
			name: "an invariant position fuses only equal arguments",
			a:    genericCls("Cell", num()), b: genericCls("Cell", num()),
			want: "Cell<number>",
		},
		{
			name: "an invariant position with differing arguments stays separate",
			a:    genericCls("Cell", num()), b: genericCls("Cell", str()),
			want: "",
		},
		{
			name: "a bivariant position imposes nothing on its arguments",
			a:    genericCls("Ghost", num()), b: genericCls("Ghost", str()),
			want: "Ghost<number>",
		},
		{
			name: "a position a write reaches is dispatched as invariant",
			a:    genericCls("Box", num()), b: genericCls("Box", numOrStr),
			want: "",
		},
		{
			name: "an inherited argument is substituted along the edge",
			a:    genericCls("Wrapper", numLit(5)), b: genericCls("Reader", num()),
			want: "Wrapper<5>",
		},
		{
			name: "an inherited argument the superclass rules out stays separate",
			a:    genericCls("Wrapper", str()), b: genericCls("Reader", num()),
			want: "",
		},
		{
			name: "an edge declared at a fixed argument reaches its superclass",
			a:    cls("NumReader", false), b: genericCls("Reader", numOrStr),
			want: "NumReader",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			met, ok := nominalGraph().glbClass(test.a, test.b)
			if test.want == "" {
				require.False(t, ok)
				require.Nil(t, met)
				return
			}
			require.True(t, ok)
			require.Equal(t, test.want, soltype.Print(met))
		})
	}
}

// TestGlbClassInNormalForm covers what the meet's three answers do to the conjunct
// holding the tags, which is the reason the meet exists.
func TestGlbClassInNormalForm(t *testing.T) {
	c := nominalGraph()
	meet := func(members ...soltype.Type) soltype.Type {
		return newIntersection(nil, members)
	}

	t.Run("unrelated tags drop the conjunct before any structural work", func(t *testing.T) {
		require.Equal(t, "never", normDNF(c, meet(cls("Point", false), cls("Vec", false))))
	})

	t.Run("a subclass absorbs its superclass tag", func(t *testing.T) {
		require.Equal(t, "Pixel", normDNF(c, meet(cls("Pixel", false), cls("Shape", false))))
	})

	t.Run("a tag and a structural atom fill both slots of one conjunct", func(t *testing.T) {
		mixed := meet(cls("Point", false), parseType(t, "fn (x: number) -> string"))
		d := c.mkDNF(mixed, soltype.Positive)
		require.Len(t, d.Conjuncts, 1)
		require.Len(t, d.Conjuncts[0].Lnf.Atoms, 2)
		base, ok := d.Conjuncts[0].Lnf.Base()
		require.True(t, ok)
		require.Equal(t, "Point", soltype.Print(base))
		require.Equal(t, "(fn (x: number) -> string) & Point", soltype.Print(d.toType()))
	})

	t.Run("two tags of one class survive when no argument stands for the meet", func(t *testing.T) {
		conflicting := meet(genericCls("Cell", num()), genericCls("Cell", str()))
		d := c.mkDNF(conflicting, soltype.Positive)
		require.Len(t, d.Conjuncts, 1)
		require.Len(t, d.Conjuncts[0].Lnf.Atoms, 2)
		_, ok := d.Conjuncts[0].Lnf.Base()
		require.False(t, ok)
	})

	t.Run("an unrelated tag drops one member of a union and keeps the rest", func(t *testing.T) {
		either := newUnion(nil, []soltype.Type{
			meet(cls("Point", false), cls("Vec", false)),
			cls("Line", false),
		})
		require.Equal(t, "Line", normDNF(c, either))
	})
}

// TestNominalSubtype covers the pure subtype query the nominal meet asks, which
// decides the same declared graph constrainNominal does without recording a bound.
func TestNominalSubtype(t *testing.T) {
	c := nominalGraph()

	tests := []struct {
		name       string
		sub, super *soltype.ClassType
		want       bool
	}{
		{name: "a class is below itself", sub: cls("Point", false), super: cls("Point", false), want: true},
		{name: "a subclass is below its superclass", sub: cls("Point", false), super: cls("Shape", false), want: true},
		{name: "a superclass is not below its subclass", sub: cls("Shape", false), super: cls("Point", false), want: false},
		{name: "two edges still reach", sub: cls("Pixel", false), super: cls("Shape", false), want: true},
		{name: "siblings are unrelated", sub: cls("Point", false), super: cls("Line", false), want: false},
		{name: "an implemented interface is not a nominal supertype", sub: cls("Doc", false), super: cls("Printable", false), want: false},
		{name: "an implementor is still below its superclass", sub: cls("Doc", false), super: cls("Shape", false), want: true},
		{name: "a covariant argument may narrow", sub: genericCls("Reader", numLit(5)), super: genericCls("Reader", num()), want: true},
		{name: "a covariant argument may not widen", sub: genericCls("Reader", num()), super: genericCls("Reader", numLit(5)), want: false},
		{name: "an inherited argument is checked at the superclass", sub: genericCls("Wrapper", numLit(5)), super: genericCls("Reader", num()), want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, c.nominalSubtype(test.sub, test.super))
		})
	}
}

// TestInferWarnsAboutAFunctionReadOffAnInferredReceiver covers the warning a member read gets
// when it reads a function off a receiver whose type comes only from how the body uses it.
// Nothing then tells a method from a field holding a function, so codegen cannot tell
// whether to bind the read.
func TestInferWarnsAboutAFunctionReadOffAnInferredReceiver(t *testing.T) {
	const warning = "`o.m` reads a function off `o`, whose type is only inferred, so it cannot tell whether `m` is a method to bind to `o`; annotate `o`'s type"
	tests := []struct {
		name string
		src  string
		// types maps each function or value the source defines to its inferred type.
		types    map[string]string
		wantErrs []string
	}{
		{
			name: "AFunctionReadAsAValue",
			src: `
				fn f(o) {
					val g = o.m
					return g()
				}
			`,
			types:    map[string]string{"f": "fn <T0>(o: {m: fn () -> T0}) -> T0"},
			wantErrs: []string{"3:14-3:17: " + warning},
		},
		{
			// The read is called where it is made, so codegen emits `o.m()`. That call runs `m`
			// against `o` whether `m` is a method or a field holding a function, so the read
			// draws no warning. The receiver is still inferred as a field holding a function.
			name:  "AReadCalledOnTheSpot",
			src:   `fn f(o) { return o.m() }`,
			types: map[string]string{"f": "fn <T0>(o: {m: fn () -> T0}) -> T0"},
		},
		{
			name:  "ADataRead",
			src:   `fn f(o) { return o.x + 1 }`,
			types: map[string]string{"f": "fn (o: &{x: number}) -> number"},
		},
		{
			// Nothing in the body uses the value as a function.
			name: "AReadNeverUsedAsAFunction",
			src: `fn f(o) { val g = o.m
				return g }`,
			types: map[string]string{"f": "fn <T0, 'a>(o: &'a {m: T0}) -> &'a T0"},
		},
		{
			// The closure reads `o.m` and the enclosing body calls what it returns.
			name: "AReadUsedOutsideItsClosure",
			src: `
				fn f(o) {
					val h = fn () { return o.m }
					return h()()
				}
			`,
			types:    map[string]string{"f": "fn <T0>(o: {m: fn () -> T0}) -> T0"},
			wantErrs: []string{"3:29-3:32: " + warning},
		},
		{
			// `each` types the callback's `o` as `Foo` once the callback is passed to it.
			name: "ACallbackTypedByTheCallInABody",
			src: `
				class Foo { m(&self) -> number { return 1 } }
				fn each(x: Foo, k: fn (y: Foo) -> number) -> number { return k(x) }
				val h = fn (x: Foo) -> number { return each(x, fn (o) { val g = o.m
					return g() }) }
			`,
			types: map[string]string{
				"each": "fn (x: Foo, k: fn (y: Foo) -> number) -> number",
				"h":    "fn (x: Foo) -> number",
			},
		},
		{
			name: "ACallbackTypedByTheCallAtTopLevel",
			src: `
				class Foo { m(&self) -> number { return 1 } }
				fn each(x: Foo, k: fn (y: Foo) -> number) -> number { return k(x) }
				val r = each(Foo(), fn (o) { val g = o.m
					return g() })
			`,
			types: map[string]string{
				"each": "fn (x: Foo, k: fn (y: Foo) -> number) -> number",
				"r":    "number",
			},
		},
		{
			name: "AnAnnotatedMethodReceiver",
			src: `fn f(o: {m(&self) -> number}) -> number {
					val g = o.m
					return g()
				}`,
			types: map[string]string{"f": "fn (o: {m() -> number}) -> number"},
		},
		{
			name: "AnAnnotatedFieldReceiver",
			src: `fn f(o: {m: fn () -> number}) -> number {
					val g = o.m
					return g()
				}`,
			types: map[string]string{"f": "fn (o: {m: fn () -> number}) -> number"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values, _, errs := inferSource(t, tt.src)
			if tt.wantErrs == nil {
				require.Empty(t, messagesWithSpan(t, errs))
			} else {
				require.Equal(t, tt.wantErrs, messagesWithSpan(t, errs))
			}
			for name, want := range tt.types {
				require.Equal(t, want, values[name], name)
			}
		})
	}
}
