package solver

import (
	"slices"
	"strconv"

	"github.com/escalier-lang/escalier/internal/ast"
	"github.com/escalier-lang/escalier/internal/provenance"
	"github.com/escalier-lang/escalier/internal/set"
	"github.com/escalier-lang/escalier/internal/soltype"
)

// InferScript infers a script. A script is a source file whose top-level statements
// run in source order with function-body semantics, the bin/ counterpart to a
// library module. It returns the populated script Scope, the Info side table, and any
// SolverErrors. The returned scope is a child of the scope holding the prelude
// package's exports, which is a child of the operator table.
//
// A module and a script differ in how their top-level declarations relate. InferModule
// dependency-orders mutually-visible top-level declarations through the dep graph. A
// script is instead one straight-line body. Its bindings are linear, and each
// statement sees only the ones before it, exactly as inside a function. So liveness
// and the ownership checks apply to a script's top-level statements. A module skips
// those at top level, where c.fn is nil and every per-body check is a no-op.
//
// It runs these steps:
//
//  1. wrap the script's statements in an ast.Block;
//  2. push a fresh funcCtx so c.fn is non-nil and the per-body checks run;
//  3. run runLivenessPrePass over that block to rename the body's variable nodes and
//     build its liveness tables;
//  4. walk the block in source order through inferBlock.
//
// Every building block this uses already exists for function bodies: the pre-pass, the
// per-body funcCtx, and the ownership checks. This entry point runs them over a script
// body. There is no new inference.
//
// The pushed funcCtx carries no async flag and a nil node. A top-level `await` is
// rejected the same way it is at module top level. There is no enclosing function to
// mark `async`, because a script has none. inferStmt routes a top-level `return` into
// the funcCtx's returns list. The script never joins that list, so the return is
// accepted and discarded. The old checker's inferStmt applies the same no-op to a
// script-level return.
//
// source supplies `std:prelude` the way it does for a module, since a script's rules
// name the same `Array` and `Promise` a module's do.
func InferScript(script *ast.Script, source ModuleSource) (*Scope, *Info, []SolverError) {
	return inferScriptWithGroups(script, source, nil, nil, Options{})
}

// inferScriptWithGroups is InferScript with the groups a stdlib directory adds, the
// script counterpart to inferModuleWithGroups. opts adjusts the run.
func inferScriptWithGroups(
	script *ast.Script,
	source ModuleSource,
	groupSource GroupSource,
	groups PackageGroups,
	opts Options,
) (*Scope, *Info, []SolverError) {
	return inferScriptOn(newRunChecker(source, groupSource, groups, opts), script)
}

// inferScriptOn infers script on c, a checker from newRunChecker or ambientChecker.
func inferScriptOn(c *checker, script *ast.Script) (*Scope, *Info, []SolverError) {
	c.loadLiteralClassPackages()
	// A run that loaded the library packages itself settles them the way a cached
	// checker's are settled, so the two read the same answers.
	c.settleLoadedDefinitions()
	return c.inferScriptIn(c.preludeScope().Child(), script)
}

// InferScriptInLib infers script against the scope a library module's run produced, so
// the script reads that module's top-level declarations without importing them. It
// returns what InferScript returns, with the diagnostics covering the script alone.
//
// The script scope is a child of lib.Scope, so a name the script does not declare
// resolves to the library's binding, and then to the prelude. forScript builds the
// checker the walk runs on, carrying the library's run forward. Two scripts checked
// against one library therefore share a Context, so a constraint one puts on a library
// binding is visible to the next.
//
// lib must be a result InferModuleWithSource or InferModuleAgainstStdlib returned. A
// script with no library goes through InferScript, which parents it to the prelude.
func InferScriptInLib(script *ast.Script, lib *ModuleResult) (*Scope, *Info, []SolverError) {
	c := lib.checker.forScript(scriptPkgURI(script))
	return c.inferScriptIn(lib.Scope.Child(), script)
}

