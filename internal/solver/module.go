package solver

import (
	"slices"
	"sort"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/dep_graph"
	"github.com/escalier-lang/escalier/internal/graph"
	"github.com/escalier-lang/escalier/internal/provenance"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// Options adjusts one inference run. The zero value is the default run.
type Options struct {
	// PackageDir is the directory an import with no URI scheme resolves from, through
	// the `node_modules` directories at and above it. An empty PackageDir resolves no
	// such import.
	PackageDir string
	// Dependencies lists the packages the module's own imports with no URI scheme may
	// name. An import of any other package reports UnlistedDependencyError. A nil
	// Dependencies lets such an import name any package.
	Dependencies set.Set[string]
	// CheckJsDecorators reports a pseudo-package file whose values break the `@js`
	// rules jsDecoratorErrors lists, at the import that loads it.
	CheckJsDecorators bool
	// RequireSignatures reports MissingSignatureError for each function of the module or
	// script whose signature has to be written in full and is not.
	RequireSignatures bool
	// stdlibDir is the pseudo-package tree the run's groups were built from, or "" for a
	// run given its groups some other way. InferModuleAgainstStdlib and
	// InferScriptAgainstStdlib set it. A load of a package the groups do not cover reads
	// the tree to group it.
	stdlibDir string
}

// InferModule builds the dep graph for a single parsed module, infers every
// top-level declaration in dep_graph SCC order, populates Info, and returns the
// populated module Scope, the Info side table, and any SolverErrors. The module
// scope is a child of the scope holding the prelude package's exports, so those
// resolve through the parent and the operator table through the prelude's parent.
//
// PR-5 replaces PR-2's source-order loop with dep_graph SCC ordering: a decl that
// forward-references a name defined later in the source, or that mutually
// recurses with another decl, now infers correctly because BuildDepGraph
// topologically orders the strongly connected components and inferComponent makes
// every member of a group visible before inferring any of their bodies.
// Inference is MONOMORPHIC — M1 ships no schemes, so each binding's var stays as its
// coalesced monomorphic type; the generalization that yields <T0> rendering is
// M3.
//
// Multi-file (PR-6) needs no separate entry point: parser.ParseLibFiles already
// assembles several sources into one *ast.Module, unioning files that share a
// path-derived namespace into the same Namespace.Decls. BuildDepGraph then spans
// every file, so a `val`/`fn` in one file resolving a top-level `val`/`fn` in
// another is just an ordinary cross-component reference the SCC ordering already
// handles — that is the M2 "multi-file module resolves via the dep graph" exit
// criterion. Cross-file references in M2 use root-namespace short names; qualified
// namespace-member access (`Foo.bar`) is M4, and third-party `@types`/`.d.ts`
// ingestion (internal/resolver) is M7 — M2 engages neither.
// source supplies `std:prelude`, whose `Array` and `Promise` the checker's own rules
// name. A source answering nothing for that package reports a missing prelude class
// rather than degrading, so every run passes one.
func InferModule(module *ast.Module, source ModuleSource) (*Scope, *Info, []SolverError) {
	res := InferModuleWithSource(module, source)
	return res.Scope, res.Info, res.Errors
}

// ModuleResult is everything one inference run produced.
type ModuleResult struct {
	// Scope holds the module's own top-level declarations.
	Scope *Scope
	// FileScopes holds one scope per file, keyed by source id, each carrying that
	// file's import bindings and parented to Scope.
	FileScopes map[int]*Scope
	// Info is the node-to-type side table.
	Info *Info
	// Packages holds the surface of every package the run loaded.
	Packages *PackageRegistry
	// Symbols describes the unique symbols the module's own annotations declare.
	Symbols soltype.ModuleSymbols
	// DepGraph is the graph the run built from the module and walked in SCC order.
	// Codegen emits from one, and reading it here rather than rebuilding it removes
	// the chance of emitting against a different graph than inference walked.
	DepGraph *dep_graph.DepGraph
	// Errors are the run's diagnostics, the imported packages' included.
	Errors []SolverError

	// checker produced the rest of this struct. InferScriptInLib carries it on for a
	// bin/ script checked against Scope, which needs this run's registries and
	// counters rather than a second run's empty ones.
	checker *checker
}

// DeclaresTopLevel reports whether the module declared name at its top level, in
// the value or the namespace sort.
//
// It reads the module scope's own maps rather than walking to the parent, so a
// prelude binding under the same name does not answer for the module. That is the
// question a bin/ script's emitter asks: a name the script uses that the library
// declares is imported from the library's output, and one the prelude declares is
// not.
func (r *ModuleResult) DeclaresTopLevel(name string) bool {
	if _, ok := r.Scope.OwnValue(name); ok {
		return true
	}
	_, ok := r.Scope.namespaces[name]
	return ok
}

// TypeBody returns the members a named class, enum, interface, or alias declaration
// registered, along with the type parameters it quantifies. The type map binds only a
// handle carrying the declaration's name, so a consumer that has to spell the members
// out reads them here. An enum's body is the union of its variants, and ok is false for
// a name no declaration registered.
func (r *ModuleResult) TypeBody(name string) (soltype.Type, []*soltype.TypeParam, bool) {
	if def, ok := r.checker.ctx.classDef(name); ok {
		return def.Body, def.TypeParams, true
	}
	if def, ok := r.checker.ctx.aliasDef(name); ok {
		return def.Body, def.TypeParams, true
	}
	return nil, nil, false
}

// PreludeKeyPrefix is the prefix the prelude package's declarations are registered
// under. A renderer consults it to tell a reference to a prelude type from a user's
// own type of the same name, since only the prelude's carries the prefix.
func PreludeKeyPrefix() string {
	return packageKeyPrefix(preludeURI)
}

// InferModuleWithSource infers module, resolving its imports through source.
//
// Imports are bound before the dep-graph walk, so a declaration referring to an
// imported name resolves it. Each file's imports go into that file's own scope,
// so they do not leak to a sibling file.
//
// A nil source resolves nothing and reports every import as unresolved. That is
// what InferModule passes, since a run over one module has no second module to
// reach.
func InferModuleWithSource(module *ast.Module, source ModuleSource) *ModuleResult {
	return inferModuleWithGroups(module, source, nil, nil, Options{})
}

// inferModuleWithGroups is InferModuleWithSource with the two things a stdlib
// directory adds: the groups that load together, and a reader for a whole
// group. Both are nil for a run whose packages each load alone. opts adjusts the run.
func inferModuleWithGroups(
	module *ast.Module,
	source ModuleSource,
	groupSource GroupSource,
	groups PackageGroups,
	opts Options,
) *ModuleResult {
	return inferModuleOn(newRunChecker(source, groupSource, groups, opts), module)
}

// newRunChecker returns a checker for one run that loads packages through source and
// groupSource. groups and opts are as inferModuleWithGroups takes them.
func newRunChecker(source ModuleSource, groupSource GroupSource, groups PackageGroups, opts Options) *checker {
	c := newChecker()
	c.source = source
	c.groupSource = groupSource
	c.groups = groups
	c.checkJsDecorators = opts.CheckJsDecorators
	c.requireSignatures = opts.RequireSignatures
	c.dependencies = opts.Dependencies
	c.stdlibDir = opts.stdlibDir
	return c
}

// inferModuleOn infers module on c, a checker from newRunChecker or ambientChecker.
func inferModuleOn(c *checker, module *ast.Module) *ModuleResult {
	// The prelude package is loaded before anything is walked, so no rule reaches
	// for a handle from inside a speculation trial, where a load would publish a
	// package whose bounds a discard then truncates.
	scope := c.preludeScope().Child()
	// Before the imports, so a package the module imports from the literal classes'
	// group finds it loaded on the library counters. A forked checker has already
	// run this and skips it.
	c.loadLiteralClassPackages()
	// A run that loaded the library packages itself settles them the way a cached
	// checker's are settled, so the two read the same answers.
	c.settleLoadedDefinitions()
	fileScopes := c.bindFileImports(scope, module)
	// After the imports, so a failure in a package the module imports is reported at
	// its import statement.
	c.reportHeldLoadErrors()
	g := dep_graph.BuildDepGraph(module)
	symbols := c.inferDepGraph(scope, 0, module, g)
	if c.requireSignatures {
		c.checkModuleSignatures(module)
	}
	return &ModuleResult{
		Scope:      scope,
		FileScopes: fileScopes,
		Info:       c.info,
		Packages:   c.ctx.packages,
		Symbols:    symbols,
		DepGraph:   g,
		Errors:     c.errs,
		checker:    c,
	}
}

// inferDepGraph infers every component of g into scope. BuildDepGraph returns
// Components in topological order (a dependency's component precedes its
// dependents'), so a straight iteration types each binding only after everything
// it refers to. The shared `handled` set guards against inferring a
// single declaration twice when it contributes to several binding keys (a
// destructuring `val [a, b] = …` registers under both value:a and value:b), and
// drives the reconciliation pass that reports any top-level declaration the dep
// graph did not model.
//
// It returns the unique symbols the module's top-level declarations minted.
func (c *checker) inferDepGraph(scope *Scope, lvl int, module *ast.Module, g *dep_graph.DepGraph) soltype.ModuleSymbols {
	// Saving the previous scope is defensive. A walk cannot start while another
	// is in progress: bindImport is the only caller of loadPackage, and both
	// call sites bind every import before walking anything, so a package is
	// fully inferred before the module importing it begins. The save costs
	// nothing and keeps this correct if that ever stops holding. #1476 makes
	// the ordering explicit and enforces the invariant, at which point this
	// goes away.
	prevModuleScope := c.moduleScope
	c.moduleScope = scope
	defer func() { c.moduleScope = prevModuleScope }()

	handled := set.NewSet[ast.Decl]()
	// Bind an empty Namespace per `namespace` block before the walk, so a member of
	// this module that writes `Foo.member` finds the binding while the walk is still
	// running. populateNamespaces fills them through the same pointers afterwards.
	target := c.declTarget(scope)
	c.nsIndex = c.preBindNamespaceDecls(scope, module, handled)
	// Every binding the walk makes from here routes to the namespace pre-bound for
	// its prefix. Restored on the way out, since the same scope serves a nested
	// load of another package.
	prevOnDefine := target.onDefine
	target.onDefine = func(key string) { c.routeToNamespace(target, key) }
	// Each symbol owner is chosen before any component is walked, since an interface's
	// symbols are minted before the `val` that names them is reached.
	prevOwners := c.symbolOwners
	c.symbolOwners = symbolOwners(module, g)
	prevWeak, prevReaders, prevLocals, prevWeakVars := c.weakBindings, c.weakReaders, c.weakLocals, c.weakBindingVars
	prevReads, prevWeakLvl := c.weakReads, c.weakLvl
	c.weakBindings, c.weakReaders, c.weakLocals, c.weakReads = nil, nil, nil, nil
	c.weakLvl = lvl
	c.weakBindingVars = set.NewSet[*soltype.TypeVarType]()
	defer func() {
		target.onDefine = prevOnDefine
		c.nsIndex = nil
		c.symbolOwners = prevOwners
		c.weakBindings, c.weakReaders, c.weakLocals, c.weakBindingVars = prevWeak, prevReaders, prevLocals, prevWeakVars
		c.weakReads, c.weakLvl = prevReads, prevWeakLvl
	}()
	// M4 E3: dep_graph fans one top-level destructuring `val {x, y} = …` across one
	// SCC component per leaf key. Its initializer is typed and its pattern bound
	// once, memoized here on the first leaf reached. Each leaf component then
	// constrains its own projected type into its binding var.
	destructured := map[*ast.VarDecl]*moduleDestructure{}
	// The walk visits a class's value key before the declarations that read its members.
	// Those declarations depend only on the class's type key, so g.CheckComponents alone
	// may place them first.
	//
	// A class's type key builds a signature stub for every method before any body is
	// inferred. A member whose signature is complete gets that signature as its stub. Any
	// other member's stub returns a fresh variable, which gets bounds only when
	// linkMemberSig runs after the value key infers that member's body, so only those
	// members are at risk.
	//
	// Inside one class the stubs are enough. A method reading a sibling's stub return adds
	// constraints to that variable, and the class's types are finalized only after all its
	// bodies run. A reader outside the class is finalized when its own component is
	// generalized. If that happens before the class's value key, the stub return still has
	// no bounds and the reader fixes it at `never`. In this example `f` would bind as
	// `fn (b: B) -> never`, and a caller assigning `f(b)` to a `string` would check with
	// no error.
	//
	//	fn f(b: B) { return b.m() }
	//	class B { m(&self) { return 1 } }
	for _, component := range classBodiesFirst(g) {
		c.inferComponent(scope, lvl, module, g, component, handled, destructured)
	}
	// Every function body is walked, so every flow F3 can settle is settled, and the rest
	// take the answer settleAllFlows gives what it cannot see.
	c.settleAllFlows()
	// Every class is inferred, so each superclass edge and body is final. Check the members
	// each subclass redeclares against the ones they override.
	c.settleQueuedVariance()
	c.checkQueuedInheritedMembers()
	c.checkQueuedImplements()
	// Every function that reads a weak binding has been inferred, so its variables have
	// every bound the module gives them.
	c.settleWeakBindings(lvl)
	// Reconcile against the source: BuildDepGraph only produces binding keys for
	// the decl kinds it models, so a kind it does not descend into — e.g. a
	// NamespaceDecl — yields no component and would vanish without a diagnostic.
	// Report every top-level declaration that no component visited, so an
	// unsupported decl always fails cleanly rather than being silently dropped.
	module.Namespaces.Scan(func(nsPath string, ns *ast.Namespace) bool {
		for _, d := range ns.Decls {
			// `export = X` binds no name in this module. At the top level
			// exportedSurface reads it. Nothing reads one inside a namespace, so that
			// one is reported.
			if _, assigns := d.(*ast.ExportAssignmentStmt); assigns && nsPath == "" {
				continue
			}
			if !handled.Contains(d) {
				c.reportUnsupported(d)
			}
		}
		return true
	})
	// Every flow is settled and every body is walked, so the dataflow pass can read the
	// events of this module's bodies.
	c.runOwnershipDataflow()
	// A package's diagnostics reach the entry module's as a PackageInferenceError, so only
	// the entry module, which has no package URI, prints them.
	if c.pkgURI == "" {
		traceDiagnostics(c.errs, module.Sources)
	}
	return soltype.ModuleSymbols{Minted: declaredSymbols(module, c.info), Owners: c.symbolOwners}
}

// classBodiesFirst returns g.CheckComponents reordered so that a component naming the
// type of a class with an inferred member comes after the component holding that class's
// value key, wherever the dep graph allows it. A member is inferred when its signature is
// not complete. A signature-bound function's key reads no member's type, so it takes no
// such edge. Every component still comes after the components it depends on. Components
// that cannot be ordered that way are merged into one component, with their keys in their
// original relative order.
func classBodiesFirst(g *dep_graph.DepGraph) [][]dep_graph.BindingKey {
	index := make(map[dep_graph.BindingKey]int)
	for i, component := range g.CheckComponents {
		for _, key := range component {
			index[key] = i
		}
	}
	nodes := make([]int, len(g.CheckComponents))
	for i := range nodes {
		nodes[i] = i
	}
	// successors returns the components component i must come after. That is each
	// component holding one of its dependencies, plus a preferred edge to the value key of
	// each class whose type key it depends on. A reference such as `b: B` depends on B's
	// type key only, while B's member bodies are inferred at its value key.
	successors := func(i int) []int {
		var out []int
		for _, key := range g.CheckComponents[i] {
			prefersClassBodies := !g.IsSignatureBound(key)
			deps := g.CheckDeps(key)
			iter := deps.Iter()
			for ok := iter.First(); ok; ok = iter.Next() {
				dep := iter.Key()
				if j, found := index[dep]; found && j != i {
					out = append(out, j)
				}
				if !prefersClassBodies || dep.Kind() != dep_graph.DepKindType || !declaresClassWithInferredMember(g, dep) {
					continue
				}
				if j, found := index[dep_graph.ValueBindingKey(dep.Name())]; found && j != i {
					out = append(out, j)
				}
			}
		}
		return out
	}
	// The strongly connected components of the components plus the preferred edges come
	// back in topological order. A group of more than one is a cycle that only preferred
	// edges close, since each original component is already a cycle of real edges. Such a
	// group is inferred as one component, so a reader of B in it is generalized together
	// with B's value key, after linkMemberSig has bounded the member stubs the reader saw.
	// Sorting the indices keeps the original order, which respects every real dependency.
	ordered := make([][]dep_graph.BindingKey, 0, len(g.CheckComponents))
	for _, group := range graph.StronglyConnectedComponents(nodes, successors) {
		sort.Ints(group)
		if len(group) == 1 {
			ordered = append(ordered, g.CheckComponents[group[0]])
			continue
		}
		var merged []dep_graph.BindingKey
		for _, i := range group {
			merged = append(merged, g.CheckComponents[i]...)
		}
		ordered = append(ordered, merged)
	}
	return ordered
}

// declaresClassWithInferredMember reports whether a class declaration that contributes
// to key has a method, getter or setter whose signature is not complete.
func declaresClassWithInferredMember(g *dep_graph.DepGraph, key dep_graph.BindingKey) bool {
	for _, d := range g.GetDecls(key) {
		decl, ok := d.(*ast.ClassDecl)
		if !ok {
			continue
		}
		for _, elem := range decl.Body {
			switch elem := elem.(type) {
			case *ast.MethodElem:
				if !elem.Fn.IsComplete() {
					return true
				}
			case *ast.GetterElem:
				if !elem.Fn.IsComplete() {
					return true
				}
			case *ast.SetterElem:
				if !elem.Fn.IsCompleteExceptReturn() {
					return true
				}
			}
		}
	}
	return false
}

// overloadArm is one collected arm of an overload set (PR6): a top-level FuncDecl's
// raw inferred type alongside the decl itself, which phase 3 records per-arm Info on.
type overloadArm struct {
	decl *ast.FuncDecl
	t    soltype.Type // the arm's RAW (variable-carrying) inferred FuncType
}

// componentBinding tracks the in-flight state of one value binding while its
// strongly connected component is inferred.
type componentBinding struct {
	v       *soltype.TypeVarType    // this binding's fresh var; every definition of this name is constrained <: it
	sources []provenance.Provenance // every contributing decl, in source order (primary + overload/duplicate arms)
	// primary is the first successfully-inferred decl under this key — read in phase
	// 3 to recover a VarDecl's Pattern (or a single FuncDecl's Name) for Info
	// recording, and (via isVarDecl) to tell an overload arm from a duplicate.
	primary ast.Decl
	// infoNode is the AST node phase 3 records the binding's generalized display type
	// on, for Info and go-to-definition. It is the binding's own name-bearing node: a
	// VarDecl's pattern, a FuncDecl's name, or — for a top-level destructuring — the
	// individual pattern leaf this key binds, e.g. the `a` IdentPat of `val [a, b] = …`
	// (M4 E3). A destructuring records per leaf rather than on the whole decl pattern,
	// which its sibling leaf keys share.
	infoNode ast.Node
	bound    bool // a definition was inferred and constrained
	// isVarDecl reports whether the primary decl is a VarDecl, i.e. a `val` or a `var`
	// rather than a function. It is NOT the `var`-vs-`val` distinction — that is kind.
	isVarDecl bool
	kind      ast.VariableKind // PR8: the primary definition's kind — VarKind ⇒ reassignable
	// mut marks a definition written `mut`, which lets the binding mutate what it owns.
	mut bool
	// recovered marks that a contributing definition was WHOLLY the ErrorType recovery
	// sentinel (e.g. `val a = <unknown ident>`). ErrorType absorbs in constrain, so it
	// leaves no bound on the binding var; phase 3 uses this to recover the binding AS
	// ErrorType rather than freezing an unbound var to `never` (which would cascade
	// `<: never` at every later use). See PR8 / inferComponent phase 3.
	recovered bool
	// arms collects every top-level FuncDecl under this key (PR6). len <= 1 is an
	// ordinary function (or a non-function binding, len == 0); len > 1 is an overload
	// set, bound as a multi-scheme ValueBinding in phase 3. arms[i] lines up with the
	// FuncDecl's entry in sources.
	arms []overloadArm
	// initVars is the range of ids of the variables the binding's initializer minted.
	initVars varRange
	// weak marks a `val` or `var` whose variables are weak. A declaration weakAtDecl reports
	// is weak from the start. Its binding var and initializer are inferred at the
	// component's own level, so the variables they carry are weak. A relaxed binding is weak
	// once lowerStoringVars moves one of its variables to that level. Every function that
	// reads the binding shares its weak variables, and no later component quantifies them.
	weak bool
	// relaxed marks a `val` that relaxes reports. Phase 3 decides which of its variables
	// are weak.
	relaxed bool
	// weakReads lists the reads the binding's definitions make that c.weakReads lists.
	weakReads []*ast.IdentExpr
	// signatureBound marks a binding whose type its functions' signatures give, built
	// without their bodies: a key dep_graph.DepGraph.IsSignatureBound reports, or an
	// overload set whose arms are all fully annotated. b.arms then holds those signature
	// types. A reference WITHIN the component, such as a recursive call or a value
	// capture, resolves against the whole set rather than against a single first-arm var.
	// An overload set with any un-annotated arm has no signature to build without
	// inferring the body, so it stays on the group-var path, where fuseOverloadArms
	// records the whole set as one lower bound on that var. See annotatedOverloadArms.
	signatureBound bool
	// bodiesAtBodyKey marks a signature-bound binding whose bodies are checked at the
	// graph's body key for it, in a later component, rather than in phase 2 of this one.
	// dep_graph.DepGraph.IsSignatureBound decides it.
	bodiesAtBodyKey bool
}

// identVarDecl returns the `val` or `var` declaration that binds key with a plain identifier
// pattern, or nil when no such declaration binds it.
func identVarDecl(g *dep_graph.DepGraph, key dep_graph.BindingKey) *ast.VarDecl {
	for _, d := range g.GetDecls(key) {
		if vd, ok := d.(*ast.VarDecl); ok {
			if _, isIdent := vd.Pattern.(*ast.IdentPat); isIdent {
				return vd
			}
		}
	}
	return nil
}

// inferComponent infers one strongly connected component — a group of
// mutually-recursive (or, in the singleton case, independent) top-level bindings
// — and binds each name in scope. It follows the spike's LetRecGroup discipline
// with NO placeholder/patching phase (the single biggest simplification the
// simple-sub bridge buys over the old checker's two-phase
// placeholder/definition pass):
//
//  1. give every VALUE binding in the component a fresh var at lvl+1 and define
//     it in scope BEFORE any body is inferred, so a mutually-recursive reference
//     resolves through the var;
//  2. bind every non-value key in the component — each class and enum identity, each
//     class's type parameters, and each enum and alias body — so a body inferred in
//     step 3 resolves any type name the component declares;
//  3. infer each declaration's definition at lvl+1 and constrain it <: its var;
//  4. rebind each name to the coalesced MONOMORPHIC type of its var.
//
// Step 2 runs before step 3 because a component can mix the two sorts. A class member
// body creates a value dependency, so `type:A` and `value:B` land in one component when
// A's body calls B and B's field names `A<T>`. Inferring B's body first would leave the
// name A unbound at the point B reads it.
//
// M2 does NOT generalize (M1 ships no schemes): step 3 freezes each binding at
// its coalesced monomorphic type rather than wrapping it in a PolyScheme. The
// generalization that turns these into reusable polymorphic bindings — the <T0>
// rendering — is M3. M2's contribution is correct ordering and recursive
// resolution.
func (c *checker) inferComponent(
	scope *Scope, lvl int, module *ast.Module, g *dep_graph.DepGraph,
	component []dep_graph.BindingKey, handled set.Set[ast.Decl],
	destructured map[*ast.VarDecl]*moduleDestructure,
) {
	inner := lvl + 1

	// An overloaded function in a mutually-recursive group must annotate its parameters,
	// since the fixed point tells its arms apart by their domains. See
	// checkOverloadAnnotations for what a set that fails this infers instead.
	rejected := c.checkOverloadAnnotations(g, component)

	// Phase 1: a fresh var per value binding, all defined before any body so a
	// mutually-recursive reference resolves through the var. M2 only infers value
	// bindings; type-sort keys are handled (as unsupported) after the value walk.
	bindings := make(map[dep_graph.BindingKey]*componentBinding, len(component))
	var sigKeys []signatureKey
	for _, key := range component {
		if key.Kind() != dep_graph.DepKindValue {
			continue
		}
		// A signature-bound key and a fully annotated overload set are both bound from their
		// signatures alone. A reference within the component then resolves against every
		// arm through resolveOverload, so a recursive call picks an arm and gets that arm's
		// own return type. That is sharper than what the fused lower bound below derives. An
		// overload set with any un-annotated arm cannot be built without its bodies, so it
		// takes the fused path instead.
		atBodyKey := g.IsSignatureBound(key)
		armDecls := annotatedOverloadArms(g, key)
		if atBodyKey {
			armDecls = funcOnlyDecls(g, key)
		}
		if armDecls != nil {
			// The signatures are built once every type the component declares is bound,
			// since a signature can name a class whose type key shares this component. Until
			// then the name binds to a placeholder var, which bindFromSignatures bounds by the
			// signature, so a `typeof` that a type in the component reads finds the name.
			sortArmDecls(module, armDecls)
			placeholder := c.freshAt(inner)
			bindings[key] = &componentBinding{v: placeholder, bound: true, signatureBound: true, bodiesAtBodyKey: atBodyKey}
			sigKeys = append(sigKeys, signatureKey{key: key, decls: armDecls})
			scope.defineValue(key.Name(), ValueBinding{Schemes: []TypeScheme{monoScheme(placeholder)}})
			continue
		}
		// A weak binding's var sits at lvl with the variables its initializer mints, so
		// no component's generalization at lvl quantifies it, this one's included.
		weak, relaxed := false, false
		if vd := keyVarDecl(g, key); vd != nil {
			weak, relaxed = weakAtDecl(vd), relaxes(vd)
		}
		vLvl := inner
		if weak {
			vLvl = lvl
		}
		v := c.freshAt(vLvl)
		if weak {
			c.weakBindingVars.Add(v)
		}
		if c.pendingBindingVars == nil {
			c.pendingBindingVars = set.NewSet[*soltype.TypeVarType]()
		}
		c.pendingBindingVars.Add(v)
		bindings[key] = &componentBinding{v: v, weak: weak, relaxed: relaxed}
		// Pre-bind the binding var as a MonoScheme so a mutually-recursive reference
		// resolves through the var itself (instantiate returns it unchanged) before
		// generalization happens in phase 3. A `val mut` declaration pre-binds as mutable,
		// so a closure in its own initializer may write the value the binding owns.
		pre := ValueBinding{Schemes: []TypeScheme{monoScheme(v)}}
		if vd := identVarDecl(g, key); vd != nil {
			pre.Mut = isMutableIdentPat(vd.Pattern)
			pre.Sources = []provenance.Provenance{&ast.NodeProvenance{Node: vd}}
		}
		scope.defineValue(key.Name(), pre)
	}
	// Every binding var in the component now exists, so a namespace holding these
	// members can answer for them. Two functions in one namespace calling each other
	// land in one component, and each body reads the other through `Foo.member`
	// while both are still being inferred.

	// Pre-bind every nominal identity in this component — each class handle and each enum
	// union type — before any enum body resolves a variant parameter, so a group of
	// mutually-recursive classes AND enums resolves each other. A class's variant-holding
	// enum and an enum's field-holding class land in one type-key SCC component; binding
	// all their identities first lets `enum Json { Arr(items: JsonArray) }` /
	// `class JsonArray { head: Json }` each resolve the sibling.
	//
	//   - A class is pre-bound to its nominal identity (M5 B2) and left for its value key,
	//     which infers the body and marks the decl handled. Leaving it unhandled here lets
	//     the reconciliation pass find it through that key.
	//   - An enum is pre-bound to its union type (preBindEnum) and marked handled, then
	//     completed by inferEnumBody once every sibling is bound; its value key is then a
	//     no-op whose pre-bound value var is retracted in phase 3.
	var enumShells []*enumShell
	var aliasShells []*aliasShell
	var interfaceShells []*interfaceShell
	var classDecls []*ast.ClassDecl
	var classNamespaces []string
	for _, key := range component {
		if _, isValue := bindings[key]; isValue {
			continue
		}
		// Every `interface Point` in the module shares one type key, so the group is
		// collected here and pre-bound once. The bound type is their merged member
		// list, which is what makes declaration merging a property of the binding
		// rather than of any one declaration.
		var interfaceDecls []*ast.InterfaceDecl
		for _, d := range g.GetDecls(key) {
			if handled.Contains(d) {
				continue
			}
			switch decl := d.(type) {
			case *ast.EnumDecl:
				enumShells = append(enumShells, c.preBindEnum(c.lookupScope(scope, decl), inner, decl, g.GetNamespace(key)))
				handled.Add(d)
			case *ast.ClassDecl:
				// A type-key component is the SCC condensation of mutually-recursive classes,
				// so registering every class's type binding and empty ClassDef here lets a
				// sibling resolve a forward reference — `class A { b: B }` / `class B { a: A }`.
				// The returned handle and def are discarded here; inferClassDecl reuses them,
				// keyed by the same qualified name the shared namespace reconstructs. The
				// class's type parameters are resolved in the loop below, once every sibling
				// identity in the component is registered.
				c.getOrCreateClass(scope, decl, g.GetNamespace(key))
				classDecls = append(classDecls, decl)
				classNamespaces = append(classNamespaces, g.GetNamespace(key))
			case *ast.TypeDecl:
				// A `type X = Body` alias infers at its type key and is marked handled, so its
				// value key is a no-op. preBindAlias registers the alias identity and binds its
				// name; inferAliasBody resolves the body below, once every sibling identity in
				// the component is bound. Pre-binding the identity first lets a self or mutual
				// reference — `type List<T> = {tail: List<T> | Null}`, or a mutual `type A =
				// {b: B}` / `type B = {a: A}` pair — find its target already bound.
				// preBindAlias returns nil for a reserved built-in name it rejected, which is not
				// bound and has no body to resolve, so skip appending it.
				if sh := c.preBindAlias(c.lookupScope(scope, decl), inner, decl, g.GetNamespace(key)); sh != nil {
					aliasShells = append(aliasShells, sh)
				}
				handled.Add(d)
			case *ast.InterfaceDecl:
				// An interface binds at its type key like an alias, so its value key is
				// a no-op. The group is pre-bound after this loop, once every
				// declaration of the name is collected.
				if decl.Name != nil && decl.Name.Name != "" {
					interfaceDecls = append(interfaceDecls, decl)
				}
				handled.Add(d)
			}
		}
		if len(interfaceDecls) > 0 {
			// One type key holding both an interface and a declaration of another kind
			// means one name was declared twice in ways that cannot merge. Binding the
			// interface here would overwrite the alias registry entry and the type
			// binding the other kind made, so report and leave that binding in place.
			if other, clash := nonInterfaceTypeDecl(g.GetDecls(key)); clash {
				c.report(&ConflictingTypeDeclarationError{
					Name: interfaceDecls[0].Name.Name,
					span: other.Span(),
				})
			} else {
				interfaceShells = append(interfaceShells, c.preBindInterface(
					c.lookupScope(scope, interfaceDecls[0]), inner, interfaceDecls, g.GetNamespace(key)))
			}
		}
	}
	// The loops below run while sibling alias and enum bodies are still nil, so a bound check
	// inside them is queued rather than run against a half-built sibling. Do not convert this
	// to a defer, because a check queued after runDeferredArgBounds would never be replayed.
	c.deferArgBounds = true
	// Every alias and interface body below resolves while some sibling's Body is still nil and
	// before checkProductive and markPhantomParams mark any of them, so a union over a reference
	// to one keeps every member it wrote. The window closes once the marks are set.
	prevBuilding := c.ctx.buildingAliases
	building := set.NewSet[string]()
	for _, sh := range aliasShells {
		building.Add(sh.qname)
	}
	for _, sh := range interfaceShells {
		building.Add(sh.qname)
	}
	c.ctx.buildingAliases = building
	// Resolve each class's type parameters now that every class, enum, and alias identity in
	// the component is registered, so a bound naming a sibling resolves. A class body waits
	// for the class's value key, but the parameter list a reference reads — the defaults it
	// fills omitted arguments from and the bounds its arguments are checked against — is
	// final from here on.
	for i, decl := range classDecls {
		c.preBindClassTypeParams(c.lookupScope(scope, decl), inner, decl, classNamespaces[i])
	}
	// Every enum body resolves its variant parameters against the fully pre-bound
	// identities above, so a parameter naming a sibling enum or class resolves.
	for _, sh := range enumShells {
		c.inferEnumBody(sh)
	}
	// Each alias body resolves after every alias, enum, and class identity in the component
	// is bound, so a body naming a sibling type — or the alias itself — resolves.
	for _, sh := range aliasShells {
		c.inferAliasBody(sh)
	}
	// Each interface's members resolve last, so an `extends` target declared as an
	// alias or a class in this component is already filled.
	for _, sh := range interfaceShells {
		c.inferInterfaceBody(sh)
	}
	c.deferArgBounds = false
	// Every body in the component is resolved, so the alias reference graph the productivity
	// check and the phantom-parameter fixed point read is complete. Both run before any
	// constraint reaches an alias in the component, which is what lets constrain trust the marks
	// they leave on each AliasDef.
	c.checkProductive(aliasShells)
	markPhantomParams(aliasShells)
	c.reportPhantomParams(aliasShells)
	c.ctx.buildingAliases = prevBuilding
	// The deferred bound comparisons run last, after the marks are in place. Each one goes
	// through constrain, which interns an alias operand's canonical identity, and internAlias
	// drops the arguments of phantom parameters when it renders that key. Interning a reference
	// before its alias is marked would key it under its full arguments and keep that
	// representative for the rest of the run, so the same type could hold two identities.
	c.runDeferredArgBounds()
	// Build each class's member signatures at its type key. A class whose method reads
	// `self.b.n` depends only on the type key of `b`'s class, so that class's value key,
	// where the member bodies are walked, can come later. Its fields and member stubs have
	// to be on its ClassDef by the time any such body reads them.
	for i, decl := range classDecls {
		c.buildClassSigs(c.lookupScope(scope, decl), inner, decl, classNamespaces[i])
	}
	for _, sk := range sigKeys {
		c.bindFromSignatures(scope, inner, g, sk, bindings[sk.key], handled)
	}

	// Non-value keys such as type aliases are outside the M2 subset. Report each remaining
	// contributing decl once as unsupported, skipping any already handled by a value key. A
	// class or enum contributes both a value and a type key for the same decl, so one of the
	// two keys is handled here and the other elsewhere.
	//
	// A class's type key is left to its value key, which infers the class and registers both
	// the instance type and the constructor together (M5 B1). Its type key only pre-binds the
	// nominal identity for recursion; reporting it as unsupported would mis-report the class
	// and mark the decl handled, blocking the value key. So a class type key skips without
	// marking handled and the value key does the work.
	//
	// An enum inverts the split (M5 D-Enum): its type key infers the whole enum — the union
	// type binding and the variant-constructor namespace — and marks the decl handled, so its
	// value key becomes a no-op and nothing of it remains to report here.
	for _, key := range component {
		if _, isValue := bindings[key]; isValue {
			continue
		}
		for _, d := range g.GetDecls(key) {
			if handled.Contains(d) {
				continue
			}
			if _, ok := d.(*ast.ClassDecl); ok {
				continue
			}
			handled.Add(d)
			c.reportUnsupported(d)
		}
	}

	// A body reads a class's name through the class's binding var. inferClassBodies
	// constrains the class value into the var once the class's constructors are inferred,
	// so a body inferred before that reads an unbound var. A constraint recorded through
	// it is checked late, and an error it raises is blamed on the class declaration rather
	// than on the expression that read the name. The class's statics carry their signatures
	// already, so a read such as `Foo.add` resolves against them until the var is bound.
	prevClasses, prevClassOf := c.componentClasses, c.componentClassOf
	c.componentClasses = map[*soltype.TypeVarType]*componentClass{}
	c.componentClassOf = map[*ast.ClassDecl]*componentClass{}
	valueKeys := 0
	for _, key := range component {
		if _, isValue := bindings[key]; isValue {
			valueKeys++
		}
	}
	for _, key := range component {
		b, isValue := bindings[key]
		if !isValue {
			continue
		}
		// The var stands for the first declaration under the key. Phase 2 reports any other
		// as a duplicate.
		for _, d := range g.GetDecls(key) {
			if handled.Contains(d) {
				continue
			}
			if decl, isClass := d.(*ast.ClassDecl); isClass {
				sigs := c.classSigsOf(c.lookupScope(scope, decl), inner, decl, g.GetNamespace(key))
				class := &componentClass{static: sigs.def.Static, v: b.v, alone: valueKeys == 1}
				c.componentClasses[b.v] = class
				c.componentClassOf[decl] = class
			}
			break
		}
	}
	defer func() {
		c.componentClasses, c.componentClassOf = prevClasses, prevClassOf
	}()

	// Phase 2: infer each declaration's definition and constrain it <: its var.
	//
	// Each key's namespace is set for the whole of its inference, so a bare type
	// name in a `fn` signature or a `val` annotation probes its own namespace's
	// sibling the way a class body does. In a merged group that probe is the only
	// way a bare `Int32Array` written in `std:typed_arrays` reaches the class,
	// because the scope keys it `std__typed_arrays.Int32Array`. A class value key
	// overrides the namespace for its own body and puts it back on exit.
	prevNS := c.classNamespace
	for _, key := range component {
		c.classNamespace = g.GetNamespace(key)
		// Each top-level binding is its own named-lifetime scope, mirroring inferFunc.
		// Two declarations that both write `&'a` get independent lifetimes rather than
		// sharing one through a stale map. A function decl re-clears this inside inferFunc.
		c.namedLifetimes = nil
		if key.Kind() == dep_graph.DepKindBody {
			c.checkSignatureBoundBodies(scope, inner, module, g, key)
			continue
		}
		b, isValue := bindings[key]
		if !isValue {
			continue // non-value keys handled above
		}
		if b.bodiesAtBodyKey {
			continue
		}
		if b.signatureBound {
			// The schemes are already bound in scope from phase 1, so phase 2 does not
			// re-bind them; it re-infers each arm with its body. inferFunc re-derives the
			// signature and checks the body against the return annotation. Phase 1 discarded
			// its signature errors under a probe, so this pass is the single reporter of BOTH
			// the signature and the body errors. The body sees the whole overload set, so a
			// recursive call resolves through resolveOverload against every arm.
			for _, arm := range b.arms {
				handled.Add(arm.decl)
				b.sources = append(b.sources, &ast.NodeProvenance{Node: arm.decl})
				c.inferFunc(c.lookupScope(scope, arm.decl), inner, arm.decl.FuncSig, arm.decl.Body, arm.decl, true, false)
			}
			continue
		}
		// An overload set reaches the binding var as ONE lower bound, the intersection of
		// its arms, recorded after every arm is inferred. See fuseOverloadArms. A set the
		// annotation gate rejected does not fuse: it degrades to its first arm, which is
		// the recovery phase 3 binds it at.
		fused := len(funcOnlyDecls(g, key)) > 1 && !rejected.Contains(key)
		for _, d := range g.GetDecls(key) {
			// M4 E3: a top-level destructuring `val [a, b] = …` / `val {x, y} = …`
			// registers one decl under one leaf key per bound name. Bind it per key it
			// appears under, before the handled-dedup that gates ordinary decls, so a
			// destructuring decl sharing a name with another decl still binds its other
			// leaves and the collision reports as a duplicate rather than as an
			// unsupported pattern.
			if vd := asDestructureDecl(d); vd != nil {
				c.bindModuleDestructureLeaf(c.lookupScope(scope, vd), declLevel(vd, lvl), vd, g, key, b, handled, destructured)
				continue
			}
			if handled.Contains(d) {
				// Already inferred under another key this decl registers under, e.g. a
				// class contributing both a value and a type key. Skipping avoids
				// re-inferring and re-reporting it.
				continue
			}
			handled.Add(d)
			// A class decl is keyed by its dep_graph-qualified name, so pass the key's
			// namespace down for inferClassDecl to reconstruct it. Every other decl
			// kind ignores it.
			firstVar := c.ctx.varCounter
			firstRead := len(c.weakReads)
			t, src, ok := c.inferDeclDef(c.lookupScope(scope, d), declLevel(d, lvl), d, g.GetNamespace(key))
			b.weakReads = append(b.weakReads, c.weakReads[firstRead:]...)
			if !ok {
				continue
			}
			if !b.bound {
				b.initVars = varRange{from: firstVar, to: c.ctx.varCounter}
			}
			// Accumulate every contributing decl's provenance in encounter order: the
			// primary, every overload arm, and every decl later rejected as a duplicate.
			// This append is unconditional, so a duplicate lands here even though it is NOT
			// added to arms. b.sources can therefore DESYNC from arms when a duplicate
			// interleaves: `fn f; val f; fn f` yields sources [fn, val, fn] against arms
			// [fn, fn]. So do NOT index b.sources by arm position. Today only Sources[0],
			// the primary decl, is ever read, by bindingDecl; phase 3's overload branch
			// rebuilds its per-scheme sources from arms rather than from this list. The full
			// list is kept only for a future multi-target go-to-definition that wants to
			// reach every contributing decl, duplicates included.
			b.sources = append(b.sources, src)
			// PR8: a definition that is wholly the ErrorType recovery sentinel leaves no
			// bound on the binding var (ErrorType absorbs in constrain). Remember it so
			// phase 3 can recover the binding as ErrorType instead of `never`.
			if _, isErr := t.(*soltype.ErrorType); isErr {
				b.recovered = true
			}
			fd, isFunc := d.(*ast.FuncDecl)
			if !b.bound {
				// An overload set's lower bound is the fusion of every arm, so the first arm
				// is collected here and constrained after the loop rather than on its own.
				// inferClassBodies already put a component class's value into its var, so the
				// class's own member bodies could read it.
				if !fused && c.boundClassValue(d) == nil {
					c.constrain(d, t, b.v)
				}
				b.primary = d
				b.bound = true
				vd, isVarDecl := d.(*ast.VarDecl)
				b.isVarDecl = isVarDecl
				// Record where phase 3 stamps the display type: a `val`/`var` on its
				// pattern, a `fn` on its name. A destructuring leaf overrides this with its
				// own leaf node in bindModuleDestructureLeaf.
				if isVarDecl {
					b.infoNode = vd.Pattern
				} else if isFunc {
					b.infoNode = fd.Name
				}
				// PR8: carry the decl's kind so phase 3 can gate reassignment — a top-level
				// `var` is reassignable (e.g. from a function body that closes over it);
				// a `val`/`fn` is not. A FuncDecl leaves kind at its ValKind zero value.
				if isVarDecl {
					b.kind = vd.Kind
					b.mut = isMutableIdentPat(vd.Pattern)
					// M4 B3: an un-annotated `var` widens at coalesce time, so its literal
					// initializer reads back as the primitive (`var a = 5` ⇒ number) and a
					// later reassignment of the same primitive checks. An annotated `var`
					// adopts its annotation, which needs no widening.
					if vd.Kind == ast.VarKind && vd.TypeAnn == nil {
						b.v.Widenable = true
					}
				}
				// PR6: when the primary decl is a function, record it as the first arm. If
				// more FuncDecls follow under this name it becomes an overload set; otherwise
				// it stays a lone function.
				if isFunc {
					b.arms = append(b.arms, overloadArm{decl: fd, t: t})
				}
				continue
			}
			// Past the first decl, the binding already has its primary definition. PR6
			// treats a repeated FuncDecl as another overload arm. It was already inferred
			// independently above, so collect it and let phase 3 bind the full set as a
			// multi-scheme overload binding. Every other repeat keeps the first decl and
			// reports a duplicate — a second `val`/`var`, or a FuncDecl colliding with a
			// variable binding, since a value cannot be overloaded.
			if isFunc && !b.isVarDecl {
				b.arms = append(b.arms, overloadArm{decl: fd, t: t})
				continue
			}
			c.report(&DuplicateDeclarationError{
				Decl:     d,
				Previous: b.primary,
				Name:     key.Name(),
			})
		}
		if fused {
			// Sort before fusing, not only in phase 3. The fused bound is what an
			// in-component recursive call is checked against, and specificityOrder settles a
			// tie by position in the list it is handed, so an unsorted fusion would resolve
			// such a call against a different arm order than the exported binding uses.
			sortArms(module, b.arms)
			c.fuseOverloadArms(b)
		}
	}
	c.classNamespace = prevNS

	// Every declaration in the component has been inferred, so every bound a class member's
	// type will get is in. Run each waiting class's finish step, in component order. finish is
	// what coalesces the class's members, through freezeClassBody in inferClassDecl.
	finished := set.NewSet[*componentClass]()
	for _, key := range component {
		for _, d := range g.GetDecls(key) {
			decl, isClass := d.(*ast.ClassDecl)
			if !isClass {
				continue
			}
			if class, inComponent := c.componentClassOf[decl]; inComponent && class.finish != nil && !finished.Contains(class) {
				finished.Add(class)
				class.finish()
			}
		}
	}

	// Every definition in the component has been constrained into its binding var, which is what
	// closes a recursive cycle, so coalescing a return type now yields the μ-knot that cycle
	// implies. Report each function in the component whose return type no finite value inhabits.
	c.checkCanReturn()
	// Every call in the component has constrained the functions passed to it, so a callback's
	// receiver has every lower bound it will get.
	c.checkPendingRecvReads()
	// The same holds for a value mutated through an immutable binding before its type was
	// known.
	c.checkPendingMutations()
	// Every subtype check in the component has recorded what its sub required of a super
	// signature's quantified lifetimes, so a requirement the signature's caller cannot be
	// held to is reported now.
	c.checkRigidLifetimes()
	c.checkCallOnlyParams()
	c.settleTentativeFuncEscapes()

	// Every definition in the component is inferred, so a relaxed binding's type has every
	// bound its initializer gives it. The variables a value of that type can store move to
	// lvl before any binding of the component generalizes, so none of them quantifies one.
	for _, key := range component {
		if b, isValue := bindings[key]; isValue && b.relaxed && b.bound && c.lowerStoringVars(b.v, lvl) {
			b.weak = true
		}
	}

	// Phase 3: rebind each value name to its coalesced monomorphic type. A binding
	// whose declarations all failed to produce a definition (missing initializer,
	// destructuring, unsupported kind) is removed rather than left as a `never`
	// placeholder, matching PR-2: a later reference to it is then a genuine
	// unknown-identifier error instead of resolving to a stray binding.
	//
	// generalized holds the scheme each binding that is not an overload set generalized to.
	generalized := map[dep_graph.BindingKey]TypeScheme{}
	for _, key := range component {
		b, isValue := bindings[key]
		if !isValue {
			continue
		}
		if !b.bound {
			scope.removeValue(key.Name())
			continue
		}
		// A PR6 overload set is a name with more than one FuncDecl arm.
		//
		// Binding a set takes four steps, each detailed at its block below:
		//
		//  1. sort the arms into source-position order;
		//  2. reject any two arms with indistinguishable parameter types;
		//  3. generalize each arm into its own scheme and record its display type for Info;
		//  4. bind the name to the multi-scheme overload set that b.IsOverloaded() detects.
		//
		// Sources is built from the arms here rather than from b.sources, so Schemes[i],
		// the arm at arms[i], and Sources[i] all line up. b.sources also carries any
		// rejected duplicate-declaration decls, which would desync the per-scheme index
		// that a multi-target go-to-definition relies on.
		if len(b.arms) > 1 && !rejected.Contains(key) {
			// A signature-bound set was already sorted in phase 1, so this stable re-sort is
			// a no-op for it. It also orders the ordinary group-var path's arms the same way.
			sortArms(module, b.arms)
			// An overload set compiles to a single runtime function that dispatches on
			// argument types, so two arms accepting exactly the same arguments cannot be told
			// apart at codegen. Report a DuplicateOverloadError on each such arm, pointing at
			// the earlier arm it duplicates. The set is still bound below, a best-effort
			// recovery so later references and value-position use still resolve.
			for i := range b.arms {
				fi, ok := b.arms[i].t.(*soltype.FuncType)
				if !ok {
					continue
				}
				for j := range i {
					fj, ok := b.arms[j].t.(*soltype.FuncType)
					if !ok {
						continue
					}
					if equallySpecific(fj, fi) {
						c.report(&DuplicateOverloadError{
							Decl:     b.arms[i].decl,
							Previous: b.arms[j].decl,
							Name:     key.Name(),
						})
						break
					}
				}
			}
			schemes := make([]TypeScheme, len(b.arms))
			srcs := make([]provenance.Provenance, len(b.arms))
			for i, arm := range b.arms {
				sc := c.generalize(arm.t, lvl)
				schemes[i] = sc
				srcs[i] = &ast.NodeProvenance{Node: arm.decl}
				if arm.decl.Name != nil {
					c.recordType(arm.decl.Name, schemeType(sc))
				}
			}
			scope.defineValue(key.Name(), ValueBinding{Schemes: schemes, Sources: srcs, ModuleLevel: true})
			continue
		}
		// A lone function bound from its signature generalizes that signature. Its body
		// adds nothing to the binding, so the binding reads no weak binding either.
		if b.signatureBound {
			arm := b.arms[0]
			sc := c.generalize(arm.t, lvl)
			if arm.decl.Name != nil {
				c.recordType(arm.decl.Name, schemeType(sc))
			}
			srcs := []provenance.Provenance{&ast.NodeProvenance{Node: arm.decl}}
			scope.defineValue(key.Name(), ValueBinding{Schemes: []TypeScheme{sc}, Sources: srcs, ModuleLevel: true})
			continue
		}
		// Generalize the binding var at the component's level (was: coalesce to a
		// monotype). Every variable at Level > lvl becomes a quantified type
		// parameter, captured outer variables do not — turning M2's monomorphic
		// freeze into real let-polymorphism (PR1).
		//
		// PR8: a binding whose definition was wholly the ErrorType sentinel left its
		// binding var with no bound (ErrorType absorbs in constrain), so generalizing it
		// would freeze the binding to `never` and cascade `<: never` at every later use
		// (a reassignment, a call arg, …). Recover it AS the error sentinel instead,
		// matching the body-level path (inferVarDecl) and keeping downstream uses
		// absorbing. Guarded by an empty binding var so a binding that ALSO picked up a
		// real type (a recovered overload arm alongside a good one) still generalizes.
		//
		// A weak binding's var and every variable its initializer minted sit at lvl, so
		// generalizing it quantifies nothing and every reader shares its variables.
		var scheme TypeScheme
		if b.recovered && len(b.v.LowerBounds) == 0 {
			scheme = &MonoScheme{Ty: &soltype.ErrorType{}}
		} else {
			scheme = c.generalize(b.v, lvl)
		}
		generalized[key] = scheme
		scope.defineValue(key.Name(), ValueBinding{Schemes: []TypeScheme{scheme}, Sources: b.sources, Kind: b.kind, Mut: b.mut, ModuleLevel: true, Weak: b.weak})
		// Record the binding's final (coalesced) DISPLAY type in Info on infoNode, so
		// it is queryable even for a `val` in a recursive group (where coalescing at
		// definition time would have frozen it to `never`). infoNode is the binding's
		// name-bearing node — a VarDecl's pattern, a FuncDecl's name, or a destructuring
		// leaf — so a top-level `fn` is queryable through Info exactly like a `val`.
		//
		// NOTE: for a GENERALIZED binding this display type RETAINS its quantified
		// type-parameter variables (it is not var-free), so consumers must render it
		// with renderScheme, the canonical renderer. renderScheme threads the lifetime
		// outlives bounds through soltype.PrintAsSchemeWith. Plain soltype.Print renders
		// the retained vars as the raw `t{ID}` debug form, and plain soltype.PrintAsScheme
		// omits the lifetime bounds, so a join lifetime would lose its `'a: 'c` linkage.
		display := schemeType(scheme)
		if b.infoNode != nil {
			c.recordType(b.infoNode, display)
		}
		if b.weak {
			c.noteWeakBinding(b, key.Name(), scheme)
		} else {
			c.noteWeakReader(b, scheme, lvl)
		}
	}
	// Every weak binding of the component is noted now, so the check also finds a parameter
	// that flows into a weak binding of the same component.
	for _, key := range component {
		b, isValue := bindings[key]
		if !isValue {
			continue
		}
		c.pendingBindingVars.Remove(b.v)
		sc, isPoly := generalized[key].(*PolyScheme)
		if !isPoly || b.weak {
			continue
		}
		fallback := b.infoNode
		if fallback == nil {
			fallback = b.primary
		}
		site := inflowSite{t: b.v, name: key.Name(), reads: b.weakReads, fallback: fallback, lvl: lvl}
		// The binding's display type was sealed before the check dropped its weak upper
		// bounds, so it is sealed again once the module is inferred.
		if c.checkWeakInflow(site) && !slices.ContainsFunc(c.weakReaders, func(r weakReader) bool { return r.scheme == sc }) {
			c.weakReaders = append(c.weakReaders, weakReader{scheme: sc, infoNode: b.infoNode})
		}
	}
}

// moduleDestructure memoizes a top-level destructuring decl's typed pattern (M4
// E3). dep_graph fans one `val {x, y} = …` across one component per bound name, so
// every leaf key points at the same decl. The pattern must be typed and bound only
// ONCE — typing the initializer or re-binding the pattern per leaf would re-report
// its errors and duplicate work — so the first leaf key whose component is processed
// in topological order types it and stores the result here, keyed by the decl. Every
// later leaf key reuses this memo and only constrains its own projected type into its
// binding var. There is nothing special about which leaf is "first"; the memo just
// makes whichever one runs first the single typing site.
//
// leaves maps each bound name to that projection plus its pattern leaf node. ok is
// false when the decl had no initializer, in which case MissingInitializerError was
// already reported. recovered marks an initializer that fell back to the ErrorType
// sentinel, so each leaf recovers AS the sentinel rather than freezing to `never`.
type moduleDestructure struct {
	leaves map[string]destructureLeaf
	// initVars is the range of ids of the variables minted while the initializer was typed
	// and the pattern bound.
	initVars  varRange
	recovered bool
	ok        bool
}

// destructureLeaf is one bound leaf of a memoized destructuring pattern: its
// projected type and the pattern leaf node it was bound from.
type destructureLeaf struct {
	t    soltype.Type
	node ast.Node
}

// asDestructureDecl returns d as a destructuring VarDecl, a top-level `val`/`var`
// whose pattern is not a plain IdentPat, or nil when d is not one. dep_graph
// registers such a decl under one value key per bound name, and phase 2 binds each
// leaf under the key it appears. Detecting it per decl rather than per key lets a
// destructuring decl that shares a key with another decl bind its leaves and report
// the collision as a duplicate.
func asDestructureDecl(d ast.Decl) *ast.VarDecl {
	vd, ok := d.(*ast.VarDecl)
	if !ok || vd.Pattern == nil {
		return nil
	}
	if _, named := varName(vd); named {
		return nil // a plain IdentPat `val x = …` takes the ordinary path
	}
	return vd
}

// bindModuleDestructureLeaf binds one leaf of a top-level destructuring decl into
// its pre-bound binding var (M4 E3). destructurePattern types the decl's pattern
// once and memoizes it. This call looks up THIS key's projected leaf type and
// constrains it into b.v, so phase 3 generalizes the leaf independently. `key` is
// this leaf's binding key. Its bound name is the key name minus the decl's namespace
// prefix, matching the name dep_graph registered the leaf under.
func (c *checker) bindModuleDestructureLeaf(
	scope *Scope, lvl int, d *ast.VarDecl, g *dep_graph.DepGraph,
	key dep_graph.BindingKey, b *componentBinding, handled set.Set[ast.Decl],
	destructured map[*ast.VarDecl]*moduleDestructure,
) {
	md := c.destructurePattern(scope, lvl, d, handled, destructured)
	if !md.ok {
		return // no initializer, so the leaf stays unbound and is removed in phase 3
	}
	leaf, found := md.leaves[leafName(g, key)]
	if !found {
		// The pattern bound no leaf for this name, because destructurePattern already
		// reported a field the scrutinee lacks or a wrong tuple arity. Leave the leaf
		// unbound. Phase 3 removes it.
		return
	}
	if b.bound {
		// Another declaration already bound this name. A destructured leaf is neither
		// an overload arm nor a merge, so the collision is a duplicate declaration.
		// Keep the first binding and blame the destructuring decl.
		c.report(&DuplicateDeclarationError{Decl: d, Previous: b.primary, Name: key.Name()})
		return
	}
	c.constrain(d, leaf.t, b.v)
	b.primary = d
	b.infoNode = leaf.node
	b.isVarDecl = true
	b.kind = d.Kind
	b.mut = leafMutable(leaf.node)
	b.initVars = md.initVars
	b.bound = true
	b.sources = append(b.sources, &ast.NodeProvenance{Node: d})
	if md.recovered {
		b.recovered = true
	}
	// M4 B3: an un-annotated `var` leaf widens at coalesce time, so a literal it
	// binds reads back as the primitive and a later reassignment of the same
	// primitive checks. An annotated `var` adopts its annotation, which needs no
	// widening. A `val` leaf is a fixed singleton.
	if d.Kind == ast.VarKind && d.TypeAnn == nil {
		b.v.Widenable = true
	}
}

// destructurePattern types a top-level destructuring decl's initializer and binds
// its pattern ONCE, memoizing the per-leaf projected types so each leaf component
// reuses them (M4 E3). The initializer flows through the shared inferVarDeclInit
// core, so an annotation is honored and a `var` initializer is widened, exactly as
// the body-level path does. The pattern is bound with a collecting emit that records
// each leaf's projection without defining it in scope. Phase 1 already pre-bound
// each leaf name as its binding var, and phase 3 redefines it generalized. The decl
// is added to handled so the reconciliation pass does not report it as an unmodeled
// top-level declaration.
func (c *checker) destructurePattern(
	scope *Scope, lvl int, d *ast.VarDecl, handled set.Set[ast.Decl],
	destructured map[*ast.VarDecl]*moduleDestructure,
) *moduleDestructure {
	if md, done := destructured[d]; done {
		return md
	}
	handled.Add(d)
	md := &moduleDestructure{leaves: map[string]destructureLeaf{}}
	destructured[d] = md
	firstVar := c.ctx.varCounter
	defer func() { md.initVars = varRange{from: firstVar, to: c.ctx.varCounter} }()
	initType, ok := c.inferVarDeclInit(scope, lvl, d, "")
	if !ok {
		return md // MissingInitializerError already reported, so md.ok stays false
	}
	md.ok = true
	_, md.recovered = initType.(*soltype.ErrorType)
	emit := func(_ *Scope, name string, t soltype.Type, node ast.Node) {
		md.leaves[name] = destructureLeaf{t: t, node: node}
	}
	c.bindPatternWith(scope, lvl, d.Pattern, initType, nil, emit, forBinding)
	return md
}

// leafName returns a destructuring leaf key's bound name: the key's qualified name
// with the decl's namespace prefix stripped, the inverse of dep_graph's
// ModuleBindingVisitor.qualifyName. A leaf bound under namespace `A.B` as `x` has
// key name `A.B.x`, so stripping `A.B.` recovers the pattern leaf name `x`.
func leafName(g *dep_graph.DepGraph, key dep_graph.BindingKey) string {
	name := key.Name()
	if ns := g.GetNamespace(key); ns != "" {
		return name[len(ns)+1:]
	}
	return name
}

// fuseOverloadArms records an overload set's arms on its binding var as ONE lower
// bound, the intersection of every arm's type.
//
// A recursive call inside the component records `v <: (args) -> R` as an upper bound on
// the var, and the arrow-decomposition rule in constrain_nf.go settles that against the
// fused bound by weighing the arms together rather than picking one.
//
// The bound serves resolution INSIDE the component only. Phase 3 binds the name from
// b.arms, so the var's coalesced type is never the overload's exported type.
func (c *checker) fuseOverloadArms(b *componentBinding) {
	if len(b.arms) == 0 {
		return // every arm failed to produce a definition
	}
	if len(b.arms) == 1 {
		// Only one arm survived inference, so there is nothing to fuse. Record it on its
		// own, which is what the non-overloaded path would have done.
		c.constrain(b.arms[0].decl, b.arms[0].t, b.v)
		return
	}
	types := make([]soltype.Type, len(b.arms))
	for i, arm := range b.arms {
		types[i] = arm.t
	}
	c.constrain(b.primary, &soltype.IntersectionType{Types: types}, b.v)
}

// checkOverloadAnnotations requires every arm of an overloaded function in a
// mutually-recursive group to annotate its parameters. It returns the keys that failed,
// which phases 2 and 3 degrade to the binding's first arm so a later reference still
// resolves. A singleton component is not gated, since self-recursion resolves against
// the arm the call selects rather than against a fixed point over the group.
//
// The requirement is on DOMAINS, not whole signatures. The arrow-decomposition rule
// tells a fused set's arms apart by which inputs each accepts, so leaving the parameters
// to inference widens every arm onto the same `unknown` and infers nothing useful for
// the group. Return types are outputs the same decomposition infers, which is the
// relaxation this rule is scoped around.
func (c *checker) checkOverloadAnnotations(
	g *dep_graph.DepGraph, component []dep_graph.BindingKey,
) set.Set[dep_graph.BindingKey] {
	rejected := set.NewSet[dep_graph.BindingKey]()
	if len(component) <= 1 {
		return rejected
	}
	for _, key := range component {
		funcs := funcOnlyDecls(g, key)
		if len(funcs) <= 1 {
			// Not an overload set. A name a `val`/`var` shares with a function is a
			// duplicate declaration, reported in phase 2 rather than here.
			continue
		}
		for _, fd := range funcs {
			if !allParamsAnnotated(fd.FuncSig) {
				c.report(&UnannotatedRecursiveOverloadError{Decl: fd, Name: key.Name()})
				rejected.Add(key)
				break // one diagnostic per overloaded binding, blaming the first gap
			}
		}
	}
	return rejected
}

// funcOnlyDecls returns the FuncDecls bound to key when the name is bound ONLY by
// FuncDecls, or nil when any `val`/`var` shares the name. A func-only result is a
// candidate overload set. Its slice may have length 1, so it is not necessarily an
// overload yet. A mixed result is nil because the clash is a duplicate declaration, not
// an overload. Shared by phase 2's fusion test and annotatedOverloadArms so both
// classify a name the same way.
func funcOnlyDecls(g *dep_graph.DepGraph, key dep_graph.BindingKey) []*ast.FuncDecl {
	if key.Kind() != dep_graph.DepKindValue {
		return nil
	}
	decls := g.GetDecls(key)
	funcs := make([]*ast.FuncDecl, 0, len(decls))
	for _, d := range decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok {
			return nil // a val/var shares this name: the key is not function-only
		}
		funcs = append(funcs, fd)
	}
	return funcs
}

