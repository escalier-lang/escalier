package solver

import (
	"fmt"
	"strings"

	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// unionMismatch says why an object source fits no member of a union of object types. It is
// decided by a tag, a required property that every object member declares with a literal type or
// a union of literal types. `tag` is one in `{tag: "a", x: number} | {tag: "b"}`.
//
// causes is empty when the source's tag fits no member. Otherwise the tags leave one member the
// source could fit, and causes holds the errors of checking the source against it.
type unionMismatch struct {
	tag string
	// got is the source's type for the tag, and nil when the source does not declare it.
	got soltype.Type
	// want is the selected member's type for the tag, or the union of every member's type for
	// it when causes is empty.
	want   soltype.Type
	causes []SolverError
}

func (m *unionMismatch) message() string {
	tag := soltype.DisplayMemberName(m.tag)
	if len(m.causes) > 0 {
		reasons := make([]string, 0, len(m.causes))
		seen := set.NewSet[string]()
		for _, cause := range m.causes {
			reason := cause.Message()
			if !seen.Contains(reason) {
				seen.Add(reason)
				reasons = append(reasons, reason)
			}
		}
		return fmt.Sprintf("object does not match the union member with `%s` %s: %s",
			tag, describe(m.want), strings.Join(reasons, "; "))
	}
	got := "missing"
	if m.got != nil {
		got = describeBorrowInner(m.got)
	}
	return fmt.Sprintf("object matches no member of the union: `%s` is %s, expected %s",
		tag, got, describe(m.want))
}

// maxUnionMismatchDepth bounds how many union mismatches are explained inside another. Two
// recursive types can each fail on a property of their own and refer to each other, as in
//
//	type S = {tag: "a", next: T, x: number}
//	type T = {tag: "a", next: S, y: number}
//
// checked against a pair of types that want a string for `x` and `y`. Explaining S then
// explains T, which explains S again without end. A message also grows harder to read with each
// mismatch it nests, so the bound is small.
const maxUnionMismatchDepth = 1

// unionObjectMember is one object member of a union. written is the member as the union holds
// it, and obj is the object type it stands for.
type unionObjectMember struct {
	written soltype.Type
	obj     *soltype.ObjectType
}

// explainUnionMismatch says why the object sub does not fit the union super. It returns nil when
// no tag decides the mismatch. isObjects reports whether sub is an object and super is a union
// with an object member, and the mismatch is always nil when it is false.
//
// depth counts the mismatches this one is a cause of. The mismatch is nil past
// maxUnionMismatchDepth, which leaves the caller to render the operands.
//
// The check runs under a probe, so it records no bound.
func (c *Context) explainUnionMismatch(sub, super soltype.Type, depth int) (mismatch *unionMismatch, isObjects bool) {
	union, isUnion := super.(*soltype.UnionType)
	if !isUnion {
		return nil, false
	}
	body, _ := c.unwrapAliasAndBorrow(sub)
	obj, isObj := body.(*soltype.ObjectType)
	if !isObj {
		return nil, false
	}
	members := c.unionObjectMembers(union, 0)
	if len(members) == 0 {
		return nil, false
	}
	if depth > maxUnionMismatchDepth {
		return nil, true
	}
	return c.tagMismatch(sub, obj, members), true
}

// tagMismatch explains through the members' tags why sub, which stands for the object obj, fits
// none of members. It returns nil when the tags leave no member or several, and when the check
// against the one member they leave reports no error.
func (c *Context) tagMismatch(sub soltype.Type, obj *soltype.ObjectType, members []unionObjectMember) *unionMismatch {
	candidates := members
	var selected *unionMismatch
	for _, elem := range members[0].obj.Elems {
		prop, isProp := elem.(*soltype.PropertyElem)
		if !isProp {
			continue
		}
		wants, isTag := c.tagTypes(members, prop.Name)
		if !isTag {
			continue
		}
		expected := newUnion(nil, wants)
		gotProp, has := obj.Prop(prop.Name)
		if !has {
			// A getter or an index signature can also answer the name, so the tag is missing
			// only when neither is there.
			if _, declared := obj.ReadMember(prop.Name); declared || len(obj.IndexSignatures()) > 0 {
				continue
			}
			return &unionMismatch{tag: prop.Name, want: expected}
		}
		if hasHardError(c.trialUnderProbe(gotProp.Type, expected)) {
			return &unionMismatch{tag: prop.Name, got: gotProp.Type, want: expected}
		}
		var fitting []unionObjectMember
		for _, m := range candidates {
			want, _ := m.obj.Prop(prop.Name)
			if !hasHardError(c.trialUnderProbe(gotProp.Type, want.Type)) {
				fitting = append(fitting, m)
			}
		}
		if len(fitting) == 0 {
			return nil
		}
		if len(fitting) == 1 && len(candidates) > 1 {
			want, _ := fitting[0].obj.Prop(prop.Name)
			selected = &unionMismatch{tag: prop.Name, got: gotProp.Type, want: want.Type}
		}
		candidates = fitting
	}
	if selected == nil {
		return nil
	}
	for _, err := range c.trialUnderProbe(sub, candidates[0].written) {
		if !isWarning(err) {
			selected.causes = append(selected.causes, err)
		}
	}
	if len(selected.causes) == 0 {
		return nil
	}
	return selected
}

// tagTypes returns the type each of members declares for the property name, in order. isTag is
// false unless every member requires the property with a literal type or a union of them, and at
// least two of those types differ.
func (c *Context) tagTypes(members []unionObjectMember, name string) (types []soltype.Type, isTag bool) {
	differ := false
	for _, m := range members {
		prop, has := m.obj.Prop(name)
		if !has || prop.Optional || !c.isLiteralType(prop.Type) {
			return nil, false
		}
		types = append(types, prop.Type)
		differ = differ || !equalType(types[0], prop.Type)
	}
	return types, differ
}

// isLiteralType reports whether t is a literal type or a union of literal types.
func (c *Context) isLiteralType(t soltype.Type) bool {
	body, _ := c.unwrapAliasAndBorrow(t)
	switch t := body.(type) {
	case *soltype.LitType:
		return true
	case *soltype.UnionType:
		for _, member := range t.Types {
			if _, isLit := member.(*soltype.LitType); !isLit {
				return false
			}
		}
		return len(t.Types) > 0
	}
	return false
}

// unionObjectMembers returns the members of u that stand for an object type, including those of
// a union that a member alias names. depth counts the aliases expanded to reach u, and past
// maxExpandDepth the result is empty.
func (c *Context) unionObjectMembers(u *soltype.UnionType, depth int) []unionObjectMember {
	if depth > maxExpandDepth {
		return nil
	}
	var members []unionObjectMember
	for _, t := range u.Types {
		body, borrow := c.unwrapAliasAndBorrow(t)
		switch body := body.(type) {
		case *soltype.ObjectType:
			members = append(members, unionObjectMember{written: t, obj: body})
		case *soltype.UnionType:
			for _, m := range c.unionObjectMembers(body, depth+1) {
				// A borrow of a union borrows whichever member the value is, so
				// `&(A | B)` contributes `&A` and `&B`.
				if inner, ok := m.written.(soltype.RefInner); ok && borrow != nil {
					m.written = &soltype.RefType{Mut: borrow.Mut, Lt: borrow.Lt, Inner: inner}
				}
				members = append(members, m)
			}
		}
	}
	return members
}

// unwrapAliasAndBorrow returns the type t stands for once each alias at its root is expanded and
// each borrow there is replaced by its referent. borrow is the outermost borrow it replaced, or
// nil when there was none.
func (c *Context) unwrapAliasAndBorrow(t soltype.Type) (body soltype.Type, borrow *soltype.RefType) {
	for range maxExpandDepth {
		switch wrapped := t.(type) {
		case *soltype.AliasType:
			t = c.expandAlias(wrapped)
		case *soltype.RefType:
			if borrow == nil {
				borrow = wrapped
			}
			t = wrapped.Inner
		default:
			return t, borrow
		}
	}
	return t, borrow
}
