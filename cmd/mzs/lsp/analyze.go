package lsp

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mzs/internal/apidoc"
	"mzs/internal/ast"
	"mzs/internal/doccomment"
	"mzs/internal/lexer"
	"mzs/internal/parser"
	"mzs/internal/token"
	"mzs/mzs"
)

// ---------------------------------------------------------------------------
// Diagnostics
// ---------------------------------------------------------------------------

// checkOptions is what the server compiles with: every capability installed.
//
// An editor cannot know which flags the program will be run with, and `include time`
// under a host with no clock is a diagnostic about a command line rather than about the
// file (§12.8). Showing it on every open buffer would train people to ignore the panel
// the good diagnostics arrive in, so the server answers the question it can answer —
// does this program compile — and leaves the flags to whoever types them.
func checkOptions() mzs.Options {
	o := mzs.DefaultOptions()
	o.EnableTime = true
	o.Now = time.Now
	o.Rand = rand.New(rand.NewSource(1))
	o.FS = checkFS{}
	// `include x from "./y.mzs"` needs a loader or it is a compile error naming the host
	// (§12.8), so there has to be one. This one reads nothing: the server compiles, it
	// does not run, and opening a neighbour's file to compile it would be the editor
	// running a program nobody asked it to run.
	o.ModuleLoader = func(from, path string) (string, string, error) { return path, "", nil }
	return o
}

// checkFS exists to be non-nil: `LookupModule` asks whether the host installed a
// filesystem, never uses it, and compiling a program calls nothing on it.
type checkFS struct{}

func (checkFS) Open(string) (io.ReadCloser, error)     { return nil, errNoFS }
func (checkFS) Create(string) (io.WriteCloser, error)  { return nil, errNoFS }
func (checkFS) Append(string) (io.WriteCloser, error)  { return nil, errNoFS }
func (checkFS) Stat(string) (bool, int64, bool, error) { return false, 0, false, errNoFS }
func (checkFS) List(string) ([]string, error)          { return nil, errNoFS }

var errNoFS = errors.New("mzs lsp: the language server does not read files")

// diagnose compiles the document and turns everything the compiler said into
// diagnostics: the errors of §17 and the warnings of §11.5, each pointing where the
// compiler pointed.
func diagnose(d *document) []diagnostic {
	found := analyze(d)
	out := make([]diagnostic, len(found))
	for i, f := range found {
		out[i] = f.diag
	}
	return out
}

// finding is one diagnostic with the fix-it the compiler attached to it, if any.
type finding struct {
	diag diagnostic
	fix  *mzs.Fix
}

// analyze is diagnose keeping each diagnostic's fix-it, for the code actions.
func analyze(d *document) []finding {
	in := mzs.New(checkOptions())
	prog, err := in.Compile(d.name(), d.text)
	out := []finding{}
	for _, e := range flatten(err) {
		out = append(out, finding{diagnostic{
			Range:    d.spanAt(e.Line, e.Col),
			Severity: severityError,
			Source:   "mzs",
			Code:     e.Kind,
			Message:  e.Msg,
		}, e.Fix})
	}
	if prog != nil {
		for _, w := range prog.Warnings() {
			out = append(out, finding{diagnostic{
				Range:    d.spanAt(w.Line, w.Col),
				Severity: severityWarning,
				Source:   "mzs",
				Code:     w.Code,
				Message:  w.Msg,
			}, w.Fix})
		}
	}
	return out
}

// flatten unpacks the errors.Join the compiler returns when recovery found several
// (§17), so an editor shows every one of them instead of the first.
func flatten(err error) []*mzs.Error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []*mzs.Error
		for _, part := range joined.Unwrap() {
			out = append(out, flatten(part)...)
		}
		return out
	}
	var e *mzs.Error
	if errors.As(err, &e) {
		return []*mzs.Error{e}
	}
	return []*mzs.Error{{Kind: "error", Msg: err.Error(), Line: 1, Col: 1}}
}