// bindScriptImports binds each of script's imports into scope, through the path a
// module file's imports take, and records what binding them reports. Every
// pseudo-package import binds before any npm import, for the reason bindFileImports
// gives.
//
// A script's statements may redeclare a name an import bound, since a later script
// binding overwrites an earlier one, so no name is held back from the imports.
func (c *checker) bindScriptImports(scope *Scope, script *ast.Script) {
	prevDeclared := c.moduleDeclared
	c.moduleDeclared = set.NewSet[string]()
	defer func() { c.moduleDeclared = prevDeclared }()
	for _, pseudo := range []bool{true, false} {
		for _, stmt := range script.Imports {
			if IsSchemePrefixedImport(stmt.PackageName) == pseudo {
				c.errs = append(c.errs, c.bindImport(scope, stmt)...)
			}
		}
	}
}

// scriptPkgURI is the prefix the nominal registries key one script's declarations
// under. Scripts checked against one library share that run's registries, so each
// needs a prefix of its own for two of them to declare the same class name. The
// source id is what names the file.
func scriptPkgURI(script *ast.Script) string {
	return "script:" + strconv.Itoa(script.Span().SourceID)
}

// inferScriptIn walks script's statements into scope, the body both script entry
// points share. scope is the freshly created scope the script's own bindings land
// in, already parented to whatever the script resolves free names through.
func (c *checker) inferScriptIn(scope *Scope, script *ast.Script) (*Scope, *Info, []SolverError) {
	// A script's statements form one linear body, so give them the same per-body
	// context a function body gets. pushFuncCtx makes c.fn non-nil. The transition
	// checker keys off c.fn, and runLivenessPrePass writes its liveness and alias state
	// onto it. The node is nil because a script has no enclosing function. scope's
	// parent chain is what the pre-pass resolves outer names against. There is no
	// enclosing context to restore, so the returned previous one is discarded.
	c.bindScriptImports(scope, script)
	// After the imports, so a failure in a package the script imports is reported at its
	// import statement.
	c.reportHeldLoadErrors()
	scriptBody := &ast.Block{Stmts: script.Stmts, Span: script.Span()}
	c.scriptScope = scope
	c.pushFuncCtx(false, nil, 0)
	c.runLivenessPrePass(scope, nil, nil, nil, false, nil, scriptBody)

	// Walk the body through inferBlock, the same source-order statement walker a
	// function body uses, at level 0. inferVarDecl types each initializer one level
	// deeper and generalizes back to 0, so a top-level binding is a generalized local
	// exactly like one in a function body walked at its level. A binding that does not
	// generalize types its initializer at 0 and binds it as it is. inferBlock's tail value
	// and divergence flag are discarded, just as inferFunc discards them. A script,
	// like a function body, produces no value from its last statement.
	c.inferBlock(scope, 0, scriptBody)
	// The whole script is walked, so a weak binding it declares, at its top level or in
	// one of its functions, has every bound it will get.
	c.settleWeakLocals()
	// The whole script is inferred, so every flow F3 can settle is settled, and the rest
	// take the answer settleAllFlows gives what it cannot see.
	c.finishOwnershipEvents()
	c.settleAllFlows()
	// Every class the script declares is inferred, so each superclass edge and body is
	// final. Check the members each subclass redeclares against the ones they override.
	c.settleQueuedVariance()
	c.checkQueuedInheritedMembers()
	c.checkQueuedImplements()
	// Every function expression the script wrote has been typed, so each one's return type is
	// final. Report each function whose return type no finite value inhabits.
	c.checkCanReturn()
	// Every call and annotated binding in the component has constrained the closures that
	// flow into it, so a closure parameter has every bound a context gives it.
	c.checkParamTypes(0)
	c.resolveStaticSlots()
	c.checkRigidLifetimes()
	c.checkCallOnlyParams()
	// The script's top level is the outermost body, so every read off an inferred receiver
	// it or its functions made is decided here.
	c.pendingRecvReads = append(c.pendingRecvReads, c.fn.inferredRecvReads...)
	c.checkPendingRecvReads()
	c.pendingMutations = append(c.pendingMutations, c.fn.unsettledMutations...)
	c.checkPendingMutations()
	// The two checks above can constrain a function into a 'static slot too.
	c.resolveStaticSlots()
	// Every flow is settled and every body is walked, so the dataflow pass can read the
	// events of the script's bodies.
	c.runOwnershipDataflow()
	if c.requireSignatures {
		c.checkScriptSignatures(script)
	}
	traceDiagnostics(c.errs, nil)

	return scope, c.info, c.errs
}