// signatureKey is a value key phase 1 of inferComponent binds from its functions'
// signatures, with those functions in source order.
type signatureKey struct {
	key   dep_graph.BindingKey
	decls []*ast.FuncDecl
}

// bindFromSignatures builds the signature of each function sk names, without its body,
// records them on b as its arms, and binds sk's name in scope to the whole set. b.v is
// the placeholder phase 1 bound the name to.
//
// Each signature's errors are dropped when a later pass infers the function with its
// body and reports them: phase 2 of the same component, or the key's body key. A key
// with neither keeps them.
func (c *checker) bindFromSignatures(
	scope *Scope, lvl int, g *dep_graph.DepGraph, sk signatureKey, b *componentBinding, handled set.Set[ast.Decl],
) {
	// The signatures resolve their type annotations here, so a bare sibling name in
	// them needs the key's namespace the way phase 2 does.
	prevNS := c.classNamespace
	c.classNamespace = g.GetNamespace(sk.key)
	defer func() { c.classNamespace = prevNS }()
	reported := b.bodiesAtBodyKey && !g.HasBodyKey(sk.key)
	b.arms = make([]overloadArm, len(sk.decls))
	schemes := make([]TypeScheme, len(sk.decls))
	for i, fd := range sk.decls {
		// The probe COMMITS. A written `<T: C>` constraint records an upper bound on the
		// parameter's var, and a discard would truncate it, leaving the function with a
		// bare `<T>` that enforces nothing. Committing keeps that bound and costs nothing
		// else, since the signature is otherwise concrete.
		//
		// A commit does not run the rollback openProbe registers to truncate the
		// diagnostics, which is why errsLen is taken here.
		p := c.openProbe()
		errsLen := len(c.errs)
		sig := c.inferFunc(c.lookupScope(scope, fd), lvl, fd.FuncSig, nil, fd, true, false)
		c.closeProbe(p, true)
		if !reported {
			c.errs = c.errs[:errsLen]
		}
		b.arms[i] = overloadArm{decl: fd, t: sig}
		schemes[i] = monoScheme(sig)
		if b.bodiesAtBodyKey {
			handled.Add(fd)
			b.sources = append(b.sources, &ast.NodeProvenance{Node: fd})
		}
	}
	// A lone function's placeholder takes its signature. A reader of an overload set's
	// placeholder sees no arm, since one var cannot stand for the whole set.
	if len(b.arms) == 1 {
		c.constrain(sk.decls[0], b.arms[0].t, b.v)
	}
	scope.defineValue(sk.key.Name(), ValueBinding{Schemes: schemes})
}