// spanAt is the range a diagnostic underlines: the word at that position, or one
// character when there is no word there. A caret under a whole name reads better than a
// caret under its first letter, and it is what the terminal renderer already does.
func (d *document) spanAt(line, col int) rng {
	start := d.lspPosition(line, col)
	text := d.sourceLine(line - 1) // compiler columns, which do not count a BOM
	n := 0
	for _, r := range runeSuffix(text, col-1) {
		if !token.IsIdentPart(r) {
			break
		}
		n++
	}
	if n == 0 {
		n = 1
	}
	return rng{Start: start, End: d.lspPosition(line, col+n)}
}

func runeSuffix(s string, n int) []rune {
	rs := []rune(s)
	if n < 0 || n > len(rs) {
		return nil
	}
	return rs[n:]
}

// ---------------------------------------------------------------------------
// The word under the cursor
// ---------------------------------------------------------------------------

// word is what the cursor is on: the name itself, the name in front of the `.` that
// reaches it, and where the name is.
type word struct {
	name string
	recv string
	span rng
}

// wordAt reads the identifier under the cursor off the line it stands on rather than out
// of the token stream, because the file is being typed: half of it does not lex, and
// hover has to keep working while it does not.
func (d *document) wordAt(p position) (word, bool) {
	line := d.lineText(p.Line)
	rs := []rune(line)
	i := len([]rune(utf16Prefix(line, p.Character)))
	if i > len(rs) {
		return word{}, false
	}
	// A cursor just past the end of a word belongs to that word: that is where it sits
	// after typing one.
	if (i == len(rs) || !token.IsIdentPart(rs[i])) && i > 0 && token.IsIdentPart(rs[i-1]) {
		i--
	}
	if i >= len(rs) || !token.IsIdentPart(rs[i]) {
		return word{}, false
	}
	start := i
	for start > 0 && token.IsIdentPart(rs[start-1]) {
		start--
	}
	end := i
	for end < len(rs) && token.IsIdentPart(rs[end]) {
		end++
	}
	if !token.IsIdentStart(rs[start]) {
		return word{}, false
	}
	w := word{
		name: string(rs[start:end]),
		recv: receiverBefore(rs, start),
		span: rng{
			Start: position{Line: p.Line, Character: utf16Len(string(rs[:start]))},
			End:   position{Line: p.Line, Character: utf16Len(string(rs[:end]))},
		},
	}
	return w, true
}

// receiverBefore returns the name in front of the `.` or `?.` that precedes start, or ""
// when the name stands on its own. A receiver that is not a bare name — `f(x).upper` —
// answers "", which is honest: the server has no types and will not pretend otherwise.
func receiverBefore(rs []rune, start int) string {
	i := start
	for i > 0 && isSpace(rs[i-1]) {
		i--
	}
	if i == 0 || rs[i-1] != '.' {
		return ""
	}
	i--
	if i > 0 && rs[i-1] == '?' {
		i--
	}
	end := i
	for i > 0 && token.IsIdentPart(rs[i-1]) {
		i--
	}
	if i == end || !token.IsIdentStart(rs[i]) {
		return ""
	}
	return string(rs[i:end])
}

func isSpace(r rune) bool { return r == ' ' || r == '\t' }

// ---------------------------------------------------------------------------
// What a file declares
// ---------------------------------------------------------------------------

// decl is one name the file binds at its top level: a function, a record, an include, or
// a variable an ordinary assignment creates.
type decl struct {
	name      string
	detail    string
	kind      int // a symbolKind
	full      rng
	nameRange rng
	modPath   string // the path an `include … from` names, or ""
	doc       string // the `##` comment above the declaration (RFC 0019 §2), or ""
}

