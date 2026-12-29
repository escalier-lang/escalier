package solver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// printAlias renders the type alias name with its body, as `type Pair<'a, T> = [&'a T, T]`. The
// alias must be registered in ctx. The test fails when the result does not parse.
func printAlias(t *testing.T, ctx *Context, name string) string {
	t.Helper()
	def, ok := ctx.aliasDef(name)
	if !ok {
		t.Fatalf("no type alias named %s", name)
	}
	return printAliasDecl(t, name, def.Body, def.TypeParams, def.LifetimeParams)
}

// printAsAlias renders ty as the body of a type alias called name. Each free variable of ty
// becomes a parameter. Lifetimes are named 'a, 'b, … and type variables T0, T1, …, in the order
// they appear. The test fails when the result does not parse.
func printAsAlias(t *testing.T, name string, ty soltype.Type) string {
	t.Helper()
	var ltParams []*soltype.LifetimeParam
	for i, lv := range reachableLifetimes(ty) {
		ltParams = append(ltParams, &soltype.LifetimeParam{Name: fmt.Sprintf("'%c", 'a'+i), Var: lv})
	}
	finder := &typeVarFinder{}
	ty.Accept(finder, soltype.Positive)
	seen := set.NewSet[*soltype.TypeVarType]()
	var typeParams []*soltype.TypeParam
	for _, tv := range finder.found {
		if seen.Contains(tv) {
			continue
		}
		seen.Add(tv)
		typeParams = append(typeParams, &soltype.TypeParam{Name: fmt.Sprintf("T%d", len(typeParams)), Var: tv})
	}
	return printAliasDecl(t, name, ty, typeParams, ltParams)
}

func printAliasDecl(
	t *testing.T,
	name string,
	body soltype.Type,
	typeParams []*soltype.TypeParam,
	ltParams []*soltype.LifetimeParam,
) string {
	t.Helper()
	var binders []string
	for _, p := range ltParams {
		binders = append(binders, p.Name)
	}
	for _, p := range typeParams {
		binders = append(binders, p.Name)
	}
	params := ""
	if len(binders) > 0 {
		params = "<" + strings.Join(binders, ", ") + ">"
	}
	out := "type " + name + params + " = " + soltype.PrintWithDeclaredParams(body, typeParams, ltParams)
	parseModule(t, out)
	return out
}

// typeVarFinder records each type variable in the type it visits, outside any function type.
type typeVarFinder struct {
	found []*soltype.TypeVarType
}

func (v *typeVarFinder) EnterType(t soltype.Type, _ soltype.Polarity) soltype.EnterResult {
	switch t := t.(type) {
	case *soltype.TypeVarType:
		v.found = append(v.found, t)
	case *soltype.FuncType:
		return soltype.EnterResult{SkipChildren: true}
	}
	return soltype.EnterResult{}
}

func (*typeVarFinder) ExitType(t soltype.Type, _ soltype.Polarity) soltype.Type { return t }