// checkSignatureBoundBodies checks each function declared under the value key bodyKey
// stands for against the signature it was bound from, in source order. A declaration
// with no body is inferred too, so its signature's errors are reported once.
func (c *checker) checkSignatureBoundBodies(
	scope *Scope, lvl int, module *ast.Module, g *dep_graph.DepGraph, bodyKey dep_graph.BindingKey,
) {
	valueKey := dep_graph.ValueBindingKey(bodyKey.Name())
	c.classNamespace = g.GetNamespace(valueKey)
	decls := funcOnlyDecls(g, valueKey)
	sortArmDecls(module, decls)
	for _, fd := range decls {
		c.inferFunc(c.lookupScope(scope, fd), lvl, fd.FuncSig, fd.Body, fd, true, false)
	}
}

// annotatedOverloadArms returns key's FuncDecls when it is a function-only overload
// set that can be PRE-BOUND from signatures alone (PR6): more than one FuncDecl, NO
// `val`/`var` mixed under the name, and every arm fully annotated (so its signature
// is known without inferring the body). Returns nil otherwise — those keys take the
// ordinary group-var path, where each arm is inferred independently and the set is
// assembled in phase 3.
func annotatedOverloadArms(g *dep_graph.DepGraph, key dep_graph.BindingKey) []*ast.FuncDecl {
	funcs := funcOnlyDecls(g, key)
	if len(funcs) <= 1 {
		return nil // not an overload set
	}
	for _, fd := range funcs {
		if !isFullyAnnotated(fd.FuncSig) {
			return nil // an un-annotated arm can't be pre-bound from its signature
		}
	}
	return funcs
}