// declarations reads what a document binds **in its own top-level scope**. It is the
// whole of go-to-definition and half of completion, and it needs the file to parse: a
// tree is the only thing that knows a `fn` inside a `match` arm from the word "fn"
// inside a string.
//
// It reads the program's statement list rather than walking the tree, and that is the
// point: `x` assigned inside a function body is a local of that body (§8.2), and a walk
// would report it as something the file declares — offering it in completion at the top
// level, listing it in the outline, and sending go-to-definition into a scope the cursor
// is not in.
func declarations(d *document) []decl {
	// A file being typed does not parse, and parser.Parse answers nil for it. There is
	// nothing to read off a tree that does not exist, and the diagnostics already say why.
	toks, comments, _, _ := lexer.Scan(d.name(), d.text)
	prog, _ := parser.ParseTokens(d.name(), toks)
	if prog == nil {
		return nil
	}
	docs := map[string]string{}
	for _, it := range doccomment.Extract(prog, d.text, comments) {
		docs[it.Name] = it.Doc
	}
	var out []decl
	seen := map[string]bool{}
	add := func(dc decl) {
		if dc.name == "" || seen[dc.name] {
			return
		}
		seen[dc.name] = true
		dc.doc = docs[dc.name]
		out = append(out, dc)
	}
	// The lexer drops a leading byte-order mark before it counts offsets, so the text the
	// signatures quote from drops it too. It is converted once for the whole scan.
	rs := []rune(strings.TrimPrefix(d.text, "\ufeff"))
	for _, stmt := range prog.Stmts {
		d.declare(stmt, rs, add)
	}
	return out
}

// declare reads one top-level statement. `export` is unwrapped rather than skipped: what
// it exports is declared here too, and the tree spells `export fn f(…)` as a declaration
// inside the export (§12.8).
func (d *document) declare(stmt ast.Stmt, rs []rune, add func(decl)) {
	switch x := stmt.(type) {
	case *ast.ExportDecl:
		if x.Decl != nil {
			d.declare(x.Decl, rs, add)
		}
	case *ast.FnDecl:
		if x.Name == "" {
			return
		}
		head := "fn"
		if x.Async {
			head = "async fn"
		}
		add(decl{
			name:      x.Name,
			detail:    fmt.Sprintf("%s %s(%s)", head, x.Name, paramList(x.Params)),
			kind:      symbolFunction,
			full:      d.nodeRange(x),
			nameRange: d.spanAt(x.NamePos.Line, x.NamePos.Col),
		})
	case *ast.RecordDecl:
		add(decl{
			name:      x.Name,
			detail:    fmt.Sprintf("record %s(%s)", x.Name, paramList(x.Fields)),
			kind:      symbolStruct,
			full:      d.nodeRange(x),
			nameRange: d.spanAt(x.NamePos.Line, x.NamePos.Col),
		})
	case *ast.EnumDecl:
		// The enum, then each variant: a variant binds its constructor in this scope as
		// a `record` does, so it is declared here as much as the enum's name is.
		add(decl{
			name:      x.Name,
			detail:    doccomment.EnumSig(x, rs),
			kind:      symbolEnum,
			full:      d.nodeRange(x),
			nameRange: d.spanAt(x.NamePos.Line, x.NamePos.Col),
		})
		for _, v := range x.Variants {
			add(decl{
				name:      v.Name,
				detail:    x.Name + "." + doccomment.VariantSig(v, rs),
				kind:      symbolEnumMember,
				full:      d.nodeRange(v),
				nameRange: d.spanAt(v.NamePos.Line, v.NamePos.Col),
			})
		}
	case *ast.IncludeDecl:
		detail := "include " + x.Name
		if x.HasPath {
			detail += " from " + strconv.Quote(x.Path)
		}
		add(decl{
			name:      x.Name,
			detail:    detail,
			kind:      symbolModule,
			full:      d.nodeRange(x),
			nameRange: d.spanAt(x.NamePos.Line, x.NamePos.Col),
			modPath:   x.Path,
		})
	case *ast.ConstDecl:
		// A const shows as one in hover and the outline (RFC 0004).
		for _, id := range x.Names {
			add(decl{
				name:      id.Name,
				detail:    "const " + id.Name,
				kind:      symbolConstant,
				full:      d.nodeRange(id),
				nameRange: d.nodeRange(id),
			})
		}
	case *ast.ExprStmt:
		switch assign := x.X.(type) {
		case *ast.AssignExpr:
			if id, ok := assign.Target.(*ast.Ident); ok {
				d.variable(id, add)
			}
		case *ast.DestructureAssign:
			// `head, *tail = xs` and `{name, age: a} = user` declare every name the
			// pattern binds (RFC 0001, RFC 0002).
			for _, id := range patternNames(assign.Pattern) {
				d.variable(id, add)
			}
		}
	}
}

func (d *document) variable(id *ast.Ident, add func(decl)) {
	add(decl{
		name:      id.Name,
		detail:    id.Name,
		kind:      symbolVariable,
		full:      d.nodeRange(id),
		nameRange: d.nodeRange(id),
	})
}