// bindScriptAlias infers a `type` alias declared at a script's top level and binds its name
// in scope. It runs the steps the module driver runs over a component, over a component of
// one alias:
//
//  1. preBindAlias registers the alias and binds its name, so the body can name itself.
//  2. inferAliasBody resolves the body.
//  3. checkProductive and markPhantomParams mark the AliasDef, which constrain reads.
//  4. runDeferredArgBounds checks the bounds on the type arguments the body wrote.
//
// A script is source-order, so a reference to an alias declared later is unbound. An alias
// whose name scope already binds as a type reports DuplicateDeclarationError and binds
// nothing.
func (c *checker) bindScriptAlias(scope *Scope, lvl int, decl *ast.TypeDecl) {
	// preBindAlias registers the alias under its name for the whole run, so a second
	// registration would replace the first's definition under every value already typed by
	// it. scope is the script's root, where every script-level type binds, so an earlier
	// declaration of the name is one of its own bindings.
	if prev, ok := scope.OwnType(decl.Name.Name); ok {
		if prevDecl, isDecl := typeBindingDecl(prev); isDecl {
			c.report(&DuplicateDeclarationError{Decl: decl, Previous: prevDecl, Name: decl.Name.Name})
			return
		}
	}
	sh := c.preBindAlias(scope, lvl+1, decl, "")
	if sh == nil {
		return
	}
	shells := []*aliasShell{sh}
	prevBuilding := c.ctx.buildingAliases
	c.ctx.buildingAliases = set.FromSlice([]string{sh.qname})
	c.deferArgBounds = true
	c.inferAliasBody(sh)
	c.deferArgBounds = false
	c.checkProductive(shells)
	c.markUninhabitedAliases(shells)
	markPhantomParams(shells)
	c.reportPhantomParams(shells)
	c.ctx.buildingAliases = prevBuilding
	c.runDeferredArgBounds()
}

// typeBindingDecl returns the declaration that introduced b, and false when b records none.
func typeBindingDecl(b TypeBinding) (ast.Decl, bool) {
	if len(b.Sources) == 0 {
		return nil, false
	}
	np, ok := b.Sources[0].(*ast.NodeProvenance)
	if !ok {
		return nil, false
	}
	decl, ok := np.Node.(ast.Decl)
	return decl, ok
}

// bindScriptFunc infers a `declare fn` written at a script's top level and binds its
// generalized type in scope. A name scope already binds to an earlier `declare fn` gains
// this one as another overload arm, and an arm whose parameters match an earlier arm's
// reports DuplicateOverloadError. A name scope already binds to an earlier `fn` with a
// body reports ScriptOverloadWithBodyError and is rebound to this declaration alone.
func (c *checker) bindScriptFunc(scope *Scope, lvl int, decl *ast.FuncDecl) {
	name := decl.Name.Name
	t, src := c.inferFuncDecl(scope, lvl+1, decl)
	sc := c.generalize(t, lvl)
	c.recordType(decl.Name, schemeType(sc))
	b := ValueBinding{Schemes: []TypeScheme{sc}, Sources: []provenance.Provenance{src}}
	if prev, prevDecl := ownFuncDecl(scope, name); prevDecl != nil && !c.checkScriptOverloadWithBody(decl, prevDecl) {
		c.checkDistinctArm(decl, t, prev)
		b.Schemes = append(slices.Clone(prev.Schemes), b.Schemes...)
		b.Sources = append(slices.Clone(prev.Sources), b.Sources...)
	}
	scope.defineValue(name, b)
}

