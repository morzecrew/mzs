package lsp

import (
	"fmt"
	"sort"

	"mzs/internal/ast"
	"mzs/internal/lexer"
	"mzs/internal/parser"
	"mzs/internal/resolve"
	"mzs/internal/token"
	"mzs/mzs"
)

// References and rename (RFC 0019 §5) ask one question: which names are the same binding
// as this one? The compile pass already answers it for every name, scope by scope, so the
// server asks the compiler (internal/resolve) rather than keeping its own copy of §8.2's
// rules. What is added here is what the compiler does not decide because it is the run
// time's to decide, and a rename has to respect anyway:
//
//   - A function body's `x = 1` creates a local when nothing outside has an x yet where
//     the body is written, but the body runs later, and by then a binding the enclosing
//     code made after it may exist; the assignment then writes that one (§8.2). The two
//     bindings are one name for references and rename.
//   - A named argument names a parameter of the callee (§8.7), which is known only where
//     the callee is a `fn` or a `record` the file binds.
//
// Every rename is checked by compiling the renamed text and comparing what each name
// reaches with what it reached before. A new name that a builtin, a method or another
// binding already answers somewhere in the file changes the program, and is refused.

// codeRequestFailed is the protocol's "the request was valid and could not be done",
// which an editor shows as the message it carries.
const codeRequestFailed = -32803

// names is what the compile pass recorded for a document, with the tree it read.
type names struct {
	d     *document
	res   *resolve.Result
	tree  *ast.Program
	uses  []resolve.Use // in source order
	group map[*resolve.Binding]*resolve.Binding
	// named lists each named argument by the parameter it reaches, when its call's
	// callee is a `fn` or `record` the file binds; indirect holds the others.
	named    map[*resolve.Binding][]token.Pos
	indirect []*ast.NamedArg
}

// namesOf asks the compile pass about d. It is nil when the text does not parse.
func namesOf(d *document) *names {
	res := resolveText(d.name(), d.text)
	if res == nil {
		return nil
	}
	tree, err := parser.Parse(d.name(), d.text)
	if err != nil || tree == nil {
		return nil
	}
	n := &names{d: d, res: res, tree: tree, uses: sortedUses(res.Uses)}
	n.group = groups(res.Bindings)
	n.namedArgs()
	return n
}

func resolveText(name, text string) *resolve.Result {
	if resolve.Hook == nil {
		return nil
	}
	return resolve.Hook(mzs.New(checkOptions()), name, text)
}

func sortedUses(us []resolve.Use) []resolve.Use {
	out := append([]resolve.Use(nil), us...)
	sort.Slice(out, func(i, j int) bool { return posLess(out[i].Pos, out[j].Pos) })
	return out
}

func posLess(a, b token.Pos) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Col < b.Col
}

// groups joins each binding a function body's assignment creates to the bindings of the
// same name that code enclosing the function makes: the body runs later, and then its
// assignment writes them instead (§8.2). A `fn` or `record` declared inside a body binds
// the same way. The answer maps each binding to one representative of its group.
func groups(bs []*resolve.Binding) map[*resolve.Binding]*resolve.Binding {
	parent := map[*resolve.Binding]*resolve.Binding{}
	var find func(b *resolve.Binding) *resolve.Binding
	find = func(b *resolve.Binding) *resolve.Binding {
		for parent[b] != nil && parent[b] != b {
			b = parent[b]
		}
		return b
	}
	for _, b := range bs {
		parent[b] = b
	}
	for _, b := range bs {
		if b.Kind != resolve.Assigned && b.Kind != resolve.Fn && b.Kind != resolve.Record {
			continue
		}
		fn := b.Scope
		for fn != nil && !fn.Func {
			fn = fn.Parent
		}
		if fn == nil {
			continue
		}
		for _, o := range bs {
			if o != b && o.Name == b.Name && encloses(o.Scope, fn) {
				parent[find(o)] = find(b)
			}
		}
	}
	out := make(map[*resolve.Binding]*resolve.Binding, len(bs))
	for _, b := range bs {
		out[b] = find(b)
	}
	return out
}