// patternNames lists the names a destructuring target binds, in source order: the bare
// names, the `*rest` of an array and the `**rest` of a dict, at every depth. An index or
// a $var is written, not declared, so it is not one.
func patternNames(pat ast.Expr) []*ast.Ident {
	var out []*ast.Ident
	var walk func(ast.Expr)
	walk = func(x ast.Expr) {
		switch t := x.(type) {
		case *ast.Ident:
			out = append(out, t)
		case *ast.Splat:
			walk(t.X)
		case *ast.ArrayPattern:
			for _, el := range t.Elems {
				walk(el)
			}
		case *ast.DictPattern:
			for _, en := range t.Entries {
				walk(en.Value)
			}
			if t.Rest != nil {
				out = append(out, t.Rest)
			}
		}
	}
	walk(pat)
	return out
}

func (d *document) nodeRange(n ast.Node) rng {
	return rng{
		Start: d.lspPosition(n.Pos().Line, n.Pos().Col),
		End:   d.lspPosition(n.End().Line, n.End().Col),
	}
}

func paramList(ps []ast.Param) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		s := p.Name
		if p.Rest {
			s = "*" + s
		}
		if c := p.ContractText(); c != "" {
			s += ": " + c
		}
		if p.Default != nil {
			s += " = …"
		}
		out[i] = s
	}
	return strings.Join(out, ", ")
}

// ---------------------------------------------------------------------------
// Hover
// ---------------------------------------------------------------------------

// hoverFor answers what a name is. The order is the order a reader means it in: a
// module's member first when the receiver names a module, then a method, then a global
// function, then a module, then a keyword, and last what this very file declared.
func hoverFor(d *document, w word) (string, bool) {
	a := apidoc.Load()
	if w.recv != "" {
		// `m.total` where `include m from "./lib.mzs"`: the script module's own
		// documentation, which no table of the standard library has.
		if items, path, ok := includedItems(d, w.recv); ok {
			for _, it := range items {
				if it.Name == w.name {
					return withDoc("**"+it.Sig+"**  \nfrom "+strconv.Quote(path), it.Doc), true
				}
			}
		}
	}
	switch {
	case w.recv != "" && a.IsModule(w.recv):
		if e, ok := a.Member(w.recv, w.name); ok {
			return e.Markdown(w.recv + "." + w.name), true
		}
	case w.recv != "":
		if e, kinds := a.Method(w.name); len(kinds) > 0 {
			return e.Markdown("."+w.name) + "  \non " + strings.Join(kinds, ", "), true
		}
	}
	for _, dc := range declarations(d) {
		if dc.name != w.name || w.recv != "" {
			continue
		}
		if dc.modPath == "" && a.IsModule(dc.name) {
			// `include json` binds a name this file declares, and what a reader wants to
			// know about it is what the module holds, not that the line above exists.
			return moduleMarkdown(a, dc.name), true
		}
		return withDoc("**"+dc.detail+"**  \nin this file", dc.doc), true
	}
	if w.recv == "" {
		if e, ok := a.Builtin(w.name); ok {
			return e.Markdown(w.name), true
		}
		if a.IsModule(w.name) {
			return moduleMarkdown(a, w.name), true
		}
		if isKeyword(w.name) {
			return "**" + w.name + "**  \nkeyword (SPEC §3.5)", true
		}
	}
	if e, kinds := a.Method(w.name); len(kinds) > 0 {
		return e.Markdown("."+w.name) + "  \non " + strings.Join(kinds, ", "), true
	}
	return "", false
}

// withDoc puts a declaration's doc comment under its heading. The comment is Markdown
// already, and goes out as it was written.
func withDoc(head, doc string) string {
	if doc == "" {
		return head
	}
	return head + "\n\n" + doc
}

