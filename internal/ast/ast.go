package ast

import (
	"github.com/tidwall/btree"
)

type Node interface {
	Span() Span
	Accept(v Visitor)
	Commented
}

// Documented is implemented by any node that can carry a leading JSDoc
// (`/** ... */`) comment. The string is the raw comment text including
// delimiters; consumers strip tags as needed. Both ClassElem and
// ObjTypeAnnElem embed this contract so any implementation must
// participate — variants that conceptually don't carry a doc (e.g.
// CallableTypeAnn, ConstructorTypeAnn, MappedTypeAnn) implement Doc as
// a constant "" and SetDoc as a no-op.
type Documented interface {
	Doc() string
	SetDoc(string)
}

// If `Name` is an empty string it means that the identifier is missing in
// the expression.
type Ident struct {
	Name string
	span Span
	commentSlots
}

func NewIdentifier(name string, span Span) *Ident {
	return &Ident{Name: name, span: span, commentSlots: commentSlots{}}
}
func (i *Ident) Accept(v Visitor) {
	// TODO
}

type QualIdent interface {
	isQualIdent()
	Span() Span
}

func (*Ident) isQualIdent()  {}
func (*Member) isQualIdent() {}

// EndsInEmptyName reports whether qi's last part is an empty identifier, which the parser
// records for a qualified name written up to its last `.`, such as `Color.`.
func EndsInEmptyName(qi QualIdent) bool {
	member, ok := qi.(*Member)
	return ok && member.Right != nil && member.Right.Name == ""
}

// LastIdent returns the last name of qi, `c` in `a.b.c`.
func LastIdent(qi QualIdent) *Ident {
	if member, ok := qi.(*Member); ok {
		return member.Right
	}
	ident, _ := qi.(*Ident)
	return ident
}

// QualIdentToString converts a QualIdent to its string representation
func QualIdentToString(qi QualIdent) string {
	switch q := qi.(type) {
	case *Ident:
		return q.Name
	case *Member:
		left := QualIdentToString(q.Left)
		return left + "." + q.Right.Name
	default:
		return ""
	}
}

type Member struct {
	Left  QualIdent
	Right *Ident
	commentSlots
}

func (m *Member) Span() Span {
	left := m.Left.Span()
	return Span{
		Start:    left.Start,
		End:      m.Right.Span().End,
		SourceID: left.SourceID,
	}
}

func (i *Ident) Span() Span {
	return i.span
}

// TODO add support for imports and exports
type Namespace struct {
	Decls    []Decl
	Exported bool // Whether this namespace was declared with 'export' keyword
}

// File represents a single source file in a module.
// It tracks the source file path, its imports (which are file-scoped),
// and which namespace the file's declarations belong to.
type File struct {
	Path      string        // The file path (e.g., "lib/foo/bar.esc")
	SourceID  int           // The Source.ID for this file
	Namespace string        // The namespace this file belongs to (derived from directory)
	Imports   []*ImportStmt // Import statements (file-scoped, not visible to other files)
}

type Module struct {
	Namespaces btree.Map[string, *Namespace]
	// Files tracks all source files in the module.
	// This enables file-scoped import bindings while sharing declarations
	// across files in the same namespace.
	Files []*File
	// Sources maps SourceID to Source for looking up file paths from declaration spans.
	Sources map[int]*Source
	// Comments holds every comment each source file contains, keyed by
	// SourceID and sorted by start offset. Comments are not children of any
	// node; NewCommentMap associates them with nodes on demand.
	Comments map[int][]*Comment
	// Globals holds the global-scope declarations of a module read from `.d.ts`
	// files. They come from its `declare global { … }` blocks and from every file
	// it reaches that has no top-level export. It is nil for a module with none,
	// which includes every module parsed from Escalier source.
	Globals *Module
}

func NewModule(namespaces btree.Map[string, *Namespace]) *Module {
	return &Module{
		Namespaces: namespaces,
		Files:      []*File{},
		Sources:    make(map[int]*Source),
		Comments:   make(map[int][]*Comment),
	}
}

// NewModuleWithFiles creates a Module with namespaces, files, and source tracking.
func NewModuleWithFiles(namespaces btree.Map[string, *Namespace], files []*File, sources map[int]*Source) *Module {
	return &Module{
		Namespaces: namespaces,
		Files:      files,
		Sources:    sources,
		Comments:   make(map[int][]*Comment),
	}
}

// GetSourcePath returns the file path for a given SourceID.
// This is useful for determining which file a declaration came from.
func (m *Module) GetSourcePath(sourceID int) string {
	if source, ok := m.Sources[sourceID]; ok {
		return source.Path
	}
	return ""
}

func (m *Module) Accept(v Visitor) {
	m.Namespaces.Scan(func(key string, ns *Namespace) bool {
		for _, decl := range ns.Decls {
			decl.Accept(v)
		}
		return true
	})
}

type Script struct {
	// Imports holds the imports at the top of the script, in source order. They bind
	// before any statement runs, the way a module file's do, so Stmts holds none of them.
	Imports []*ImportStmt
	Stmts   []Stmt
	// Comments holds every comment the script's source contains, sorted by
	// start offset. See Module.Comments.
	Comments []*Comment
	span     Span
	commentSlots
}

func NewScript(stmts []Stmt, span Span) *Script {
	return &Script{
		Stmts:        stmts,
		span:         span,
		commentSlots: commentSlots{},
	}
}

func (s *Script) Span() Span {
	return s.span
}

// Accept visits the script's imports and then its statements, in source order.
func (s *Script) Accept(v Visitor) {
	for _, imp := range s.Imports {
		imp.Accept(v)
	}
	for _, stmt := range s.Stmts {
		stmt.Accept(v)
	}
}