// encloses reports whether outer is a strict ancestor of inner.
func encloses(outer, inner *resolve.Scope) bool {
	for s := inner.Parent; s != nil; s = s.Parent {
		if s == outer {
			return true
		}
	}
	return false
}

// useAt is the occurrence the compile pass recorded at a position.
func (n *names) useAt(p token.Pos) (resolve.Use, bool) {
	i := sort.Search(len(n.uses), func(i int) bool { return !posLess(n.uses[i].Pos, p) })
	if i < len(n.uses) && n.uses[i].Pos == p {
		return n.uses[i], true
	}
	return resolve.Use{}, false
}

// callee is the binding a call's function reaches, when that is a `fn` or a `record`
// declared in the file, with the declaration's parameters.
func (n *names) callee(at token.Pos) ([]ast.Param, bool) {
	u, ok := n.useAt(at)
	if !ok || u.B == nil || (u.Kind != resolve.Name && u.Kind != resolve.Method) {
		return nil, false
	}
	switch u.B.Kind {
	case resolve.Fn:
		var ps []ast.Param
		found := false
		ast.Walk(n.tree, func(x ast.Node) bool {
			if f, ok := x.(*ast.FnDecl); ok && f.NamePos == u.B.Pos {
				ps, found = f.Params, true
			}
			return !found
		})
		return ps, found
	case resolve.Record:
		var ps []ast.Param
		found := false
		ast.Walk(n.tree, func(x ast.Node) bool {
			if r, ok := x.(*ast.RecordDecl); ok && r.NamePos == u.B.Pos {
				ps, found = r.Fields, true
			}
			return !found
		})
		return ps, found
	}
	return nil, false
}

// namedArgs fills n.named and n.indirect.
func (n *names) namedArgs() {
	n.named = map[*resolve.Binding][]token.Pos{}
	params := map[token.Pos]*resolve.Binding{}
	for _, b := range n.res.Bindings {
		if b.Kind == resolve.Param || b.Kind == resolve.Field {
			params[b.Pos] = b
		}
	}
	visit := func(at token.Pos, direct bool, args []ast.NamedArg) {
		var ps []ast.Param
		ok := false
		if direct {
			ps, ok = n.callee(at)
		}
		for i := range args {
			a := &args[i]
			if a.Spread {
				continue
			}
			matched := false
			for _, p := range ps {
				if ok && p.Name == a.Name {
					if b := params[p.NamePos]; b != nil {
						n.named[b] = append(n.named[b], a.NamePos)
						matched = true
					}
				}
			}
			if !matched {
				n.indirect = append(n.indirect, a)
			}
		}
	}
	ast.Walk(n.tree, func(x ast.Node) bool {
		switch c := x.(type) {
		case *ast.CallExpr:
			id, ok := c.Fn.(*ast.Ident)
			at := token.Pos{}
			if ok {
				at = id.Start
			}
			visit(at, ok, c.Named)
		case *ast.MethodCall:
			visit(c.NamePos, true, c.Named)
		}
		return true
	})
}

// target is the binding named at a position: a recorded occurrence, or a named argument
// of a call to a `fn` or `record` the file declares.
func (n *names) target(p position) (*resolve.Binding, token.Pos, string, bool) {
	line := n.d.lineText(p.Line)
	col := len([]rune(utf16Prefix(line, p.Character))) + 1
	at := func(start token.Pos, name string) bool {
		w := len([]rune(name))
		// A cursor just past the name belongs to it, as for hover.
		return start.Line == p.Line+1 && col >= start.Col && col <= start.Col+w
	}
	for _, u := range n.uses {
		if u.B != nil && at(u.Pos, u.Name) {
			return u.B, u.Pos, u.Name, true
		}
	}
	for b, ps := range n.named {
		for _, q := range ps {
			if at(q, b.Name) {
				return b, q, b.Name, true
			}
		}
	}
	return nil, token.Pos{}, "", false
}