// includedItems reads what the script module bound to name exports, with the path the
// include names. It answers false when name is not an `include … from` of this file or
// the module cannot be read or parsed — an editor shows nothing rather than a guess.
func includedItems(d *document, name string) ([]doccomment.Item, string, bool) {
	path, ok := includesOf(d)[name]
	if !ok {
		return nil, "", false
	}
	dir, rel, ok := resolveInclude(d, path)
	if !ok {
		return nil, "", false
	}
	src, err := readIn(dir, rel)
	if err != nil {
		return nil, "", false
	}
	items, err := doccomment.Parse(filepath.Join(dir, rel), string(src))
	if err != nil {
		return nil, "", false
	}
	exported := items[:0]
	for _, it := range items {
		if it.Exported {
			exported = append(exported, it)
		}
	}
	return exported, path, true
}

// includesOf maps each name an `include name from "path"` binds to its path. It reads
// tokens rather than a tree, because the moment completion is asked for after `lib.` is
// the moment the file does not parse; a name included twice keeps its first path, as
// declarations does.
func includesOf(d *document) map[string]string {
	toks, _, _, _ := lexer.Scan(d.name(), d.text)
	out := map[string]string{}
	for i := 0; i+5 < len(toks); i++ {
		if toks[i].Kind != token.KW_INCLUDE || toks[i+1].Kind != token.IDENT ||
			toks[i+2].Kind != token.IDENT || toks[i+2].Value != "from" ||
			toks[i+3].Kind != token.STR_BEGIN || toks[i+4].Kind != token.STR_TEXT ||
			toks[i+5].Kind != token.STR_END {
			continue
		}
		if _, seen := out[toks[i+1].Value]; !seen {
			out[toks[i+1].Value] = toks[i+4].Value
		}
	}
	return out
}

func moduleMarkdown(a *apidoc.API, name string) string {
	var b strings.Builder
	b.WriteString("**module " + name + "**  \n`include " + name + "`")
	if gate := a.Gates[name]; gate != "" {
		b.WriteString(" — needs `" + gate + "`")
	}
	if members := a.MemberNames(name); len(members) > 0 {
		b.WriteString("  \n" + name + "." + strings.Join(members, ", "+name+"."))
	}
	return b.String()
}