// declPosLess orders two declarations by SOURCE POSITION: file path (alphabetical),
// then line, then column. This is the canonical "declaration order" the overload
// resolver falls back to when specificity is a tie (see overload.go) — pinned to
// position rather than to the order sources happened to reach the parser, so a name
// whose arms span several files in a lib/ resolves as "first matching arm, reading
// top-to-bottom, file by file alphabetically". symbolOwners reads the same order. module
// maps a Span's SourceID back to its path, and declarations within one file compare by
// the byte offset they start at.
func declPosLess(module *ast.Module, a, b ast.Decl) bool {
	as, bs := a.Span(), b.Span()
	ap, bp := module.GetSourcePath(as.SourceID), module.GetSourcePath(bs.SourceID)
	if ap != bp {
		return ap < bp
	}
	return as.Start.Offset < bs.Start.Offset
}

// sortArmDecls stable-sorts overload arm declarations into source-position order
// (declPosLess). Used in phase 1 to order a signature-bound set's signatures so recursive
// resolution within the component matches the final exported order.
func sortArmDecls(module *ast.Module, decls []*ast.FuncDecl) {
	sort.SliceStable(decls, func(i, j int) bool {
		return declPosLess(module, decls[i], decls[j])
	})
}

// sortArms stable-sorts collected overload arms into source-position order
// (declPosLess), keeping each arm's scheme/source/Info index aligned. Used in phase 3
// before the multi-scheme binding is assembled.
func sortArms(module *ast.Module, arms []overloadArm) {
	sort.SliceStable(arms, func(i, j int) bool {
		return declPosLess(module, arms[i].decl, arms[j].decl)
	})
}