// bindScriptFuncWithBody infers decl, a `fn` with a body written at a script's top level
// as statement s, and binds its generalized type in scope. The body's captures of the
// script's earlier bindings take the alias, borrow, and move checks a `val name = fn …`
// closure's captures take. The name is bound to a fresh variable while the body is walked,
// so the body can call itself. A name scope already binds to an earlier function
// declaration reports ScriptOverloadWithBodyError, and decl rebinds it.
func (c *checker) bindScriptFuncWithBody(scope *Scope, lvl int, s ast.Stmt, decl *ast.FuncDecl) {
	name := decl.Name.Name
	if _, prevDecl := ownFuncDecl(scope, name); prevDecl != nil {
		c.checkScriptOverloadWithBody(decl, prevDecl)
	}

	sources := []provenance.Provenance{&ast.NodeProvenance{Node: decl}}
	// The recursive binding carries no VarID, so the body's capture analysis does not count
	// the name as a capture of a script local. The body's pre-pass gives the name a VarID of
	// its own inside the body instead, which seedCaptureLoans reads.
	self := c.freshAt(lvl + 1)
	scope.defineValue(name, ValueBinding{Schemes: []TypeScheme{monoScheme(self)}, Sources: sources})

	// The calls of the name use the captures, so writing the declaration uses none.
	c.noteBoundClosure(decl)
	// A lifetime check queued while the declaration is typed reads the lifetimes minted
	// before it, as one queued while an expression is typed does.
	c.markLifetimes(decl)
	t, _ := c.inferFuncDecl(scope, lvl+1, decl)
	// The declaration is a closure over the script's earlier bindings, so it holds a borrow
	// of each one it captures the way a `val name = fn …` closure does.
	if ft, isFn := t.(*soltype.FuncType); isFn {
		c.setClosureRetention(scope, lvl+1, decl, ft)
	}
	c.recordClosureCaptures(scope, decl)
	c.constrain(decl, t, self)

	scheme := c.generalize(t, lvl)
	c.recordType(decl.Name, schemeType(scheme))
	b := ValueBinding{Schemes: []TypeScheme{scheme}, Sources: sources, Kind: ast.ValKind, VarID: int(c.varIDs.Of(decl))}
	scope.defineValue(name, b)

	// The name's loans of the captures let a call of it run the closure, the way a call of a
	// `val name = fn …` binding does.
	c.trackFuncDeclCaptures(decl, s)
}

// trackFuncDeclCaptures makes decl's name hold the captures decl emitted, the way the binding
// of `val name = fn …` holds them. s is the statement decl is written as.
func (c *checker) trackFuncDeclCaptures(decl *ast.FuncDecl, s ast.Stmt) {
	if c.fn == nil {
		return
	}

	ref, ok := c.fn.stmtToRef[s]
	if !ok {
		return
	}

	if id := c.varIDs.Of(decl); id > 0 && c.eventTable() != nil {
		c.retargetTemp(decl, eventHolder{target: placeTarget{root: id}}, ref)
	}
}

// ownFuncDecl returns scope's own binding of name and the function declaration that
// introduced it. The declaration is nil when scope does not bind name itself or a
// declaration of another kind introduced it.
func ownFuncDecl(scope *Scope, name string) (ValueBinding, *ast.FuncDecl) {
	prev, ok := scope.OwnValue(name)
	if !ok {
		return ValueBinding{}, nil
	}
	prevDecl, _ := bindingDecl(prev).(*ast.FuncDecl)
	return prev, prevDecl
}

// checkScriptOverloadWithBody reports ScriptOverloadWithBodyError when decl redeclares the
// function prevDecl declared and either of the two has a body. It returns whether it
// reported.
func (c *checker) checkScriptOverloadWithBody(decl, prevDecl *ast.FuncDecl) bool {
	if decl.Body == nil && prevDecl.Body == nil {
		return false
	}
	c.report(&ScriptOverloadWithBodyError{Decl: decl, Previous: prevDecl})
	return true
}

// checkDistinctArm reports DuplicateOverloadError when the overload arm t declared by decl
// has the same parameters as one of the arms prev already binds.
func (c *checker) checkDistinctArm(decl *ast.FuncDecl, t soltype.Type, prev ValueBinding) {
	ft, ok := t.(*soltype.FuncType)
	if !ok {
		return
	}
	for i, sc := range prev.Schemes {
		pt, ok := schemeType(sc).(*soltype.FuncType)
		if !ok || !equallySpecific(pt, ft) {
			continue
		}
		prevDecl, _ := bindingDecl(ValueBinding{Sources: prev.Sources[i:]}).(ast.Decl)
		if prevDecl == nil {
			continue
		}
		c.report(&DuplicateOverloadError{Decl: decl, Previous: prevDecl, Name: decl.Name.Name})
		return
	}
}
