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
//   - A name inside a function body is looked up when the body runs, not where it is
//     written (§8.2). By then the code around the function may have made a binding of
//     that name the compile pass did not see yet: a body's `x = 1` then writes it, its
//     `x` and `defined(x)` read it, and its `len(xs)` calls it when it holds a function
//     (§8.7). Such an occurrence is joined to those later bindings.
//   - A named argument names a parameter of the callee (§8.7), which is known only where
//     the callee is a `fn` or `record` the file declares and never writes again.
//
// Every rename is checked by compiling the renamed text and comparing what each name
// reaches with what it reached before. A new name that a builtin, a method or another
// binding already answers somewhere in the file changes the program, and is refused.

// codeRequestFailed is the protocol's "the request was valid and could not be done",
// which an editor shows as the message it carries.
const codeRequestFailed = -32803

// free marks a stand-in node for an occurrence that reaches no binding at compile time:
// a builtin, a method, a name only bound later. It is joined to a binding when a later
// one may answer it at run time.
const free resolve.Kind = -1

// names is what the compile pass recorded for a document, with the tree it read.
type names struct {
	d    *document
	res  *resolve.Result
	tree *ast.Program
	uses []resolve.Use // in source order
	// node is, for each use, the binding it reaches or its free stand-in; rep maps a node
	// to its group's representative.
	node []*resolve.Binding
	rep  map[*resolve.Binding]*resolve.Binding
	held map[*resolve.Binding]bool // the representatives of groups that hold a binding
	// named lists each named argument by the parameter it reaches, where its call's
	// callee is a `fn` or `record` of the file that nothing writes again; indirect holds
	// those of the other calls. strays lists, by each parameter of a callee the server tied a call
	// to, that call's named arguments that name none of its parameters: a rename of the
	// parameter to such a name would give it the argument. spreads and indirectSpreads
	// are the `**d` arguments, whose keys a rename cannot change.
	named           map[*resolve.Binding][]token.Pos
	strays          map[*resolve.Binding][]*ast.NamedArg
	indirect        []*ast.NamedArg
	spreads         map[*resolve.Binding][]token.Pos
	indirectSpreads []token.Pos
	direct          map[token.Pos]bool // the callee positions named arguments were tied at
	// paramAt and builtinAt are the positions of parameter and field names, and of
	// `include name` of a built-in module (declSites).
	paramAt, builtinAt map[token.Pos]bool
	// assigns are the spans of the file's assignments: a name its target declares
	// exists only once its value has run.
	assigns []assignSpan
	decls   map[*resolve.Binding]fnDecl
	sure    map[*resolve.Binding]bool // surelyFunction, by group representative
	early   []earlyReadSite
}