// declTarget returns the scope a top-level declaration's own binding belongs
// in: the module scope for the length of the dep-graph walk.
//
// Inference runs under the declaration's file scope so that file's imports
// resolve, and a file scope is a child. A binding written into one would be
// invisible to a sibling file and to the package's exported surface, so the
// registration sites write here instead.
func (c *checker) declTarget(scope *Scope) *Scope {
	if c.moduleScope != nil {
		return c.moduleScope
	}
	return scope
}

// lookupScope returns the scope names inside decl resolve through. That is the
// scope of the file decl was written in when the run bound imports for it, and
// the module scope otherwise.
//
// A file scope is a child of the module scope, so resolution reaches every
// module-level declaration through it. What it adds is that file's imports, and
// only that file's.
func (c *checker) lookupScope(module *Scope, decl ast.Decl) *Scope {
	if fileScope, ok := c.fileScopes[decl.Span().SourceID]; ok {
		return fileScope
	}
	return module
}

// nonInterfaceTypeDecl returns the first declaration in decls that is not an
// InterfaceDecl. Several interfaces of one name merge, so a group of them is legal,
// while anything else under the same type key gives that name two definitions.
//
// decls comes from a type key, so every declaration in it introduces a type. The
// test is therefore what an interface is not, rather than a list of the kinds it
// conflicts with: a declaration kind added later is caught without this being
// revisited.
func nonInterfaceTypeDecl(decls []ast.Decl) (ast.Decl, bool) {
	for _, d := range decls {
		if _, isInterface := d.(*ast.InterfaceDecl); !isInterface {
			return d, true
		}
	}
	return nil, false
}

// ConflictingTypeDeclarationError reports one name declared both as an interface
// and as a kind that cannot merge with one. Interfaces merge with each other, so a
// repeated interface is legal, while an alias, a class, or an enum under the same
// name gives that name two definitions.
type ConflictingTypeDeclarationError struct {
	// Name is the name declared twice.
	Name string
	span ast.Span
}

func (e *ConflictingTypeDeclarationError) Message() string {
	return "cannot declare " + e.Name + " as both an interface and another type"
}
func (e *ConflictingTypeDeclarationError) Span() ast.Span      { return e.span }
func (e *ConflictingTypeDeclarationError) Related() []ast.Span { return nil }
func (e *ConflictingTypeDeclarationError) isSolverError()      {}