func isKeyword(name string) bool {
	for _, k := range mzs.Keywords() {
		if k == name {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Completion
// ---------------------------------------------------------------------------

// complete offers what may stand at the cursor. After a `.` the answer is a member list
// — the module's own when the receiver names one, and every method there is when it does
// not, because this server has no types and a guess would be worse than a list.
func complete(d *document, p position) []completionItem {
	a := apidoc.Load()
	line := d.lineText(p.Line)
	rs := []rune(utf16Prefix(line, p.Character))
	prefix, recv := completionContext(rs)

	var out []completionItem
	if recv != "" || afterDot(rs) {
		if recv != "" {
			if items, _, ok := includedItems(d, recv); ok {
				for _, it := range items {
					ci := completionItem{Label: it.Name, Kind: itemKind(it.Kind), Detail: it.Sig, SortText: "0" + it.Name}
					if it.Doc != "" {
						ci.Documentation = &markupContent{Kind: "markdown", Value: it.Doc}
					}
					out = append(out, ci)
				}
				return filterByPrefix(out, prefix)
			}
		}
		if recv != "" && a.IsModule(recv) {
			for _, n := range a.MemberNames(recv) {
				e, _ := a.Member(recv, n)
				out = append(out, item(n, kindFunction, recv+"."+n, e))
			}
			return filterByPrefix(out, prefix)
		}
		for _, n := range a.MethodNames() {
			e, kinds := a.Method(n)
			out = append(out, item(n, kindMethod, "."+n+" — "+strings.Join(kinds, ", "), e))
		}
		return filterByPrefix(out, prefix)
	}

	for _, dc := range declarations(d) {
		ci := completionItem{Label: dc.name, Kind: declKind(dc.kind), Detail: dc.detail, SortText: "0" + dc.name}
		if dc.doc != "" {
			ci.Documentation = &markupContent{Kind: "markdown", Value: dc.doc}
		}
		out = append(out, ci)
	}
	for _, n := range a.BuiltinNames() {
		e, _ := a.Builtin(n)
		out = append(out, item(n, kindFunction, n, e))
	}
	for _, n := range a.ModuleNames() {
		out = append(out, completionItem{Label: n, Kind: kindModule, Detail: "module " + n, SortText: "2" + n})
	}
	for _, k := range mzs.Keywords() {
		out = append(out, completionItem{Label: k, Kind: kindKeyword, Detail: "keyword", SortText: "3" + k})
	}
	return filterByPrefix(out, prefix)
}

func declKind(symbol int) int {
	switch symbol {
	case symbolFunction:
		return kindFunction
	case symbolModule:
		return kindModule
	case symbolStruct:
		// A record is its constructor and its shape at once; the editor's struct icon
		// says the second, which is what the name is for.
		return kindStruct
	case symbolEnum:
		return kindEnum
	case symbolEnumMember:
		return kindEnumMember
	}
	return kindVariable
}

// itemKind is the completion kind of a doc comment's declaration.
func itemKind(kind string) int {
	switch kind {
	case doccomment.KindValue:
		return kindVariable
	case doccomment.KindRecord:
		return kindStruct
	case doccomment.KindEnum:
		return kindEnum
	case doccomment.KindVariant:
		return kindEnumMember
	}
	return kindFunction
}

func item(name string, kind int, detail string, e apidoc.Entry) completionItem {
	ci := completionItem{Label: name, Kind: kind, Detail: detail, SortText: "1" + name}
	if !e.Empty() {
		ci.Documentation = &markupContent{Kind: "markdown", Value: e.Markdown(name)}
	}
	return ci
}

// completionContext reads back from the cursor: the word being typed, and the receiver
// in front of the `.` when there is one.
func completionContext(rs []rune) (prefix, recv string) {
	i := len(rs)
	for i > 0 && token.IsIdentPart(rs[i-1]) {
		i--
	}
	prefix = string(rs[i:])
	return prefix, receiverBefore(rs, i)
}

// afterDot reports whether the cursor stands right after a `.`, which is the trigger the
// client sends and the one case where a receiver it could not name is still a member
// list.
func afterDot(rs []rune) bool {
	i := len(rs)
	for i > 0 && token.IsIdentPart(rs[i-1]) {
		i--
	}
	return i > 0 && rs[i-1] == '.'
}

func filterByPrefix(items []completionItem, prefix string) []completionItem {
	if prefix == "" {
		return items
	}
	out := items[:0]
	for _, it := range items {
		if strings.HasPrefix(it.Label, prefix) {
			out = append(out, it)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Go to definition and the outline
// ---------------------------------------------------------------------------

// definitionFor finds where a name was bound. A name an `include … from "path"` brought
// in resolves to that file from every reference to it, which is the one answer that
// leaves the document — the include statement itself is one line from the top and is not
// where anybody was trying to get to.
func definitionFor(d *document, w word) (location, bool) {
	for _, dc := range declarations(d) {
		if dc.name != w.name {
			continue
		}
		if dc.modPath != "" {
			if uri, ok := includeURI(d, dc.modPath); ok {
				return location{URI: uri, Range: rng{}}, true
			}
		}
		return location{URI: d.uri, Range: dc.nameRange}, true
	}
	return location{}, false
}

// includeURI resolves an include path the way the CLI's loader does, for a
// go-to-definition that lands in another file. A document with no path of its own — an
// untitled buffer — has nothing to resolve a `./` path against.
func includeURI(d *document, path string) (string, bool) {
	dir, rel, ok := resolveInclude(d, path)
	if !ok {
		return "", false
	}
	return pathToURI(filepath.Join(dir, rel)), true
}

// resolveInclude finds the file `include … from "path"` names, by the CLI loader's two
// rules (cmd/mzs/include.go, SPEC §15). The answer is a root and a path inside it, so
// the read goes through os.Root and a symbolic link cannot lead it out of the tree.
//
// A path with `./` or `../` is a file next to the document. The CLI confines it to the
// directory of the script that was started, which an editor cannot know: the document
// may be a module of a script one directory up. The server takes the outermost workspace
// folder that holds the document as that root — outermost, because a folder nested in
// another may hold the module while the script that includes it sits in the outer one.
// Any script the CLI may start from inside the workspace has its root inside that
// folder, so nothing the CLI accepts from there is refused, and nothing outside the
// workspace is read.
//
// With no workspace folder holding the document, the root is the document's own
// directory. That is narrower than the CLI on purpose: without a workspace there is no
// boundary to widen to that is not a guess, and a `../` include then shows no
// documentation rather than reading wherever the path points.
//
// Any other path is a library name, looked for on $MZSPATH — `name.mzs`, then
// `name/main.mzs` — and the first directory that has something under the name answers,
// as the CLI's does: a candidate that is there and cannot be read ends the search rather
// than letting a later directory supply a different library.
func resolveInclude(d *document, path string) (dir, rel string, ok bool) {
	slashed := filepath.ToSlash(path)
	if path == "" || filepath.IsAbs(path) || strings.HasPrefix(slashed, "/") {
		return "", "", false
	}
	if slashed == "." || slashed == ".." || strings.HasPrefix(slashed, "./") || strings.HasPrefix(slashed, "../") {
		base := d.path()
		if base == "" {
			return "", "", false
		}
		dir, err := filepath.Abs(filepath.Dir(base))
		if err != nil {
			return "", "", false
		}
		root := workspaceRoot(d.roots, dir)
		rel, ok := within(root, filepath.Join(dir, path))
		if !ok || !isFileIn(root, rel) {
			return "", "", false
		}
		return root, rel, true
	}
	if strings.HasSuffix(slashed, ".mzs") {
		return "", "", false
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", "", false
		}
	}
	name := filepath.FromSlash(slashed)
	for _, dir := range libDirs() {
		for _, candidate := range []string{name + ".mzs", filepath.Join(name, "main.mzs")} {
			switch libCandidate(dir, candidate) {
			case candidateFound:
				return dir, candidate, true
			case candidateBlocked:
				return "", "", false
			}
		}
	}
	return "", "", false
}

// workspaceRoot is the outermost workspace folder holding dir, or dir itself.
func workspaceRoot(roots []string, dir string) string {
	best := ""
	for _, r := range roots {
		if _, ok := within(r, dir); ok && (best == "" || len(r) < len(best)) {
			best = r
		}
	}
	if best == "" {
		return dir
	}
	return best
}

// within reports whether target is root or under it, and its path relative to root.
func within(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

const (
	candidateAbsent = iota
	candidateFound
	candidateBlocked
)

// libCandidate is the CLI's searchDir distinction: a name that is not there, or is a
// directory, is absent and the search moves on; a name that is there is this
// directory's answer, and blocked when it cannot be read inside the tree.
func libCandidate(dir, rel string) int {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return candidateAbsent
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil || info.IsDir() {
		return candidateAbsent
	}
	if info, err := root.Stat(rel); err != nil || info.IsDir() {
		return candidateBlocked
	}
	return candidateFound
}

// isFileIn reports whether rel names a file inside dir, through os.Root: a link that
// leaves dir is not there.
func isFileIn(dir, rel string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(rel)
	return err == nil && !info.IsDir()
}

// readIn reads rel inside dir through os.Root. Only a regular file is read: a FIFO or
// a device could block the serial dispatcher, and every request behind it. The file is
// opened once, without waiting, and checked through the handle it is read from, so it
// cannot be swapped for something else between the check and the read.
func readIn(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", rel)
	}
	return io.ReadAll(f)
}

// libDirs is the CLI's library search path: $MZSPATH when it is set, `~/.mzs/lib` when
// it is not, with empty entries dropped and relative ones made absolute.
func libDirs() []string {
	raw := os.Getenv("MZSPATH")
	if raw == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		raw = filepath.Join(home, ".mzs", "lib")
	}
	var dirs []string
	for _, d := range filepath.SplitList(raw) {
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			dirs = append(dirs, abs)
		}
	}
	return dirs
}

// symbolsOf is the outline: what the file declares, in source order.
func symbolsOf(d *document) []documentSymbol {
	decls := declarations(d)
	out := make([]documentSymbol, 0, len(decls))
	for _, dc := range decls {
		out = append(out, documentSymbol{
			Name:           dc.name,
			Detail:         dc.detail,
			Kind:           dc.kind,
			Range:          dc.full,
			SelectionRange: dc.nameRange,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Range.Start.Line != out[j].Range.Start.Line {
			return out[i].Range.Start.Line < out[j].Range.Start.Line
		}
		return out[i].Range.Start.Character < out[j].Range.Start.Character
	})
	return out
}