// fnDecl is the parameter list of a `fn` or `record` binding, when calls of its name reach
// that declaration; ok is false otherwise.
type fnDecl struct {
	ps []ast.Param
	ok bool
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
	n.link()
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

func (n *names) link() {
	n.node, n.rep = link(n.res.Bindings, n.uses)
	n.held = map[*resolve.Binding]bool{}
	for _, b := range n.res.Bindings {
		n.held[n.rep[b]] = true
	}
}

// link gives each use a node and joins the nodes the run time may make one name: an
// occurrence inside a function body with every binding of its name that a scope
// enclosing the function makes and that the compile pass could not have picked —
// anywhere up the chain for an occurrence that reached nothing, or a local `=`, `fn` or
// `record` that writes outward; below the binding it reached otherwise. A local made by
// `:=`, a parameter, a loop, an arm or a `try` shadows, and is joined to nothing.
func link(bs []*resolve.Binding, uses []resolve.Use) ([]*resolve.Binding, map[*resolve.Binding]*resolve.Binding) {
	parent := map[*resolve.Binding]*resolve.Binding{}
	find := func(b *resolve.Binding) *resolve.Binding {
		for parent[b] != b {
			parent[b] = parent[parent[b]]
			b = parent[b]
		}
		return b
	}
	union := func(a, b *resolve.Binding) { parent[find(a)] = find(b) }
	byScope := map[*resolve.Scope][]*resolve.Binding{}
	for _, b := range bs {
		parent[b] = b
		byScope[b.Scope] = append(byScope[b.Scope], b)
	}
	nodes := make([]*resolve.Binding, len(uses))
	contracts := map[string]*resolve.Binding{}
	for i, u := range uses {
		x := u.B
		if x == nil {
			x = &resolve.Binding{Name: u.Name, Pos: u.Pos, Kind: free, Scope: u.Scope}
			parent[x] = x
		}
		nodes[i] = x
		// A contract is matched by spelling against every record, variant and enum the
		// run declares, wherever it stands (RFC 0010): it joins each shape binding of its
		// name, and the other contracts spelled the same, and nothing a scope walk finds.
		if u.Kind == resolve.Contract {
			if c, ok := contracts[u.Name]; ok {
				union(x, c)
			} else {
				contracts[u.Name] = x
				for _, o := range bs {
					if o.Name == u.Name && (o.Kind == resolve.Record || o.Kind == resolve.Enum) {
						union(x, o)
					}
				}
			}
			continue
		}
		fn := u.Scope
		for fn != nil && !fn.Func {
			fn = fn.Parent
		}
		if fn == nil {
			continue
		}
		var stop *resolve.Scope
		switch {
		case u.B == nil:
		case inScope(u.B.Scope, fn):
			// An include in a function body writes a name the file binds by the time
			// it runs, as `=` does (§12.8).
			if k := u.B.Kind; k != resolve.Assigned && k != resolve.Include && k != resolve.Module && k != resolve.Fn && k != resolve.Record && k != resolve.Enum {
				continue
			}
		default:
			stop = u.B.Scope
		}
		for s := fn.Parent; s != nil && s != stop; s = s.Parent {
			for _, o := range byScope[s] {
				if o.Name == u.Name {
					union(x, o)
				}
			}
		}
	}
	rep := make(map[*resolve.Binding]*resolve.Binding, len(parent))
	for b := range parent {
		rep[b] = find(b)
	}
	return nodes, rep
}

// inScope reports whether s is outer or a scope inside it.
func inScope(s, outer *resolve.Scope) bool {
	for ; s != nil; s = s.Parent {
		if s == outer {
			return true
		}
	}
	return false
}

// runsIn reports whether code in scope s runs where it is written within outer: s is
// outer, or a block nested in it with no function body between, whose code runs when
// it is called.
func runsIn(s, outer *resolve.Scope) bool {
	for ; s != nil; s = s.Parent {
		if s == outer {
			return true
		}
		if s.Func {
			return false
		}
	}
	return false
}

// groupOf is the representative of use i's group, or nil when the group holds only free
// occurrences: a name nothing in the file binds.
func (n *names) groupOf(i int) *resolve.Binding {
	if r := n.rep[n.node[i]]; n.held[r] {
		return r
	}
	return nil
}

// members is every binding in b's group, free stand-ins left out.
func (n *names) members(b *resolve.Binding) map[*resolve.Binding]bool {
	out := map[*resolve.Binding]bool{}
	rep := n.rep[b]
	for _, o := range n.res.Bindings {
		if n.rep[o] == rep {
			out[o] = true
		}
	}
	return out
}

// inGroup reports whether use i belongs to b's group.
func (n *names) inGroup(i int, b *resolve.Binding) bool { return n.rep[n.node[i]] == n.rep[b] }

// useAt is the index of the occurrence the compile pass recorded at a position.
func (n *names) useAt(p token.Pos) (int, bool) {
	i := sort.Search(len(n.uses), func(i int) bool { return !posLess(n.uses[i].Pos, p) })
	if i < len(n.uses) && n.uses[i].Pos == p {
		return i, true
	}
	return 0, false
}

// stable reports whether b's group is b alone, declared once and never written again, so
// what a call of its name reaches is b's declaration.
func (n *names) stable(b *resolve.Binding) bool {
	if len(n.members(b)) != 1 {
		return false
	}
	for i, u := range n.uses {
		if u.Write && n.inGroup(i, b) {
			return false
		}
	}
	return true
}

// callee is the parameter list a call reaches, when its function is a `fn` or `record` of
// the file that nothing writes again: by name, by a `.name` the compiler made a call of
// it, or by a `.name` that is also a method when the binding is surely a function (§4.3).
func (n *names) callee(at token.Pos) ([]ast.Param, bool) {
	i, ok := n.useAt(at)
	if !ok {
		return nil, false
	}
	u := n.uses[i]
	if u.B == nil || (u.B.Kind != resolve.Fn && u.B.Kind != resolve.Record) {
		return nil, false
	}
	switch u.Kind {
	case resolve.Name, resolve.Method:
	case resolve.MethodLocal:
		if !n.surelyFunction(u.B) {
			return nil, false
		}
	default:
		return nil, false
	}
	d := n.declOf(u.B)
	return d.ps, d.ok
}

// declOf finds b's declaration once per binding: a file with many calls of one `fn`
// would otherwise walk the tree once per call.
func (n *names) declOf(b *resolve.Binding) fnDecl {
	if d, ok := n.decls[b]; ok {
		return d
	}
	var d fnDecl
	if n.stable(b) {
		ast.Walk(n.tree, func(x ast.Node) bool {
			switch x := x.(type) {
			case *ast.FnDecl:
				if b.Kind == resolve.Fn && x.NamePos == b.Pos {
					d = fnDecl{x.Params, true}
				}
			case *ast.RecordDecl:
				if b.Kind == resolve.Record && x.NamePos == b.Pos {
					d = fnDecl{x.Fields, true}
				}
			}
			return !d.ok
		})
	}
	if n.decls == nil {
		n.decls = map[*resolve.Binding]fnDecl{}
	}
	n.decls[b] = d
	return d
}

// namedArgs fills the named-argument tables.
func (n *names) namedArgs() {
	n.named = map[*resolve.Binding][]token.Pos{}
	n.strays = map[*resolve.Binding][]*ast.NamedArg{}
	n.spreads = map[*resolve.Binding][]token.Pos{}
	n.direct = map[token.Pos]bool{}
	params := map[token.Pos]*resolve.Binding{}
	for _, b := range n.res.Bindings {
		if b.Kind == resolve.Param || b.Kind == resolve.Field {
			params[b.Pos] = b
		}
	}
	for _, u := range n.uses {
		// A parameter that takes over a binding an earlier default assigned is a write
		// to it (reusedParam); its named arguments still reach that binding.
		if _, ok := params[u.Pos]; !ok && u.Write && u.B != nil {
			params[u.Pos] = u.B
		}
	}
	visit := func(at token.Pos, named bool, args []ast.NamedArg) {
		var ps []ast.Param
		ok := false
		if named {
			ps, ok = n.callee(at)
		}
		if ok {
			n.direct[at] = true
		}
		for i := range args {
			a := &args[i]
			if a.Spread {
				if !ok {
					n.indirectSpreads = append(n.indirectSpreads, a.NamePos)
					continue
				}
				for _, p := range ps {
					if b := params[p.NamePos]; b != nil {
						n.spreads[b] = append(n.spreads[b], a.NamePos)
					}
				}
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
			switch {
			case !ok:
				n.indirect = append(n.indirect, a)
			case !matched:
				// A tied call reaches only its callee, so a name none of its parameters
				// has can matter to no other function.
				for _, p := range ps {
					if b := params[p.NamePos]; b != nil {
						n.strays[b] = append(n.strays[b], a)
					}
				}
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

// sourceCol is the compiler's column of a protocol position on its line: runes, counted
// after the byte-order mark the compiler does not see (§3.1). A position before that
// mark is column 0, which stands on no name.
func (n *names) sourceCol(p position) int {
	line := n.d.lineText(p.Line)
	prefix := utf16Prefix(line, p.Character)
	skipped := len(line) - len(n.d.sourceLine(p.Line))
	if len(prefix) < skipped {
		return 0
	}
	if len(prefix) == skipped {
		return 1
	}
	return len([]rune(prefix[skipped:])) + 1
}

// covers reports whether the cursor at p stands on the name at start. A cursor just past
// the name belongs to it, as for hover.
func (n *names) covers(p position, start token.Pos, name string) bool {
	if start.Line != p.Line+1 {
		return false
	}
	col := n.sourceCol(p)
	return col >= start.Col && col <= start.Col+len([]rune(name))
}

// target is the binding named at a position: a recorded occurrence of one, a free
// occurrence the run time may answer with one, or a named argument of a call to a `fn`
// or `record` of the file.
func (n *names) target(p position) (*resolve.Binding, token.Pos, string, bool) {
	for i, u := range n.uses {
		if !n.covers(p, u.Pos, u.Name) {
			continue
		}
		if u.B != nil {
			return u.B, u.Pos, u.Name, true
		}
		if r := n.groupOf(i); r != nil {
			for b := range n.members(r) {
				return b, u.Pos, u.Name, true
			}
		}
	}
	for b, ps := range n.named {
		for _, q := range ps {
			if n.covers(p, q, b.Name) {
				return b, q, b.Name, true
			}
		}
	}
	return nil, token.Pos{}, "", false
}

// freeAt reports a recorded occurrence at p that reaches no binding, for the message
// that says why it cannot be renamed.
func (n *names) freeAt(p position) (string, bool) {
	for _, u := range n.uses {
		if u.B == nil && u.Kind != resolve.Contract && n.covers(p, u.Pos, u.Name) {
			return u.Name, true
		}
	}
	return "", false
}

// occurrence is one place a group's name is spelled.
type occurrence struct {
	pos   token.Pos
	name  string
	short bool // a `{name}` pattern entry: the key is spelled by the same name
	decl  bool // where a binding is created
}

func (n *names) occurrences(b *resolve.Binding) []occurrence {
	var out []occurrence
	n.declSites()
	for i, u := range n.uses {
		if n.inGroup(i, b) {
			decl := u.B != nil && (u.Pos == u.B.Pos || u.Write && (n.paramAt[u.Pos] || n.builtinAt[u.Pos]))
			out = append(out, occurrence{pos: u.Pos, name: u.Name, short: u.Kind == resolve.Short, decl: decl})
		}
	}
	for o := range n.members(b) {
		for _, q := range n.named[o] {
			out = append(out, occurrence{pos: q, name: o.Name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return posLess(out[i].pos, out[j].pos) })
	return out
}

// reachableOccurrences is the occurrences of g's group that may reach b's variable. When
// g is a declaration that might not run inside b's scope, an occurrence that runs in g's
// scope (runsIn) from where g surely exists (Sure) reaches g whatever ran before, so it
// is left out.
func (n *names) reachableOccurrences(g, b *resolve.Binding) []occurrence {
	all := n.occurrences(g)
	if !g.Maybe || !g.Sure.IsValid() {
		return all
	}
	inside := false
	for o := range n.members(b) {
		if g.Scope != o.Scope && inScope(g.Scope, o.Scope) {
			inside = true
			break
		}
	}
	if !inside {
		return all
	}
	sure := n.activeAt(g.Sure)
	drop := map[token.Pos]bool{}
	for i, u := range n.uses {
		if n.inGroup(i, g) && runsIn(u.Scope, g.Scope) && (u.Pos == g.Sure || later(n.activeAt(u.Pos), sure)) {
			drop[u.Pos] = true
		}
	}
	out := all[:0]
	for _, o := range all {
		if !drop[o.pos] {
			out = append(out, o)
		}
	}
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
	var occ []occurrence
	occ = n.occurrences(b)
	for _, g := range n.mayReach(b) {
		occ = append(occ, n.reachableOccurrences(g, b)...)
	}
	// A compound target whose value declares its binding first reads the variable of
	// that name that exists before the value runs (earlyReads).
	group := n.members(b)
	for _, e := range n.earlyReads() {
		for _, k := range e.reads {
			if group[k] && !hasOccurrence(occ, e.at) {
				occ = append(occ, occurrence{pos: e.at, name: e.use.Name})
				break
			}
		}
	}
	sort.Slice(occ, func(i, j int) bool { return posLess(occ[i].pos, occ[j].pos) })
	for _, o := range occ {
		if o.decl && !withDecl {
			continue
		}
		out = append(out, location{URI: d.uri, Range: n.span(o)})
	}
	return out
}

func hasOccurrence(occ []occurrence, at token.Pos) bool {
	for _, o := range occ {
		if o.pos == at {
			return true
		}
	}
	return false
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
		for _, u := range n.uses {
			if u.Kind == resolve.Contract && n.covers(p, u.Pos, u.Name) {
				return nil, occurrence{}, refuse("'%s' names no record, variant or enum of this file: a contract can be renamed only with the shape it names", u.Name)
			}
		}
		return nil, occurrence{}, refuse("there is no name here that this file binds")
	}
	exported := n.exported()
	group := n.members(b)
	if n.includesBuiltin(b) {
		return nil, occurrence{}, refuse("'%s' is the built-in module it includes, and a built-in module's name cannot be chosen", b.Name)
	}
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
			if e := n.paramRefusal(o, exported); e != nil {
				return nil, occurrence{}, e
			}
		}
	}
	if line := n.reusedParam(b); line > 0 {
		return nil, occurrence{}, refuse("an earlier parameter's default on line %d assigns '%s' before the parameter of that name is declared, and rename cannot follow the calls that pass it by name", line, b.Name)
	}
	if m := n.maybeShadow(group, b.Name); m != nil {
		return nil, occurrence{}, refuse("line %d declares '%s' where the declaration might not run, so which variable the uses of '%s' after it reach is known only at run time", m.Pos.Line, m.Name, m.Name)
	}
	if line := n.earlyRead(b.Name, group); line > 0 {
		return nil, occurrence{}, earlyReadRefusal(line, b.Name)
	}
	sure := n.surelyFunction(b)
	for i, u := range n.uses {
		if u.Kind == resolve.MethodLocal && n.inGroup(i, b) && !sure {
			return nil, occurrence{}, refuse("'.%s' on line %d may call '%s' or may be the method or field of that name, which depends on the value: rename cannot tell which", u.Name, u.Pos.Line, u.Name)
		}
	}
	return b, occurrence{pos: at, name: name}, nil
}

// earlyReadSite is a compound assignment, such as `x += (x := 1)`, whose value declares
// the binding its target reaches. The target is read before the value runs (§8.5), when
// that binding does not exist yet, so the read reaches whatever variable of that name
// exists then while the write reaches the new one: one token stands for two variables.
type earlyReadSite struct {
	at     token.Pos
	use    resolve.Use        // the target, recorded against the binding the value declares
	lo, hi int                // the value's offsets
	reads  []*resolve.Binding // the bindings the read may reach, innermost first
	// stop is the scope of the binding the read surely reaches, or nil when none surely
	// stands in front: a binding beyond it is never read there.
	stop *resolve.Scope
	read runKey
	// path is the scopes the read looks through, innermost first, up to stop; deferred
	// marks those past a function body, whose bindings may exist whenever it runs.
	path []earlyScope
}

type earlyScope struct {
	s        *resolve.Scope
	deferred bool
}

// existsAt reports whether binding k exists when code at run key at runs: it was
// declared before, or it is a top-level `fn`, `record`, `enum` or variant, which the
// file hoists (§8.2, RFC 0005).
func (n *names) existsAt(k *resolve.Binding, at runKey) bool {
	if k.Scope.Parent == nil && (k.Kind == resolve.Fn || k.Kind == resolve.Record || k.Kind == resolve.Enum) {
		for _, st := range n.tree.Stmts {
			switch d := st.(type) {
			case *ast.FnDecl:
				if d.NamePos == k.Pos {
					return true
				}
			case *ast.RecordDecl:
				if d.NamePos == k.Pos {
					return true
				}
			case *ast.EnumDecl:
				if d.NamePos == k.Pos {
					return true
				}
				for _, v := range d.Variants {
					if v.NamePos == k.Pos {
						return true
					}
				}
			}
		}
	}
	return later(at, n.activeAt(k.Pos))
}

// reaches reports whether the early read at e could reach binding k, were k named as the
// target is: k's scope is one it looks through, and k is declared before the read runs or
// past a function body.
func (n *names) reaches(e earlyReadSite, k *resolve.Binding) bool {
	if e.lo <= k.Pos.Offset && k.Pos.Offset < e.hi {
		return false
	}
	for _, p := range e.path {
		if p.s == k.Scope {
			return p.deferred || n.existsAt(k, e.read)
		}
	}
	return false
}

// earlyReads lists the file's early-read sites.
func (n *names) earlyReads() []earlyReadSite {
	if n.early != nil {
		return n.early
	}
	n.early = []earlyReadSite{}
	ast.Walk(n.tree, func(x ast.Node) bool {
		a, ok := x.(*ast.AssignExpr)
		if !ok || a.Op == token.ASSIGN || a.Op == token.DECLARE {
			return true
		}
		t, ok := a.Target.(*ast.Ident)
		if !ok {
			return true
		}
		i, ok := n.useAt(t.Start)
		if !ok || n.uses[i].B == nil {
			return true
		}
		u := n.uses[i]
		lo, hi := a.Value.Pos().Offset, a.Value.End().Offset
		if d := u.B.Pos.Offset; d < lo || hi <= d {
			return true
		}
		site := earlyReadSite{at: t.Start, use: u, lo: lo, hi: hi}
		read := n.activeAt(t.Start)
		site.read = read
		// Past a function body the code runs when the function is called, which may be
		// before or after any declaration there: every binding of the name may be read,
		// and none surely stands in front of the ones beyond it.
		deferred := false
		for s := u.Scope; s != nil && site.stop == nil; s = s.Parent {
			site.path = append(site.path, earlyScope{s, deferred})
			for _, k := range n.res.Bindings {
				if k.Name != u.Name || k.Scope != s || (lo <= k.Pos.Offset && k.Pos.Offset < hi) {
					continue
				}
				if !deferred && !n.existsAt(k, read) {
					continue // declared only after the read has run
				}
				site.reads = append(site.reads, k)
				if !deferred && k.Sure.IsValid() && later(read, n.activeAt(k.Sure)) {
					site.stop = s
				}
			}
			if s.Func {
				deferred = true
			}
		}
		n.early = append(n.early, site)
		return true
	})
	return n.early
}

// earlyRead is the line of an early-read site of name where a rename of group would
// change what the target reads or writes, or 0: group holds the binding the value
// declares, or a binding the read could reach under that name.
func (n *names) earlyRead(name string, group map[*resolve.Binding]bool) int {
	for _, e := range n.earlyReads() {
		if e.use.Name != name {
			continue
		}
		for o := range group {
			if o == e.use.B || n.reaches(e, o) {
				return e.at.Line
			}
		}
	}
	return 0
}

func earlyReadRefusal(line int, name string) *renameError {
	return refuse("line %d reads '%s' before its value declares '%s', so the read and the write reach different variables, which one name cannot keep apart", line, name, name)
}

// paramRefusal says why parameter b cannot be renamed, if it cannot: a call passes it
// through `**`, whose keys a rename cannot change, or its function may be called where
// the server cannot see the call — by a value the server cannot follow, or from a file
// that includes this one.
func (n *names) paramRefusal(b *resolve.Binding, exported map[string]bool) *renameError {
	if owner := n.paramOwner(b); owner != "" && exported[owner] {
		return refuse("'%s' is a parameter of the exported '%s', which a file that includes this one may pass by name", b.Name, owner)
	}
	if ps := n.spreads[b]; len(ps) > 0 {
		return refuse("the call on line %d passes named arguments with '**', whose keys rename cannot change", ps[0].Line)
	}
	if !n.escapes(b) {
		return nil
	}
	for _, a := range n.indirect {
		if a.Name == b.Name {
			return refuse("the call on line %d passes '%s' by name to a function the server cannot identify, which may be this one", a.NamePos.Line, a.Name)
		}
	}
	if len(n.indirectSpreads) > 0 {
		return refuse("the call on line %d passes named arguments with '**' to a function the server cannot identify, which may be this one", n.indirectSpreads[0].Line)
	}
	if len(exported) > 0 {
		return refuse("this file exports names, and a function used as a value may be called from a file that includes this one, passing '%s' by name", b.Name)
	}
	if n.includesScript() {
		return refuse("this file includes another script, and a function used as a value may be passed to it and called there, passing '%s' by name", b.Name)
	}
	return nil
}

// strayRefusal says why the group of b cannot take newName, if it cannot: a call that
// may reach the function of one of its parameters already passes newName by name. A
// call tied to that function names none of its parameters with it now and would name
// the renamed one after; a call the server cannot tie may reach another function, which
// the argument would leave for this one (§8.7).
func (n *names) strayRefusal(b *resolve.Binding, newName string) *renameError {
	for o := range n.members(b) {
		if o.Kind != resolve.Param {
			continue
		}
		for _, a := range n.strays[o] {
			if a.Name == newName {
				return refuse("the call on line %d passes '%s' by name, which names no parameter of its function now and would name this one after the rename", a.NamePos.Line, newName)
			}
		}
		if !n.escapes(o) {
			continue
		}
		for _, a := range n.indirect {
			if a.Name == newName {
				return refuse("the call on line %d passes '%s' by name to a function the server cannot identify, which may be this one", a.NamePos.Line, newName)
			}
		}
	}
	return nil
}

// maybeShadow is a binding spelled name, created where its declaration might not run
// (resolve.Binding.Maybe), that is in the group, or that stands inside a member's scope
// and is reached by more than its own declaration; nil when there is none. Until that
// declaration runs, the occurrences that reach it reach the enclosing variable instead:
// the compile pass records one answer, and a rename checked against it could change which
// variable a write reaches. name is the group's name, or the name a rename would give it.
func (n *names) maybeShadow(group map[*resolve.Binding]bool, name string) *resolve.Binding {
	for _, m := range n.res.Bindings {
		if !m.Maybe || m.Name != name {
			continue
		}
		if group[m] {
			return m
		}
		if !n.reachedPast(m) {
			continue
		}
		for o := range group {
			if inScope(m.Scope, o.Scope) {
				return m
			}
		}
	}
	return nil
}

// reachedPast reports whether an occurrence other than b's own declaration reaches b's
// group while b may not exist: a declaration that never runs changes nothing if nothing
// else uses the name, and an occurrence that runs in b's scope (runsIn) from where b
// surely exists (Sure) reaches b whatever ran before.
func (n *names) reachedPast(b *resolve.Binding) bool {
	var sure runKey
	if b.Sure.IsValid() {
		sure = n.activeAt(b.Sure)
	}
	for i, u := range n.uses {
		if u.Pos == b.Pos || u.Pos == b.Sure || !n.inGroup(i, b) {
			continue
		}
		if sure != nil && runsIn(u.Scope, b.Scope) && later(n.activeAt(u.Pos), sure) {
			continue
		}
		return true
	}
	return false
}

// mayReach is the groups besides b's own whose occurrences may reach b's variable at run
// time, because a declaration that might not run stands between them (maybeShadow): the
// groups of such declarations inside b's group's scopes, and, for a group that holds
// one, the same-name bindings around it. References lists their occurrences too.
func (n *names) mayReach(b *resolve.Binding) []*resolve.Binding {
	group := n.members(b)
	seen := map[*resolve.Binding]bool{n.rep[b]: true}
	var out []*resolve.Binding
	add := func(o *resolve.Binding) {
		if r := n.rep[o]; !seen[r] {
			seen[r] = true
			out = append(out, o)
		}
	}
	for _, m := range n.res.Bindings {
		if m.Name != b.Name || group[m] {
			continue
		}
		for o := range group {
			if m.Maybe && n.reachedPast(m) && inScope(m.Scope, o.Scope) && !n.shadowed(m, o) ||
				o.Maybe && n.reachedPast(o) && m.Scope != o.Scope && inScope(o.Scope, m.Scope) && !n.shadowed(o, m) {
				add(m)
				break
			}
		}
	}
	return out
}

// assignSpan is an assignment: its target runs from start to target, its value ends at end.
type assignSpan struct{ start, target, end int }

// runKey orders names by when they run: keys compare element by element (later), and a
// binding declared at a name exists from its key on.
type runKey []int

// later reports whether a runs after b.
func later(a, b runKey) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}

// activeAt is the key of the name at pos. Each assignment's name target, destructuring's
// pattern or parameter's default that holds the name waits for its value, outermost
// first, so the key is the end of each such value and then the name's own offset: in
// `[xs[x := 0], xs[x]] = v` both indexes run after v, the first one first, and in
// `x := x` inside a pattern the read runs before the declaration it is the value of.
func (n *names) activeAt(pos token.Pos) runKey {
	if n.assigns == nil {
		n.assigns = []assignSpan{}
		ast.Walk(n.tree, func(x ast.Node) bool {
			switch a := x.(type) {
			case *ast.AssignExpr:
				// An index or field target runs before the value (§8.8): only a name
				// target waits for it.
				if _, ok := a.Target.(*ast.Ident); ok {
					n.assigns = append(n.assigns, assignSpan{a.Pos().Offset, a.Target.End().Offset, a.End().Offset})
				}
			case *ast.DestructureAssign:
				n.assigns = append(n.assigns, assignSpan{a.Pos().Offset, a.Pattern.End().Offset, a.End().Offset})
			case *ast.FnDecl:
				n.defaultSpans(a.Params)
			case *ast.FuncLit:
				n.defaultSpans(a.Params)
			case *ast.RecordDecl:
				n.defaultSpans(a.Fields)
			}
			return true
		})
	}
	var in []assignSpan
	for _, a := range n.assigns {
		if a.start <= pos.Offset && pos.Offset <= a.target && a.end > pos.Offset {
			in = append(in, a)
		}
	}
	sort.Slice(in, func(i, j int) bool { return in[i].start < in[j].start })
	key := make(runKey, 0, len(in)+1)
	for _, a := range in {
		key = append(key, a.end)
	}
	return append(key, pos.Offset)
}

// defaultSpans adds a span for each parameter or record field with a default: the call
// binds it only once its default has run.
func (n *names) defaultSpans(ps []ast.Param) {
	for _, p := range ps {
		if p.Default != nil {
			n.assigns = append(n.assigns, assignSpan{p.NamePos.Offset, p.NamePos.Offset, p.Default.End().Offset})
		}
	}
}

// shadowed reports whether a binding that surely exists stands between inner, which
// may not have been made, and outer, whose scope encloses inner's: one spelled the same,
// in a scope strictly between the two, surely declared before inner's declaration runs
// (a declaration whose value is still running does not count, nor one that might not
// run). Until inner's declaration runs, its name then reaches that binding, never outer.
func (n *names) shadowed(inner, outer *resolve.Binding) bool {
	for _, k := range n.res.Bindings {
		if k.Name == inner.Name && k.Sure.IsValid() && later(n.activeAt(inner.Pos), n.activeAt(k.Sure)) &&
			k.Scope != inner.Scope && k.Scope != outer.Scope &&
			inScope(inner.Scope, k.Scope) && inScope(k.Scope, outer.Scope) {
			return true
		}
	}
	return false
}

// declSites finds, once, where the tree declares a parameter or a record field, and
// where it names a built-in module with `include name`. A declaration that takes over a
// binding made earlier in its scope is recorded as a write to that binding, so its kind
// alone does not say what it declares.
func (n *names) declSites() {
	if n.paramAt != nil {
		return
	}
	n.paramAt, n.builtinAt = map[token.Pos]bool{}, map[token.Pos]bool{}
	ast.Walk(n.tree, func(x ast.Node) bool {
		var ps []ast.Param
		switch f := x.(type) {
		case *ast.FnDecl:
			ps = f.Params
		case *ast.FuncLit:
			ps = f.Params
		case *ast.RecordDecl:
			ps = f.Fields
		case *ast.IncludeDecl:
			if !f.HasPath {
				n.builtinAt[f.NamePos] = true
			}
		}
		for _, p := range ps {
			n.paramAt[p.NamePos] = true
		}
		return true
	})
}

// reusedParam is the line of the earlier parameter's default whose assignment created a
// binding that a parameter in b's group takes over, or 0. Such a parameter is
// recorded as a write to that binding, not as a binding of its own, so rename cannot
// tell its named arguments from the binding's other uses.
func (n *names) reusedParam(b *resolve.Binding) int {
	n.declSites()
	for i, u := range n.uses {
		if u.Write && n.paramAt[u.Pos] && u.B != nil && u.B.Kind != resolve.Param && n.inGroup(i, b) {
			return u.B.Pos.Line
		}
	}
	return 0
}

// includesBuiltin reports whether an occurrence in b's group is the name of an
// `include name` of a built-in module, whatever binding that include writes.
func (n *names) includesBuiltin(b *resolve.Binding) bool {
	n.declSites()
	for i, u := range n.uses {
		if n.builtinAt[u.Pos] && n.inGroup(i, b) {
			return true
		}
	}
	return false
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
	rep := n.rep[b]
	if s, ok := n.sure[rep]; ok {
		return s
	}
	s := n.surelyFunctionNow(b)
	if n.sure == nil {
		n.sure = map[*resolve.Binding]bool{}
	}
	n.sure[rep] = s
	return s
}

func (n *names) surelyFunctionNow(b *resolve.Binding) bool {
	for o := range n.members(b) {
		if o.Kind != resolve.Fn {
			return false
		}
	}
	for i, u := range n.uses {
		if u.Write && n.inGroup(i, b) {
			return false
		}
	}
	// A file that exports names is as blind as one that includes a script: a file that
	// includes it may pass in a record of its own.
	return !n.fieldNamed(b.Name) && !n.includesScript() && len(n.exported()) == 0
}

// includesScript reports whether the file includes another script. A record that script
// exports may have a field of any name, which a `.name` reads in place of a function on
// that record's values (§4.3), and the server does not read the script to know.
// readsHost reports whether the file reads or writes a `$name` anywhere: a value the
// host binds may come from an earlier run, carrying a shape of any spelling (§9).
func (n *names) readsHost() bool {
	found := false
	ast.Walk(n.tree, func(x ast.Node) bool {
		if _, ok := x.(*ast.GlobalVar); ok {
			found = true
		}
		return !found
	})
	return found
}

func (n *names) includesScript() bool {
	found := false
	ast.Walk(n.tree, func(x ast.Node) bool {
		if in, ok := x.(*ast.IncludeDecl); ok && in.HasPath {
			found = true
		}
		return !found
	})
	return found
}

// contractCheck refuses a rename whose effect on a contract (RFC 0010) the file alone
// cannot show. The run matches a contract by spelling against every shape it declares,
// so a rename that carries contracts along is sound only when every shape of that
// spelling the run can see is a binding of this file that the rename also carries:
//   - an included script may declare a shape of the same spelling, which its values
//     carry into this file's contracts;
//   - `number` and `task` mean their kinds until a shape of their name has been declared
//     (§7.2), which a declaration in a function body may never be, so a contract of
//     either name, before or after, means the kind on some runs and the shape on others;
//   - a file that exports names may be included by one that declares a shape of the
//     same spelling and passes its values to an exported function's contract;
//   - a shape declared in a file that includes a script or exports names may reach a
//     contract of the other file, contract or no contract here;
//   - a `$name` the host binds may hold a shape from an earlier run, which a contract
//     here matches by its spelling, so neither may be renamed in a file that has one;
//   - a contract elsewhere already naming the new spelling would start to match;
//   - a shape declaration that writes a binding of another kind (`Money = 0` then
//     `record Money(x)`) is not joined to the contracts of its spelling, so a rename
//     from or to its spelling would leave it behind or bring it in.
func (n *names) contractCheck(b *resolve.Binding, newName string) *renameError {
	var contract *resolve.Use
	for i := range n.uses {
		if u := n.uses[i]; u.Kind == resolve.Contract && n.inGroup(i, b) {
			contract = &n.uses[i]
			break
		}
	}
	shapeAt := map[token.Pos]bool{}
	ast.Walk(n.tree, func(x ast.Node) bool {
		switch x := x.(type) {
		case *ast.RecordDecl:
			shapeAt[x.NamePos] = true
		case *ast.EnumDecl:
			shapeAt[x.NamePos] = true
		}
		return true
	})
	if contract != nil {
		if n.includesScript() {
			return refuse("a contract names '%s' on line %d, and it matches any record or enum of that name the run declares: this file includes another script, which may declare one, so renaming '%s' could change what the contract accepts", contract.Name, contract.Pos.Line, b.Name)
		}
		if len(n.exported()) > 0 {
			return refuse("a contract names '%s' on line %d, and it matches any record or enum of that name the run declares: this file exports names, and a file that includes it may declare one and pass its values here, so renaming '%s' could change what the contract accepts", contract.Name, contract.Pos.Line, b.Name)
		}
		if n.readsHost() {
			return refuse("a contract names '%s' on line %d, and it matches a record or enum by its name: this file reads host values, which may hold one from an earlier run, so renaming '%s' could change what the contract accepts", contract.Name, contract.Pos.Line, b.Name)
		}
		for _, k := range [...]string{b.Name, newName} {
			if k == "number" || k == "task" {
				return refuse("a contract names '%s' on line %d, and '%s' means its kind until a record or enum of that name has been declared, so renaming '%s' to '%s' could change what the contract accepts", contract.Name, contract.Pos.Line, k, b.Name, newName)
			}
		}
		// Every shape declaration of the old spelling must move with the contract, and none
		// of the new spelling may wait for it there.
		for i, u := range n.uses {
			if !shapeAt[u.Pos] || n.inGroup(i, b) {
				continue
			}
			if u.Name == contract.Name {
				return refuse("the contract '%s' on line %d also matches the record or enum declared on line %d, which writes a binding that is not a shape, so a rename could not carry it along", contract.Name, contract.Pos.Line, u.Pos.Line)
			}
			if u.Name == newName {
				return refuse("the record or enum '%s' declared on line %d writes a binding that is not a shape, and the contract on line %d would match it once renamed to '%s'", newName, u.Pos.Line, contract.Pos.Line, newName)
			}
		}
		for i, u := range n.uses {
			if u.Kind == resolve.Contract && u.Name == newName && !n.inGroup(i, b) {
				return refuse("the contract '%s' on line %d would match '%s' once renamed, which it does not match now", u.Name, u.Pos.Line, b.Name)
			}
		}
		return nil
	}
	declared := false
	for i, u := range n.uses {
		if shapeAt[u.Pos] && n.inGroup(i, b) {
			declared = true
			break
		}
	}
	if !declared {
		return nil
	}
	// A shape's values cross into other files, where a contract matches them by name.
	if n.includesScript() {
		return refuse("'%s' declares a record or enum, and its values may reach a contract in the script this file includes, which matches them by name: renaming it could change what that contract accepts", b.Name)
	}
	if len(n.exported()) > 0 {
		return refuse("'%s' declares a record or enum, and this file exports names: its values may reach a contract in a file that includes this one, which matches them by name, so renaming it could change what that contract accepts", b.Name)
	}
	if n.readsHost() {
		return refuse("'%s' declares a record or enum, and this file reads host values: a value the host keeps from an earlier run may carry it to a contract, which matches it by name, so renaming it could change what that contract accepts", b.Name)
	}
	for _, u := range n.uses {
		if u.Kind == resolve.Contract && u.Name == b.Name {
			return refuse("the contract '%s' on line %d matches the record or enum declared here by its name, but the declaration writes a binding that is not a shape, so a rename could not carry the contract along", u.Name, u.Pos.Line)
		}
		// A shape binding joins the contracts of its new name, which check compares.
		if u.Kind == resolve.Contract && u.Name == newName && b.Kind != resolve.Record && b.Kind != resolve.Enum {
			return refuse("the contract '%s' on line %d would match the record or enum declared here once renamed, but the declaration writes a binding that is not a shape, so the rename could not join them", u.Name, u.Pos.Line)
		}
	}
	return nil
}

// declaresEnum reports whether the file declares an enum anywhere (RFC 0005).
func (n *names) declaresEnum() bool {
	found := false
	ast.Walk(n.tree, func(x ast.Node) bool {
		if _, ok := x.(*ast.EnumDecl); ok {
			found = true
		}
		return !found
	})
	return found
}

// fieldNamed reports whether a record the file declares has a field of this name, which a
// `.name` reads in place of a function on that record's values (§4.3).
func (n *names) fieldNamed(name string) bool {
	found := false
	// An enum answers `.variants` before any function of that name (RFC 0005).
	if name == "variants" && n.declaresEnum() {
		return true
	}
	ast.Walk(n.tree, func(x ast.Node) bool {
		if r, ok := x.(*ast.RecordDecl); ok {
			for _, f := range r.Fields {
				if f.Name == name {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// escapes reports whether the function whose parameter b is may be called somewhere the
// server cannot tie to it: a closure or an anonymous `fn`, a `fn` that is written again
// or shares its name with a later binding, or one whose name is used other than as the
// function of a call the server tied to it.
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
	i, ok := n.useAt(fnPos)
	if !ok || n.uses[i].B == nil || !n.stable(n.uses[i].B) {
		return true
	}
	fb := n.uses[i].B
	for j, u := range n.uses {
		if n.inGroup(j, fb) && u.Pos != fb.Pos && !n.direct[u.Pos] {
			return true
		}
	}
	return false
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
	if e := n.strayRefusal(b, newName); e != nil {
		return nil, e
	}
	if m := n.maybeShadow(n.members(b), newName); m != nil {
		return nil, refuse("line %d declares '%s' where the declaration might not run, and until it runs the uses of '%s' after it would reach the renamed variable", m.Pos.Line, newName, newName)
	}
	if line := n.earlyRead(newName, n.members(b)); line > 0 {
		return nil, earlyReadRefusal(line, newName)
	}
	if n.fieldNamed(newName) {
		for i, u := range n.uses {
			if (u.Kind == resolve.Method || u.Kind == resolve.MethodLocal) && n.inGroup(i, b) {
				if newName == "variants" && n.declaresEnum() {
					return nil, refuse("an enum answers '.variants': on an enum, '.variants' on line %d would list its variants instead of calling '%s'", u.Pos.Line, b.Name)
				}
				return nil, refuse("a record field is named '%s': on that record's values, '.%s' on line %d would read the field instead of calling '%s'", newName, newName, u.Pos.Line, b.Name)
			}
		}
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
// not reach before, or none, is a rename that changes the program; so are two names the
// run time kept apart that it would now make one, or the reverse.
func (n *names) check(b *resolve.Binding, newName string, edits []textEdit) *renameError {
	// A name in a function body that reaches nothing when compiled is answered, until the
	// binding it is joined to exists, by a builtin or host function of its spelling:
	// renaming it would change which, or leave it answered by none.
	for i, u := range n.uses {
		if u.B == nil && u.Builtin && n.inGroup(i, b) {
			return refuse("the '%s' on line %d may run before the binding exists, and the builtin '%s' answers it until then", u.Name, u.Pos.Line, u.Name)
		}
	}
	if err := n.contractCheck(b, newName); err != nil {
		return err
	}
	text := applyEdits(n.d, edits)
	res := resolveText(n.d.name(), text)
	if res == nil || res.Errors > 0 {
		return refuse("renaming '%s' to '%s' would not compile", b.Name, newName)
	}
	after := sortedUses(res.Uses)
	if len(after) != len(n.uses) {
		return refuse("renaming '%s' to '%s' would change how the file reads", b.Name, newName)
	}
	// Nor may the new name be one a builtin answers there.
	for i, u := range n.uses {
		if u.B != nil || !n.inGroup(i, b) {
			continue
		}
		if after[i].Builtin {
			return refuse("the '%s' on line %d may run before the binding exists, and the builtin '%s' would answer it until then", u.Name, u.Pos.Line, newName)
		}
	}
	// A name can shadow a variant, or stop shadowing one, without changing what any name
	// refers to; it still turns a checked match into an ordinary one or back (RFC 0005).
	// Which enum is checked is compared by its place among the bindings.
	if !sameChecked(n.res, res) {
		return refuse("renaming '%s' to '%s' would change whether a match is checked over its enum", b.Name, newName)
	}
	// An enum answers `.variants` ahead of a function of that name, and the mark goes
	// with the spelling: renaming the function to or from `variants` would move a call
	// between the enum and the function (RFC 0005).
	if len(n.res.Variants) != len(res.Variants) {
		return refuse("renaming '%s' to '%s' would change whether an enum answers a '.variants' call", b.Name, newName)
	}
	// An included script may export an enum the server does not read, and on that enum
	// `.variants` lists its variants whatever function is named so.
	if (b.Name == "variants" || newName == "variants") && n.includesScript() {
		for i, u := range n.uses {
			if (u.Kind == resolve.Method || u.Kind == resolve.MethodLocal) && n.inGroup(i, b) {
				return refuse("this file includes another script, which may export an enum: on it, '.variants' lists its variants, so renaming '%s' to '%s' would change what the '.%s' on line %d does", b.Name, newName, u.Name, u.Pos.Line)
			}
		}
	}
	m := &names{d: n.d, res: res, uses: after}
	m.link()
	bind, group := bijection{}, bijection{}
	kind := func(k resolve.UseKind) resolve.UseKind {
		if k == resolve.Short {
			return resolve.Name
		}
		return k
	}
	for i, u := range n.uses {
		v := after[i]
		want := u.Name
		if n.inGroup(i, b) {
			want = newName
		}
		if v.Name != want || kind(u.Kind) != kind(v.Kind) || u.Write != v.Write || !bind.pair(u.B, v.B) || !group.pair(n.groupOf(i), m.groupOf(i)) {
			return refuse("renaming '%s' to '%s' would change what the '%s' on line %d refers to", b.Name, newName, v.Name, v.Pos.Line)
		}
	}
	return nil
}

// sameChecked reports whether two compiles of one file, before and after a rename, check
// the same matches over the same enums. The enum is told by its declaration's index
// among the bindings, which a rename does not reorder, since its position moves.
func sameChecked(before, after *resolve.Result) bool {
	if len(before.Checked) != len(after.Checked) {
		return false
	}
	if len(before.Checked) == 0 {
		return true
	}
	// Each result's bindings are indexed by position once, the first binding at a
	// position winning, so the comparison is linear in the file rather than in bindings
	// times matches.
	positions := func(r *resolve.Result) map[token.Pos]int {
		m := make(map[token.Pos]int, len(r.Bindings))
		for i, b := range r.Bindings {
			if _, ok := m[b.Pos]; !ok {
				m[b.Pos] = i
			}
		}
		return m
	}
	index := func(m map[token.Pos]int, at token.Pos) int {
		if !at.IsValid() {
			return -1
		}
		if i, ok := m[at]; ok {
			return i
		}
		return -2
	}
	bm, am := positions(before), positions(after)
	for i := range before.Checked {
		if index(bm, before.Checked[i]) != index(am, after.Checked[i]) {
			return false
		}
	}
	return true
}

// bijection pairs bindings of the text before a rename with bindings after it, and
// refuses a pair that breaks a one-to-one correspondence. nil pairs only with nil.
type bijection struct {
	fwd, back map[*resolve.Binding]*resolve.Binding
}

func (m *bijection) pair(x, y *resolve.Binding) bool {
	if x == nil || y == nil {
		return x == nil && y == nil
	}
	if m.fwd == nil {
		m.fwd, m.back = map[*resolve.Binding]*resolve.Binding{}, map[*resolve.Binding]*resolve.Binding{}
	}
	if f, ok := m.fwd[x]; ok && f != y {
		return false
	}
	if g, ok := m.back[y]; ok && g != x {
		return false
	}
	m.fwd[x], m.back[y] = y, x
	return true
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