// freeAt reports a recorded occurrence at p that reaches no binding, for the message
// that says why it cannot be renamed.
func (n *names) freeAt(p position) (string, bool) {
	line := n.d.lineText(p.Line)
	col := len([]rune(utf16Prefix(line, p.Character))) + 1
	for _, u := range n.uses {
		w := len([]rune(u.Name))
		if u.B == nil && u.Pos.Line == p.Line+1 && col >= u.Pos.Col && col <= u.Pos.Col+w {
			return u.Name, true
		}
	}
	return "", false
}

// members is every binding in b's group.
func (n *names) members(b *resolve.Binding) map[*resolve.Binding]bool {
	out := map[*resolve.Binding]bool{}
	rep := n.group[b]
	for o, r := range n.group {
		if r == rep {
			out[o] = true
		}
	}
	return out
}

// occurrence is one place a group's name is spelled.
type occurrence struct {
	pos   token.Pos
	name  string
	short bool // a `{name}` pattern entry: the key is spelled by the same name
	decl  bool // where a binding is created
}

func (n *names) occurrences(b *resolve.Binding) []occurrence {
	group := n.members(b)
	var out []occurrence
	for _, u := range n.uses {
		if u.B != nil && group[u.B] {
			out = append(out, occurrence{pos: u.Pos, name: u.Name, short: u.Kind == resolve.Short, decl: u.Pos == u.B.Pos})
		}
	}
	for o := range group {
		for _, q := range n.named[o] {
			out = append(out, occurrence{pos: q, name: o.Name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return posLess(out[i].pos, out[j].pos) })
	return out
}

func (n *names) span(o occurrence) rng {
	return rng{
		Start: n.d.lspPosition(o.pos.Line, o.pos.Col),
		End:   n.d.lspPosition(o.pos.Line, o.pos.Col+len([]rune(o.name))),
	}
}

// references answers `textDocument/references`: every place the binding under the cursor
// is spelled, its declarations only when asked for. A name no binding answers — a
// builtin, a method — has no references to give.
func references(d *document, p position, withDecl bool) []location {
	n := namesOf(d)
	if n == nil {
		return nil
	}
	b, _, _, ok := n.target(p)
	if !ok {
		return nil
	}
	out := []location{}
	for _, o := range n.occurrences(b) {
		if o.decl && !withDecl {
			continue
		}
		out = append(out, location{URI: d.uri, Range: n.span(o)})
	}
	return out
}

// renameError is a rename the server refuses, with the sentence the editor shows.
type renameError struct{ msg string }

func (e *renameError) Error() string { return e.msg }

func refuse(format string, a ...any) *renameError {
	return &renameError{fmt.Sprintf(format, a...)}
}

// renamable finds the binding at p and checks it is one a rename may change, before any
// new name is involved: what prepareRename answers.
func (n *names) renamable(p position) (*resolve.Binding, occurrence, *renameError) {
	if n.res.Errors > 0 {
		return nil, occurrence{}, refuse("the file has errors: fix them first, because rename follows the compiler's reading of it")
	}
	b, at, name, ok := n.target(p)
	if !ok {
		if free, ok := n.freeAt(p); ok {
			return nil, occurrence{}, refuse("'%s' is not a name this file binds: a builtin, a method or a field cannot be renamed here", free)
		}
		return nil, occurrence{}, refuse("there is no name here that this file binds")
	}
	exported := n.exported()
	group := n.members(b)
	for o := range group {
		switch o.Kind {
		case resolve.Module:
			return nil, occurrence{}, refuse("'%s' is the built-in module it includes, and a built-in module's name cannot be chosen", o.Name)
		case resolve.It:
			return nil, occurrence{}, refuse("'it' is the parameter of a closure with no parameter list: write `{ (name) -> … }` to give it a name")
		case resolve.Field:
			return nil, occurrence{}, refuse("'%s' is a record field: a field is read through values, as m.%s, which the server cannot follow", o.Name, o.Name)
		}
		if o.Scope.Parent == nil && exported[o.Name] {
			return nil, occurrence{}, refuse("'%s' is exported: the files that include this one would still use the old name", o.Name)
		}
		if o.Kind == resolve.Param {
			if owner := n.paramOwner(o); owner != "" && exported[owner] {
				return nil, occurrence{}, refuse("'%s' is a parameter of the exported '%s', which a file that includes this one may pass by name", o.Name, owner)
			}
		}
	}
	sure := n.surelyFunction(b)
	for _, u := range n.uses {
		if u.Kind == resolve.MethodLocal && u.B != nil && group[u.B] && !sure {
			return nil, occurrence{}, refuse("'.%s' on line %d may call '%s' or may be the method or field of that name, which depends on the value: rename cannot tell which", u.Name, u.Pos.Line, u.Name)
		}
	}
	if b.Kind == resolve.Param && n.escapes(b) {
		for _, a := range n.indirect {
			if a.Name == b.Name {
				return nil, occurrence{}, refuse("the call on line %d passes '%s' by name to a function the server cannot identify, which may be this one", a.NamePos.Line, a.Name)
			}
		}
	}
	return b, occurrence{pos: at, name: name}, nil
}

// exported is every name the file's top level exports (§12.8).
func (n *names) exported() map[string]bool {
	out := map[string]bool{}
	for _, s := range n.tree.Stmts {
		if e, ok := s.(*ast.ExportDecl); ok {
			for _, name := range e.Names {
				out[name] = true
			}
		}
	}
	return out
}

// paramOwner is the name of the top-level `fn` whose parameter b is, or "".
func (n *names) paramOwner(b *resolve.Binding) string {
	for _, s := range n.tree.Stmts {
		if e, ok := s.(*ast.ExportDecl); ok && e.Decl != nil {
			s = e.Decl
		}
		if f, ok := s.(*ast.FnDecl); ok {
			for _, p := range f.Params {
				if p.NamePos == b.Pos {
					return f.Name
				}
			}
		}
	}
	return ""
}

// surelyFunction reports whether every binding in b's group is a `fn` that nothing writes
// again, so a `.name` the run time tries it for always reaches it (§4.3) — unless a record
// field has the name, which comes first on its shape.
func (n *names) surelyFunction(b *resolve.Binding) bool {
	group := n.members(b)
	for o := range group {
		if o.Kind != resolve.Fn {
			return false
		}
	}
	for _, u := range n.uses {
		if u.B != nil && group[u.B] && u.Write {
			return false
		}
	}
	fieldNamed := false
	ast.Walk(n.tree, func(x ast.Node) bool {
		if r, ok := x.(*ast.RecordDecl); ok {
			for _, f := range r.Fields {
				if f.Name == b.Name {
					fieldNamed = true
				}
			}
		}
		return !fieldNamed
	})
	return !fieldNamed
}

// escapes reports whether the function whose parameter b is may be called somewhere the
// server cannot see: a closure, or a `fn` whose name is used other than as the function
// of a call.
func (n *names) escapes(b *resolve.Binding) bool {
	var fnPos token.Pos
	found := false
	ast.Walk(n.tree, func(x ast.Node) bool {
		if f, ok := x.(*ast.FnDecl); ok {
			for _, p := range f.Params {
				if p.NamePos == b.Pos {
					fnPos, found = f.NamePos, true
				}
			}
		}
		return !found
	})
	if !found || !fnPos.IsValid() {
		return true
	}
	u, ok := n.useAt(fnPos)
	if !ok || u.B == nil {
		return true
	}
	callees := map[token.Pos]bool{}
	ast.Walk(n.tree, func(x ast.Node) bool {
		switch c := x.(type) {
		case *ast.CallExpr:
			if id, ok := c.Fn.(*ast.Ident); ok {
				callees[id.Start] = true
			}
		case *ast.MethodCall:
			callees[c.NamePos] = true
		}
		return true
	})
	group := n.members(u.B)
	for _, v := range n.uses {
		if v.B != nil && group[v.B] && v.Pos != v.B.Pos && !callees[v.Pos] {
			return true
		}
	}
	return len(group) > 1
}

// prepareRename answers `textDocument/prepareRename`: the name a rename would change,
// or why there is none.
func prepareRename(d *document, p position) (*prepareRenameResult, *renameError) {
	n := namesOf(d)
	if n == nil {
		return nil, refuse("the file does not parse: rename follows the compiler's reading of it")
	}
	_, o, err := n.renamable(p)
	if err != nil {
		return nil, err
	}
	return &prepareRenameResult{Range: n.span(o), Placeholder: o.name}, nil
}

// rename answers `textDocument/rename` with the edits, checked: the renamed text must
// compile, and every name in it must reach what the same name reached before.
func rename(d *document, p position, newName string) ([]textEdit, *renameError) {
	n := namesOf(d)
	if n == nil {
		return nil, refuse("the file does not parse: rename follows the compiler's reading of it")
	}
	b, _, err := n.renamable(p)
	if err != nil {
		return nil, err
	}
	if e := validName(newName); e != nil {
		return nil, e
	}
	if newName == b.Name {
		return []textEdit{}, nil
	}
	var edits []textEdit
	for _, o := range n.occurrences(b) {
		text := newName
		if o.short {
			text = o.name + ": " + newName
		}
		edits = append(edits, textEdit{Range: n.span(o), NewText: text})
	}
	if e := n.check(b, newName, edits); e != nil {
		return nil, e
	}
	return edits, nil
}

// validName refuses what is not one identifier: a keyword, two words, a `$global`.
func validName(s string) *renameError {
	toks, _, _, _ := lexer.Scan("", s)
	if len(toks) == 2 && toks[0].Kind == token.IDENT && toks[0].Value == s && toks[1].Kind == token.EOF {
		return nil
	}
	if len(toks) == 2 && toks[1].Kind == token.EOF && toks[0].Value == "" {
		return refuse("'%s' is a keyword", s)
	}
	return refuse("'%s' is not a name: a name is one identifier", s)
}

// check applies the edits to a copy of the text, compiles it, and compares what each
// name reaches with the original, in source order: the edits change the length of names
// but never their order. A name that now reaches a different binding, a builtin it did
// not reach before, or none, is a rename that changes the program.
func (n *names) check(b *resolve.Binding, newName string, edits []textEdit) *renameError {
	text := applyEdits(n.d, edits)
	res := resolveText(n.d.name(), text)
	if res == nil || res.Errors > 0 {
		return refuse("renaming '%s' to '%s' would not compile", b.Name, newName)
	}
	group := n.members(b)
	after := sortedUses(res.Uses)
	if len(after) != len(n.uses) {
		return refuse("renaming '%s' to '%s' would change how the file reads", b.Name, newName)
	}
	newGroups := groups(res.Bindings)
	fwd := map[*resolve.Binding]*resolve.Binding{}
	back := map[*resolve.Binding]*resolve.Binding{}
	reps := map[*resolve.Binding]*resolve.Binding{}
	same := func(x, y *resolve.Binding) bool {
		if x == nil || y == nil {
			return x == nil && y == nil
		}
		if f, ok := fwd[x]; ok && f != y {
			return false
		}
		if g, ok := back[y]; ok && g != x {
			return false
		}
		fwd[x], back[y] = y, x
		if r, ok := reps[n.group[x]]; ok && r != newGroups[y] {
			return false
		}
		reps[n.group[x]] = newGroups[y]
		return true
	}
	kind := func(k resolve.UseKind) resolve.UseKind {
		if k == resolve.Short {
			return resolve.Name
		}
		return k
	}
	for i, u := range n.uses {
		v := after[i]
		want := u.Name
		if u.B != nil && group[u.B] {
			want = newName
		}
		if v.Name != want || kind(u.Kind) != kind(v.Kind) || u.Write != v.Write || !same(u.B, v.B) {
			return refuse("renaming '%s' to '%s' would change what the '%s' on line %d refers to", b.Name, newName, v.Name, v.Pos.Line)
		}
	}
	return nil
}

// applyEdits is the text of d with non-overlapping edits applied.
func applyEdits(d *document, edits []textEdit) string {
	sorted := append([]textEdit(nil), edits...)
	sort.Slice(sorted, func(i, j int) bool { return before(sorted[j].Range.Start, sorted[i].Range.Start) })
	text := d.text
	for _, e := range sorted {
		start, end := d.offset(e.Range.Start), d.offset(e.Range.End)
		text = text[:start] + e.NewText + text[end:]
	}
	return text
}
