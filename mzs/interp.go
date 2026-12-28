package mzs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"mzs/internal/ast"
	"mzs/internal/lexer"
	"mzs/internal/parser"
	"mzs/internal/resolve"
	"mzs/internal/rx"
	"mzs/internal/token"
)

// The public entry points of §13.3 and the compile step of §6.3. Everything here
// upholds two promises: a *Program is immutable and may be run concurrently, and a
// script can never panic the host (A7) — Compile and Run both recover at the boundary
// and hand back an *Error.

// maxCompileErrors bounds one compilation's diagnostics, the same way §17 bounds the
// parser's: one bad line should cost one message, not a cascade.
const maxCompileErrors = 10

// New builds an interpreter. Register, RegisterModule and SetGlobal must all happen
// before the first Run (§13.3).
func New(opts Options) *Interp {
	in := &Interp{}
	in.initState(opts)
	return in
}

// Compile parses and compiles src. The result is immutable and safe for concurrent
// Runs; identical (name, src) pairs share one compilation through the program LRU.
func (in *Interp) Compile(name, src string) (p *Program, err error) {
	in.ensureState()
	key := name + "\x00" + src
	if cached, ok := in.progs.Get(key); ok {
		return cached, nil
	}
	defer func() {
		if r := recover(); r != nil {
			p, err = nil, internalError(name, r, in.opts.StrictWarnings)
		}
	}()

	file, perr := parser.Parse(name, src)
	if perr != nil {
		return nil, syntaxErrors(name, perr)
	}
	if file == nil {
		return nil, &Error{Kind: ErrKindSyntax, Msg: "empty parse result", File: name}
	}
	file.File = name

	warns, cerr := in.compilePass(name, src, file)
	if cerr != nil {
		return nil, cerr
	}
	warns = in.keepWarnings(name, src, warns)
	if in.opts.StrictWarnings {
		for _, w := range warns {
			return nil, (&Error{Kind: ErrKindSyntax, Msg: w.Msg, Fix: w.Fix}).At(name, w.Line, w.Col)
		}
	}
	p = newProgram(name, src, file, warns)
	in.progs.Add(key, p)
	return p, nil
}

// compilePass is §6.3. One walk compiles every regex literal, resolves UFCS, resolves
// every identifier, folds constants, rejects `==` against a regex literal and records
// the frame size of each scope. It runs before the *Program is published, which is why
// mutating the tree here is safe; nothing mutates it afterwards.
func (in *Interp) compilePass(name, src string, file *ast.Program) ([]Warning, error) {
	return in.compileRecorded(name, src, file, nil)
}

// compileRecorded is compilePass telling rec, when it is not nil, which binding each
// name reaches (internal/resolve).
func (in *Interp) compileRecorded(name, src string, file *ast.Program, rec *resolve.Recorder) ([]Warning, error) {
	first, warns, err := in.compileOnce(name, src, file, rec, nil)
	if first.redo == nil {
		return warns, err
	}
	// A record arm's guard was given the wrong extent before the walk said what its name
	// reaches (recordShape). The pass has mutated the tree, so compile a fresh parse again,
	// told the answer this time.
	again, perr := parser.Parse(name, src)
	if perr != nil || again == nil {
		return warns, err
	}
	again.File = file.File
	if rec != nil {
		*rec = resolve.Recorder{}
	}
	_, warns, err = in.compileOnce(name, src, again, rec, first)
	*file = *again
	return warns, err
}

// compileOnce is one compile pass; the compiler it returns says, in redo, which guarded
// record-pattern arms the walk resolved otherwise than collectRebinds guessed. A pass
// after one such, prev, is told those answers and reuses what prev read of the includes,
// so the loader is still called once per include.
func (in *Interp) compileOnce(name, src string, file *ast.Program, rec *resolve.Recorder, prev *compiler) (*compiler, []Warning, error) {
	c := &compiler{in: in, file: name, top: file.Stmts, src: src, rec: rec}
	c.collectFields(file)
	switch {
	case prev != nil:
		c.armKinds = prev.redo
		c.imports, c.importedFields, c.importFails, c.twice = prev.imports, prev.importedFields, prev.importFails, prev.twice
		c.enums, c.importedEnums = c.enums || prev.enums, prev.importedEnums
	case in.opts.CompileIncludes:
		c.collectImports(file)
	}
	c.collectBound(file)
	c.collectRebinds(file)
	c.push()
	// Top-level `fn`s and `record`s are hoisted, so a call may appear above its
	// declaration (§8.2, §7.8).
	for _, s := range file.Stmts {
		switch d := s.(type) {
		case *ast.FnDecl:
			if d.Name != "" {
				c.declare(d.Name)
				c.bindAt(d.Name, d.NamePos, resolve.Fn, resolve.Name)
				// A second declaration of the name writes the first one's binding, so
				// the first one's site is kept.
				if _, had := c.scope.decls[d.Name]; !had {
					c.noteDecl(d.Name, d.NamePos, "function")
				}
			}
		case *ast.RecordDecl:
			c.hoistRecord(d)
		case *ast.EnumDecl:
			// An enum hoists as its records do, and its own name with them (RFC 0005).
			if d.Name != "" {
				if !c.known(d.Name) {
					c.declare(d.Name)
					c.bindAt(d.Name, d.NamePos, resolve.Enum, resolve.Name)
					c.noteDecl(d.Name, d.NamePos, "enum")
				}
				c.declareEnum(d)
			}
			for _, v := range d.Variants {
				c.hoistRecord(v)
			}
		}
	}
	// A top-level `fn` replaces a record or an enum of its name, in whichever order they
	// stand: all three hoist.
	for _, s := range file.Stmts {
		if d, ok := s.(*ast.FnDecl); ok && d.Name != "" {
			c.declaredAsFn(d.Name)
		}
	}
	c.stmts(file.Stmts)
	file.FrameSize = c.scope.size
	c.pop()
	if len(c.errs) == 1 {
		return c, nil, c.errs[0]
	}
	if len(c.errs) > 0 {
		return c, nil, errors.Join(c.errs...)
	}
	return c, c.warns, nil
}

// ---------------------------------------------------------------------------
// The compile step (§6.3)
// ---------------------------------------------------------------------------

// cscope mirrors, at compile time, exactly the scopes the evaluator will create at run
// time: one per `{ … }` (D2, §8.2), with a function's parameters sharing the scope of
// its body. size is the number of bindings created in it, which becomes the frame the
// evaluator pre-allocates.
type cscope struct {
	parent *cscope
	names  map[string]bool
	used   map[string]bool
	// mods marks the names an `include` introduced. They are ordinary bindings — the
	// statement assigns one like any other — but `.` on them reads members rather than
	// dispatching a method, which is the one thing the evaluator must be told
	// statically (§8.7, §12.8).
	mods map[string]bool
	// marks holds the names an include rebinding an outer binding marked here without
	// binding them: the include writes where the name lives (Env.Set), so the mark
	// stands between nothing when a write is checked against a const (settlePending).
	marks map[string]bool
	// builtin marks which of mods are built-in modules rather than script modules, so a
	// member a host capability withholds can be named as such where it is used (§12.13).
	builtin map[string]bool
	// recs maps the names a `record` declaration bound in this scope to it, which is what
	// lets `Money {amount} ->` be told from a call with a trailing closure (RFC 0002).
	// A later binding of the same name in an inner scope shadows it, as for any name.
	recs map[string]*ast.RecordDecl
	// enums maps the names an `enum` declaration bound in this scope to it, which is
	// what a checked `match` resolves its `Shape ->` arm against (RFC 0005).
	enums map[string]*ast.EnumDecl
	// fns marks the names a named `fn` binds in this scope. A record or an enum of such a
	// name is replaced by whichever declaration runs last, so neither is pinned down.
	fns map[string]bool
	// vars are the locals an assignment created in this scope inside a function, with
	// where each was first written: the candidates for `unused-variable` (RFC 0019).
	vars map[string]token.Pos
	size int
	// rs and binds are this scope as a Recorder sees it, set only when one is attached:
	// binds maps each name declared here to its one binding.
	rs    *resolve.Scope
	binds map[string]*resolve.Binding
	// maybe is the compiler's maybe as it stood when this scope opened, put back when it
	// closes.
	maybe int
	// fn marks a function or closure body: code in it runs when it is called, not where
	// it is written.
	fn bool
	// consts maps each name a `const` bound in this scope to where (RFC 0004).
	consts map[string]token.Pos
	// pending holds the writes inside function bodies in this scope or one it encloses
	// that no scope has settled yet (pendingWrite).
	pending []*pendingWrite
	// decls maps each name a named `fn` or a `record` declared in this scope to where,
	// for declWarn (RFC 0004). A `:=` of the name here is itself refused and keeps the
	// entry, as a const's is kept: a body that runs before it still writes the declaration.
	decls map[string]declSite
	// named marks the scope of a named `fn`'s body, which the assign-outward warning
	// measures from; a closure inside it is part of that body (RFC 0004).
	named bool
	// reads holds, for a named `fn`'s scope, the names its body has read that are bound
	// outside it: a write after such a read is a counter, not a stray local.
	reads map[string]bool
}

// declSite is where a named `fn` or a `record` bound a name, and which of the two it is.
type declSite struct {
	pos  token.Pos
	kind string
	// prov is the declaration's own pending write when it is provisional: a `fn` or
	// `record` in a function body that bound a name nothing bound yet. It makes a local
	// only if the name is still unbound when it runs; a binding declared further out
	// receives it instead (§8.2). Writes that reach the site wait on it (RFC 0004).
	prov *pendingWrite
}

// pendingWrite is a write inside a function body. The body runs when it is called, so
// the binding the write reaches is the nearest one that exists then (§8.2): a `const`
// declared later in an enclosing scope, or one that shadows what the write resolved to
// at compile time, may receive it. settlePending decides as each scope around it closes
// (RFC 0004). deferred records that a function boundary lies between the write and the
// scope now holding it.
type pendingWrite struct {
	name     string
	pos      token.Pos
	scope    *cscope
	own      bool
	deferred bool
	// outFn is the nearest named `fn` scope around a plain `=` write, for assign-outward;
	// read is whether that body had read the name before the write, and outside that
	// the write has moved past outFn unsettled (RFC 0004).
	outFn   *cscope
	read    bool
	outside bool
	// kind is "function" or "record" for the write a named `fn` or a `record` makes to a
	// binding outside it, "" for an assignment; it only words assign-outward.
	kind string
	// after holds the later writes that reached this provisional declaration's site
	// (declSite.prov). They are assign-to-declaration only if it stays a local.
	after []declAfter
}

// declAfter is a write waiting on a provisional declaration: where it is, and the site.
type declAfter struct {
	pos  token.Pos
	site declSite
}

type compiler struct {
	in    *Interp
	file  string
	scope *cscope
	// declAt maps where a `fn` or `record` declaration names what it binds to its kind,
	// so declWarn tells a write the declaration makes from an assignment.
	declAt map[token.Pos]string
	// namedFn is set while a named `fn` is about to open its body, so funcScope can mark
	// the scope (cscope.named).
	namedFn bool
	// outward is set while the target of a plain `=` is bound, so the write it records is
	// a candidate for assign-outward (pendingWrite.outFn).
	outward bool
	// fnDepth counts the function bodies being compiled. A variable is a local only in
	// one; at file scope a name is the program's, and a one-liner's `x = 1` is not dead.
	fnDepth int
	// labels are the loop labels in force, innermost last, and funcs counts every
	// function the compile is inside, a parameter default included, so a label knows
	// which function it was declared in (RFC 0007).
	labels []loopLabel
	funcs  int
	// trackTargets is set while a destructuring assignment's pattern is bound, so the
	// names it creates become unused-variable candidates (a `for` pattern's do not).
	trackTargets bool
	// discarded is set just before a statement whose value nothing receives is compiled,
	// and the group or `if` it is taken by, which then knows its own last statement is
	// thrown away too: `(a = 1); 0` is a dead store, not the group's result.
	discarded bool
	// maybe counts the enclosing expressions that might not run the one being compiled
	// in this scope (resolve.Binding.Maybe). A new scope starts at zero: a declaration at
	// the top of a block runs before anything after it in that block.
	maybe int
	warns []Warning
	errs  []error
	// top is the program's statements, which is where a fix-it adding an `include`
	// finds the place to put it (includeFix).
	top  []ast.Stmt
	src  string   // the source text, for the same fix-it to see comments
	pool []string // method and function names, built only to make a suggestion

	// fields is every name any `record` in this unit declares (§7.8). A receiver's shape
	// is no more known statically than its kind is, so `m.amount` survives step 2 the way
	// a real method name does and the dispatch happens where the value is. It is
	// collected before the walk, because a field may be read above the declaration that
	// names it — inside a function, or simply further up the file.
	fields map[string]bool
	// records names every record the unit declares, wherever it does (collectFields):
	// before the walk resolves `Name {…}`, it is what says the arm may be a record shape.
	records map[string]bool
	// armKinds is what an earlier pass found each guarded `Name {…}` arm to be, by the
	// offset of its pattern; redo collects it where recordShape guessed otherwise.
	armKinds map[int]bool
	redo     map[int]bool
	// named is every name the unit reads by name — an identifier, or a method call that
	// UFCS may resolve to a function (collectRebinds). A named `fn` called on the spot
	// whose name is in none of them cannot be called again later.
	named map[string]bool
	// imports is what CompileIncludes read (RFC 0003): for each top-level include of a
	// path, the records the module exports and their fields. importedFields is every such
	// field, with the record that first declares it for the diagnostics, and importFails
	// says which includes could not be read, so a `.field` nothing resolves can name why.
	imports        map[string]map[string][]string
	importedFields map[string]string
	// enums is set when the unit declares an enum or includes a module exporting one:
	// then `.variants` may be an enum's own (enumMeta).
	enums bool
	// importedEnums is, per included module, the enums it exports.
	importedEnums map[string]map[string]bool
	importFails   []string
	// twice names a module the file includes more than once at the top level. Which of
	// the two a function body sees depends on when it runs, so neither one's records are
	// the compile pass's to check a pattern against.
	twice map[string]bool
	// rebound is every name the unit binds anywhere other than by including a built-in
	// module: an assignment, a destructuring, a parameter, a loop, `try` or match-arm
	// variable, a `fn` or `record`, or an `include … from` a path. A member a host
	// withholds is only reported at compile time for a module name in none of these,
	// because a function body compiled before the rebinding may run after it and read
	// a dict, or a script module, that has the member (§12.13).
	rebound map[string]bool
	// definedScopes is the extent of every scope that may bind `defined` (collectRebinds):
	// only a call inside one of them can reach such a binding instead of the builtin.
	definedScopes []span
	// bound is every name the unit binds anywhere: an assignment, a `fn`, a parameter, a
	// loop or `try` variable. It is what lets a method call compiled before the binding
	// still try it at run time (§8.7), the way a prefix call reaches it by name.
	bound map[string]bool
	// decls counts the `fn`, `record` and `enum` declarations of each name in the unit, at
	// any depth: a checked match needs its enum and variants declared once (RFC 0005).
	decls map[string]int

	// rec, when set, is told which binding every name reaches (internal/resolve), for
	// the language server's references and rename. A normal compile leaves it nil.
	rec *resolve.Recorder
	// loopHeader is set while a `for` header's pattern is bound, so the names it binds
	// are recorded as loop variables.
	loopHeader bool
	// watch is the innermost const being compiled (constWatch).
	watch *constWatch
}

// collectFields gathers the record field names of the whole unit. Scope does not come
// into it: the set answers "could any receiver answer this name", which is the same
// question methodAnyKind answers for the stdlib (§6.3 step 2).
func (c *compiler) collectFields(file *ast.Program) {
	ast.Walk(file, func(n ast.Node) bool {
		if e, ok := n.(*ast.EnumDecl); ok {
			// An enum answers `.variants` (RFC 0005), so the name is one some receiver
			// in this unit can answer.
			if e.Name != "" {
				c.enums = true
			}
			return true
		}
		d, ok := n.(*ast.RecordDecl)
		if !ok {
			return true
		}
		if c.fields == nil {
			c.fields, c.records = map[string]bool{}, map[string]bool{}
		}
		if d.Name != "" {
			c.records[d.Name] = true
		}
		for _, f := range d.Fields {
			c.fields[f.Name] = true
		}
		return true
	})
}

// collectBound fills c.bound. A function body is compiled before a top-level binding
// that follows its declaration, but it runs after, so "in scope now" is not the question
// a method call needs answered: `fn g(x) { x.upper }; upper = { … }; g("a")` reaches the
// closure as `upper(x)` would. The set over-approximates on purpose — a name bound
// anywhere is looked up at run time, and only a value that is a function there wins.
//
// It also counts, in c.decls, the declarations of each name anywhere in the unit.
func (c *compiler) collectBound(file *ast.Program) {
	c.bound, c.decls = map[string]bool{}, map[string]int{}
	params := func(ps []ast.Param) {
		for _, p := range ps {
			c.bound[p.Name] = true
		}
	}
	ast.Walk(file, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.Ident:
			c.bound[d.Name] = true
		case *ast.FnDecl:
			c.bound[d.Name] = true
			c.decls[d.Name]++
			params(d.Params)
		case *ast.RecordDecl:
			// A record is a function value too, `export record` included, which does not
			// hoist: `x.len` must reach `record len(n)` as `len(x)` does. An enum's
			// variants are records, and the walk reaches them here.
			c.bound[d.Name] = true
			c.decls[d.Name]++
		case *ast.EnumDecl:
			c.bound[d.Name] = true
			c.decls[d.Name]++
		case *ast.FuncLit:
			params(d.Params)
		case *ast.ForExpr:
			c.bound[d.KeyVar] = true
			c.bound[d.ValVar] = true
		case *ast.TryExpr:
			c.bound[d.Var] = true
		}
		return true
	})
}

// builtinAwait reports whether `.await` in this unit surely reaches the task method,
// which waits for the task. A function the program can see under that name answers the
// call first (§8.7): a binding of any kind — a parameter, a field, a pattern's name, an
// include — or a host function. Every binding of the name in this unit spells it as an
// identifier token, so the scan reads the tokens rather than one AST form at a time. Two
// spellings are not bindings: a method name right after `.` or `?.`, and a call
// `await(…)`, which is the same method by UFCS — unless `fn` or `record` comes before it,
// which declares the name. A record field named await is not one either: it binds only
// in the defaults after it, which collectRebinds treats apart (awaitSpans). With no
// source to scan the answer is no.
//
// variants is where an `enum` names a variant await (RFC 0005): the name binds the
// variant's constructor, though no `record` stands in front of it.
func (c *compiler) builtinAwait(fields, variants map[int]bool) bool {
	if c.src == "" || c.hasFunc("await") {
		return false
	}
	toks, _ := lexer.Lex(c.file, c.src)
	for i, t := range toks {
		if t.Kind != token.IDENT || t.Value != "await" || fields[t.Pos.Offset] {
			continue
		}
		var prev token.Token
		if i > 0 {
			prev = toks[i-1]
		}
		if prev.Kind == token.DOT || prev.Kind == token.SAFEDOT {
			continue
		}
		declares := prev.Kind == token.KW_FN || (prev.Kind == token.IDENT && prev.Value == "record") || variants[t.Pos.Offset]
		if i+1 < len(toks) && toks[i+1].Kind == token.LPAREN && !declares {
			continue
		}
		return false
	}
	return true
}

// collectRebinds fills c.rebound. It over-approximates — a name that is only compared in
// a match arm counts too — because the cost of a name it wrongly includes is a diagnostic
// that arrives at run time instead of compile time, with the same text.
//
// It also records, in c.definedScopes, the extent of every scope that may hold a binding
// of `defined`: such a binding shadows the builtin only for calls inside that scope.
func (c *compiler) collectRebinds(file *ast.Program) {
	c.rebound, c.named = map[string]bool{}, map[string]bool{}
	// awaitFields is where a record declares a field named await. Such a field binds in
	// the defaults after it, and in whatever those defaults build: awaitSpans holds
	// their extents, where `.await` may reach the field instead of the task method.
	// awaitEarly holds the defaults up to and including the first such field's own:
	// what they build to run later runs once the field is bound, so it joins too.
	awaitFields, awaitVariants := map[int]bool{}, map[int]bool{}
	var awaitSpans []span
	var awaitEarly []ast.Expr
	var read func(ast.Node) bool
	// written walks an assignment's target: a bare name there is written, not read, and
	// what else the target holds (an index, a field's receiver) is read.
	var written func(ast.Node)
	written = func(x ast.Node) {
		switch t := x.(type) {
		case *ast.Ident:
		case *ast.Splat:
			written(t.X)
		case *ast.ArrayPattern:
			for _, el := range t.Elems {
				written(el)
			}
		case *ast.DictPattern:
			for _, en := range t.Entries {
				switch {
				case en.Value == nil:
				case en.In:
					ast.Walk(en.Value, read)
				default:
					written(en.Value)
				}
			}
		default:
			ast.Walk(x, read)
		}
	}
	read = func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.Ident:
			c.named[t.Name] = true
		case *ast.MethodCall:
			c.named[t.Name] = true
		case *ast.ExportDecl:
			// An exported name is called through the module, later and from elsewhere.
			for _, name := range t.Names {
				c.named[name] = true
			}
			switch d := t.Decl.(type) {
			case *ast.FnDecl:
				c.named[d.Name] = true
			case *ast.RecordDecl:
				c.named[d.Name] = true
			}
		case *ast.AssignExpr:
			if t.Op == token.ASSIGN || t.Op == token.DECLARE {
				written(t.Target)
				ast.Walk(t.Value, read)
				return false
			}
		case *ast.DestructureAssign:
			written(t.Pattern)
			ast.Walk(t.Value, read)
			return false
		case *ast.RecordDecl:
			if t.Enum != nil && t.Name == "await" {
				awaitVariants[t.NamePos.Offset] = true
			}
			bound := false
			for i, f := range t.Fields {
				if bound && f.Default != nil {
					awaitSpans = append(awaitSpans, span{f.Default.Pos().Offset, f.Default.End().Offset})
				}
				if f.Name == "await" {
					awaitFields[f.NamePos.Offset] = true
					if !bound {
						for _, g := range t.Fields[:i+1] {
							if g.Default != nil {
								awaitEarly = append(awaitEarly, g.Default)
							}
						}
					}
					bound = true
				}
			}
		}
		return true
	}
	ast.Walk(file, read)
	var blocks []span
	var sites []int
	// fns notes each function's body and parameters, for the deferred defaults a binding
	// in that body reaches.
	type fnScope struct {
		body span
		ps   []ast.Param
	}
	var fns []fnScope
	// at notes a binding of name at off, scoped to the innermost block around it; within
	// notes one scoped to the node it belongs to, as a parameter is to its function.
	at := func(name string, off int) {
		c.rebound[name] = true
		if name == definedName {
			sites = append(sites, off)
		}
	}
	within := func(name string, ns ...ast.Node) {
		c.rebound[name] = true
		if name == definedName {
			for _, n := range ns {
				if n != nil {
					c.definedScopes = append(c.definedScopes, span{n.Pos().Offset, n.End().Offset})
				}
			}
		}
	}
	// names notes every name in a pattern: at its site for an assignment's, or within
	// scope for a loop's or a match arm's, whose names do not outlive the construct.
	names := func(n ast.Node, scope ...ast.Node) {
		if n == nil {
			return
		}
		ast.Walk(n, func(m ast.Node) bool {
			if id, ok := m.(*ast.Ident); ok {
				if len(scope) > 0 {
					within(id.Name, scope...)
				} else {
					at(id.Name, id.Pos().Offset)
				}
			}
			return true
		})
	}
	// deferred calls add for each function a default builds that may run later: a
	// `{ … }` closure, an anonymous or named `fn` (an FnDecl), or a record, whose
	// constructor runs its field defaults when called. One called on the spot, as in
	// `{ … }()`, runs now instead, so only what it builds in turn is looked for.
	//
	// An async one's body runs later, as a task, unless the call is awaited on the spot:
	// the task method `.await` waits for it before the next default binds.
	awaitedAnywhere := c.builtinAwait(awaitFields, awaitVariants)
	awaitSpans = mergeSpans(awaitSpans)
	// awaited reports whether `.await` at off is the task method: no field named await
	// is in scope there. It is asked at each awaited call, since a record built on the
	// spot brings its own fields into scope partway through a default.
	awaited := func(off int) bool {
		if !awaitedAnywhere {
			return false
		}
		i := sort.Search(len(awaitSpans), func(i int) bool { return awaitSpans[i].to >= off })
		return i == len(awaitSpans) || awaitSpans[i].from > off
	}
	deferred := func(x ast.Node, add func(ast.Node)) {
		var visit func(ast.Node) bool
		// call walks what calling t runs at once and adds what it leaves for later. It
		// reports false when t's callee is not a literal called on the spot.
		call := func(t *ast.CallExpr, awaitedNow bool) bool {
			now, later, ok := c.calledNow(t.Fn)
			if !ok {
				return false
			}
			if later != nil {
				if awaitedNow {
					now = append(now, later)
				} else {
					add(later)
				}
			}
			for _, a := range t.Args {
				now = append(now, a)
			}
			for _, a := range t.Named {
				now = append(now, a.Value)
			}
			for _, n := range now {
				ast.Walk(n, visit)
			}
			return true
		}
		visit = func(m ast.Node) bool {
			switch t := m.(type) {
			case *ast.FuncLit, *ast.FnDecl, *ast.RecordDecl:
				add(m)
				return false
			case *ast.CallExpr:
				// `await(task)` is `task.await` by UFCS (§12).
				if id, ok := t.Fn.(*ast.Ident); ok && id.Name == "await" && len(t.Args) == 1 && len(t.Named) == 0 {
					if inner, ok := t.Args[0].(*ast.CallExpr); ok && awaited(t.Pos().Offset) && call(inner, true) {
						return false
					}
				}
				return !call(t, false)
			case *ast.MethodCall:
				if t.Name == "await" && !t.Safe && len(t.Args) == 0 && len(t.Named) == 0 {
					if inner, ok := t.Recv.(*ast.CallExpr); ok && awaited(t.NamePos.Offset) && call(inner, true) {
						return false
					}
				}
			}
			return true
		}
		ast.Walk(x, visit)
	}
	var early []span
	for _, d := range awaitEarly {
		deferred(d, func(m ast.Node) { early = append(early, span{m.Pos().Offset, m.End().Offset}) })
	}
	awaitSpans = mergeSpans(append(awaitSpans, early...))
	// params notes a parameter list, or a record's fields. They are bound in order
	// (§8.7), so a default sees only those before it: a name reaches the defaults after
	// its own, any function a default up to and including its own builds (which runs
	// once every name is bound), and the body, nil for a record.
	params := func(ps []ast.Param, body *ast.BlockStmt, fields bool) {
		seen := false
		for i, p := range ps {
			if p.Name != definedName {
				// Only defined's extents are kept, so another name costs one write. A
				// field is left out, as on main: rebound is unit-wide, and a field named
				// io would hide the withheld-member check on every io.rm in the file.
				if !fields {
					c.rebound[p.Name] = true
				}
				continue
			}
			// A parameter list may repeat a name. The first defined's extents hold every
			// later one's, so only it is scanned, and the pass stays linear.
			if seen {
				continue
			}
			seen = true
			var in []ast.Node
			if body != nil {
				in = append(in, body)
			}
			for j, q := range ps {
				switch {
				case q.Default == nil:
				case j > i:
					in = append(in, q.Default)
				default:
					deferred(q.Default, func(m ast.Node) { in = append(in, m) })
				}
			}
			within(p.Name, in...)
		}
	}
	// binders notes the names a match arm's pattern binds, as the compile pass declares
	// them (bindings): an array's bare elements and `*rest`, a dict's unmarked values
	// and `**rest`, at any depth. A value pattern, a comparison, binds nothing.
	var binders func(x ast.Expr, scope []ast.Node)
	binders = func(x ast.Expr, scope []ast.Node) {
		switch t := x.(type) {
		case *ast.ArrayPattern:
			for _, el := range t.Elems {
				switch e := el.(type) {
				case *ast.Ident:
					within(e.Name, scope...)
				case *ast.Splat:
					if id, ok := e.X.(*ast.Ident); ok {
						within(id.Name, scope...)
					}
				case *ast.ArrayPattern, *ast.DictPattern:
					binders(e, scope)
				}
			}
		case *ast.DictPattern:
			for _, en := range t.Entries {
				switch v := en.Value.(type) {
				case *ast.Ident:
					if !en.In {
						within(v.Name, scope...)
					}
				case *ast.ArrayPattern, *ast.DictPattern:
					binders(v, scope)
				}
			}
			if t.Rest != nil {
				within(t.Rest.Name, scope...)
			}
		}
	}
	ast.Walk(file, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.BlockStmt:
			blocks = append(blocks, span{d.Pos().Offset, d.End().Offset})
		case *ast.AssignExpr:
			if id, ok := d.Target.(*ast.Ident); ok {
				at(id.Name, id.Pos().Offset)
			}
		case *ast.DestructureAssign:
			names(d.Pattern)
		case *ast.IncludeDecl:
			if d.HasPath {
				at(d.Name, d.Pos().Offset)
			}
		case *ast.FnDecl:
			// Its defaults run in the call's own scope, so what they bind lives in the
			// function. The extent starts past the name, which binds outside.
			blocks = append(blocks, span{d.Pos().Offset + 1, d.End().Offset})
			if d.Body != nil {
				fns = append(fns, fnScope{span{d.Body.Pos().Offset, d.Body.End().Offset}, d.Params})
			}
			at(d.Name, d.Pos().Offset)
			params(d.Params, d.Body, false)
		case *ast.FuncLit:
			blocks = append(blocks, span{d.Pos().Offset + 1, d.End().Offset})
			if d.Body != nil {
				fns = append(fns, fnScope{span{d.Body.Pos().Offset, d.Body.End().Offset}, d.Params})
			}
			params(d.Params, d.Body, false)
		case *ast.RecordDecl:
			// The same for a constructor's field defaults.
			blocks = append(blocks, span{d.Pos().Offset + 1, d.End().Offset})
			at(d.Name, d.Pos().Offset)
			params(d.Fields, nil, true)
		case *ast.ForExpr:
			// A loop's names live in its body only: the iterable runs before they are bound.
			within(d.KeyVar, d.Body)
			within(d.ValVar, d.Body)
			if d.KeyPat != nil {
				names(d.KeyPat, d.Body)
			}
			if d.ValPat != nil {
				names(d.ValPat, d.Body)
			}
		case *ast.TryExpr:
			// A rescue variable lives in the fallback only (§8.11).
			if d.Var != "" {
				within(d.Var, d.Fallback)
			}
		case *ast.MatchExpr:
			// An arm's names live in its guard and body only. An array, dict or record arm
			// runs in an environment of its own, so what its guard binds stays there too;
			// any other arm's guard runs in the enclosing one and binds there.
			for _, arm := range d.Arms {
				if arm.Guard != nil && (arm.Kind == ast.ArmArray || arm.Kind == ast.ArmDict || c.recordShape(&arm)) {
					end := arm.Guard.End().Offset
					if arm.Body != nil {
						end = arm.Body.End().Offset
					}
					blocks = append(blocks, span{arm.Guard.Pos().Offset, end})
				}
				var in []ast.Node
				if arm.Guard != nil {
					in = append(in, arm.Guard)
				}
				if arm.Body != nil {
					in = append(in, arm.Body)
				}
				for _, p := range arm.Pats {
					binders(p, in)
				}
			}
		}
		return true
	})
	// A binding made by `=`, `:=`, a declaration or an assignment's pattern lives in the
	// innermost block around it, or in the file. Taking the block of the site, rather than
	// of the scope the compile pass later settles on, can only make the extent larger.
	// Blocks nest, so one pass in source order with a stack of the open ones finds each.
	slices.SortFunc(blocks, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	slices.Sort(sites)
	var open []span
	bi := 0
	bodies := make(map[span][]ast.Param, len(fns))
	if len(sites) > 0 {
		for _, f := range fns {
			bodies[f.body] = f.ps
		}
	}
	reach := map[span][]span{}
	for _, off := range sites {
		for ; bi < len(blocks) && blocks[bi].from <= off; bi++ {
			for len(open) > 0 && open[len(open)-1].to < blocks[bi].from {
				open = open[:len(open)-1]
			}
			open = append(open, blocks[bi])
		}
		for len(open) > 0 && open[len(open)-1].to < off {
			open = open[:len(open)-1]
		}
		in := span{0, math.MaxInt}
		if len(open) > 0 {
			in = open[len(open)-1]
		}
		c.definedScopes = append(c.definedScopes, in)
		// A binding in a function's body also reaches the functions its defaults built:
		// they run in the same call scope, after the body has bound it. Its immediate
		// defaults ran before the body and stay outside.
		if _, ok := reach[in]; !ok {
			reach[in] = nil
			// Once per scope: every later site in it adds the same spans.
			if ps, ok := bodies[in]; ok {
				for _, q := range ps {
					if q.Default == nil {
						continue
					}
					deferred(q.Default, func(m ast.Node) {
						reach[in] = append(reach[in], span{m.Pos().Offset, m.End().Offset})
					})
				}
			}
			c.definedScopes = append(c.definedScopes, reach[in]...)
		}
	}
	c.definedScopes = mergeSpans(c.definedScopes)
}

// mergeSpans returns the union of spans, sorted and disjoint, reusing their storage.
// Only whether some extent holds an offset is ever asked, so the union is kept and
// searched in log time however many bindings and calls a unit has.
func mergeSpans(spans []span) []span {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	merged := spans[:0]
	for _, sp := range spans {
		if n := len(merged); n > 0 && sp.from <= merged[n-1].to {
			merged[n-1].to = max(merged[n-1].to, sp.to)
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// recordShape reports whether a value arm is `Name {…}` naming a record, which the walk
// turns into a record shape (recordArm) after collectRebinds has run. Before the walk no
// scope says what Name reaches there, so a record the unit declares anywhere, or one a
// module it includes once exports, is taken to be the one meant. Where the walk finds
// otherwise for an arm with a guard, it compiles the unit again with the answer
// (armKinds), so a local that shadows the record is honoured too.
func (c *compiler) recordShape(arm *ast.MatchArm) bool {
	if arm.Kind != ast.ArmValue || len(arm.Pats) != 1 {
		return false
	}
	dp, ok := arm.Pats[0].(*ast.DictPattern)
	if !ok || dp.Record == nil {
		return false
	}
	if known, ok := c.armKinds[dp.Pos().Offset]; ok {
		return known
	}
	if dp.Module != nil {
		_, ok := c.imports[dp.Module.Name][dp.Record.Name]
		return ok && !c.twice[dp.Module.Name]
	}
	return c.records[dp.Record.Name]
}

// span is an extent of the source as rune offsets, both ends included.
type span struct{ from, to int }

// calledNow reports whether a callee is an anonymous function literal, bare or as the
// last statement of a group, and lists what calling it runs at once: the group's earlier
// statements, then the literal's defaults and body. An async literal's body runs later,
// as a task, and comes back as later. A record or a named `fn` has a name that can call
// it again later, so either counts only when nothing in the unit reads that name.
func (c *compiler) calledNow(fn ast.Node) (now []ast.Node, later ast.Node, ok bool) {
	var pre []ast.Node
	for {
		switch f := fn.(type) {
		case *ast.FuncLit:
			return append(pre, defaultsAndBody(f.Params, f.Body)...), nil, true
		case *ast.FnDecl:
			// A named one can be called again later by its name, so it stays deferred
			// unless nothing in the unit reads that name.
			if f.Name != "" && c.named[f.Name] {
				return nil, nil, false
			}
			// An async one binds its defaults now but runs its body as a task, once the
			// caller lets go, so the body stays deferred.
			if f.Async {
				now = append(pre, defaultsAndBody(f.Params, nil)...)
				if f.Body != nil {
					later = f.Body
				}
				return now, later, true
			}
			return append(pre, defaultsAndBody(f.Params, f.Body)...), nil, true
		case *ast.RecordDecl:
			// A record's constructor runs its field defaults; its name can call it again
			// later, so it stays deferred unless nothing in the unit reads that name.
			if f.Name == "" || c.named[f.Name] {
				return nil, nil, false
			}
			return append(pre, defaultsAndBody(f.Fields, nil)...), nil, true
		case *ast.ExprStmt:
			fn = f.X
		case *ast.GroupExpr:
			if len(f.Stmts) == 0 {
				return nil, nil, false
			}
			for _, st := range f.Stmts[:len(f.Stmts)-1] {
				pre = append(pre, st)
			}
			fn = f.Stmts[len(f.Stmts)-1]
		default:
			return nil, nil, false
		}
	}
}

// defaultsAndBody lists what runs when a function or constructor is called: each default,
// then the body, if any.
func defaultsAndBody(ps []ast.Param, body *ast.BlockStmt) []ast.Node {
	var out []ast.Node
	for _, p := range ps {
		if p.Default != nil {
			out = append(out, p.Default)
		}
	}
	if body != nil {
		out = append(out, body)
	}
	return out
}

// definedReaches reports whether a binding of `defined` may be visible at off: whether
// off lies in a scope that binds the name somewhere (collectRebinds). A binding written
// later in such a scope counts, since a function body may run after it.
func (c *compiler) definedReaches(off int) bool {
	i := sort.Search(len(c.definedScopes), func(i int) bool { return c.definedScopes[i].to >= off })
	return i < len(c.definedScopes) && c.definedScopes[i].from <= off
}

// localCandidate reports whether a method call spelled name must try a binding of that
// name at run time before the stdlib table (§8.7): one is in scope, or one is made
// anywhere in the unit. A name an `include` introduced is the module, never a candidate.
func (c *compiler) localCandidate(name string) bool {
	if c.knownModule(name) {
		return false
	}
	return c.known(name) || c.bound[name]
}

// recordField reports whether name is a field of some record declared in this unit.
func (c *compiler) recordField(name string) bool { return c.fields[name] }

// enumMeta reports whether `.name` may be an enum's own `.variants` (RFC 0005): the unit
// declares an enum, or includes a module that exports one. Only the receiver's value
// can say whether it is one, so such a call is dispatched at run time.
func (c *compiler) enumMeta(name string) bool { return name == "variants" && c.enums }

// namesEnum reports whether x is surely an enum: the name of one declared here, or
// `m.E` for an enum an included module exports. Such a receiver answers `.variants`
// itself, so no warning about the function applies to it.
func (c *compiler) namesEnum(x ast.Expr) bool {
	switch t := x.(type) {
	case *ast.Ident:
		return c.enumDecl(t.Name) != nil
	case *ast.MethodCall:
		m, ok := t.Recv.(*ast.Ident)
		return ok && len(t.Args) == 0 && c.knownModule(m.Name) && c.importedEnums[m.Name][t.Name]
	}
	return false
}

// importedField reports whether name is a field of a record a module this unit includes
// at the top level exports, as CompileIncludes read it (RFC 0003).
func (c *compiler) importedField(name string) bool { return c.importedFields[name] != "" }

// collectImports reads, through the host's loader, each `include … from` at the top level
// of the file and keeps the field names of the records the module exports (RFC 0003). An
// include inside a block is never read here — it may never run — and a read that fails is
// not an error: the include fails when it runs, where and how it always did, and the
// failure is kept only to explain a `.field` that nothing else resolves.
func (c *compiler) collectImports(file *ast.Program) {
	load := c.in.opts.ModuleLoader
	if load == nil {
		return
	}
	seen := map[string]bool{}
	for _, s := range file.Stmts {
		if n, ok := s.(*ast.IncludeDecl); ok && n.Name != "" {
			if seen[n.Name] {
				if c.twice == nil {
					c.twice = map[string]bool{}
				}
				c.twice[n.Name] = true
			}
			seen[n.Name] = true
		}
	}
	for _, s := range file.Stmts {
		n, ok := s.(*ast.IncludeDecl)
		if !ok || !n.HasPath || n.Name == "" || c.twice[n.Name] {
			continue
		}
		recs, enums, err := readExports(load, c.file, n.Path)
		if err != nil {
			c.importFails = append(c.importFails, fmt.Sprintf("module '%s' could not be read at compile time: %v", n.Name, err))
			continue
		}
		if c.imports == nil {
			c.imports, c.importedFields = map[string]map[string][]string{}, map[string]string{}
		}
		c.imports[n.Name] = recs
		names := make([]string, 0, len(recs))
		for r := range recs {
			names = append(names, r)
		}
		sort.Strings(names)
		for _, r := range names {
			for _, f := range recs[r] {
				if c.importedFields[f] == "" {
					c.importedFields[f] = n.Name + "." + r
				}
			}
		}
		// An exported enum answers `.variants` (RFC 0005), as one declared here does.
		if len(enums) > 0 {
			c.enums = true
			if c.importedEnums == nil {
				c.importedEnums = map[string]map[string]bool{}
			}
			c.importedEnums[n.Name] = map[string]bool{}
			for _, e := range enums {
				c.importedEnums[n.Name][e] = true
			}
		}
	}
}

// readExports parses a module's source and lists the records it exports with their
// fields: `export record Name(…)`, and a bare `export Name` that names a top-level record.
// The variants of an `enum` are records like any other, and the enums exported by name
// are listed too, sorted (RFC 0005). Nothing is compiled or run, and nothing is kept but
// names.
func readExports(load ModuleLoader, from, path string) (map[string][]string, []string, error) {
	resolved, src, err := load(from, path)
	if err != nil {
		return nil, nil, err
	}
	if resolved == "" {
		resolved = path
	}
	file, err := parser.Parse(resolved, src)
	if err != nil {
		return nil, nil, fmt.Errorf("it does not parse")
	}
	decls := map[string]*ast.RecordDecl{}
	enumDecls := map[string]bool{}
	// The last declaration of a name is what the module binds it to, so a record or a fn
	// that replaces an enum takes the enum mark away, and an enum or a fn that replaces a
	// record or a variant takes its fields.
	enum := func(d *ast.EnumDecl) {
		enumDecls[d.Name] = true
		delete(decls, d.Name)
		for _, v := range d.Variants {
			decls[v.Name] = v
		}
	}
	record := func(d *ast.RecordDecl) {
		decls[d.Name] = d
		delete(enumDecls, d.Name)
	}
	for _, s := range file.Stmts {
		switch d := s.(type) {
		case *ast.RecordDecl:
			record(d)
		case *ast.EnumDecl:
			enum(d)
		case *ast.FnDecl:
			delete(enumDecls, d.Name)
			delete(decls, d.Name)
		case *ast.ExportDecl:
			switch r := d.Decl.(type) {
			case *ast.RecordDecl:
				record(r)
			case *ast.EnumDecl:
				enum(r)
			case *ast.FnDecl:
				delete(enumDecls, r.Name)
				delete(decls, r.Name)
			}
		}
	}
	recs := map[string][]string{}
	var enums []string
	for _, s := range file.Stmts {
		d, ok := s.(*ast.ExportDecl)
		if !ok {
			continue
		}
		for _, name := range d.Names {
			if enumDecls[name] {
				enums = append(enums, name)
			}
			if r := decls[name]; r != nil {
				fields := make([]string, len(r.Fields))
				for i, f := range r.Fields {
					fields[i] = f.Name
				}
				recs[name] = fields
			}
		}
	}
	sort.Strings(enums)
	return recs, enums, nil
}

func (c *compiler) push() {
	s := &cscope{parent: c.scope, names: map[string]bool{}, used: map[string]bool{}, mods: map[string]bool{}, maybe: c.maybe}
	c.maybe = 0
	if c.rec != nil {
		s.rs = &resolve.Scope{}
		if c.scope != nil {
			s.rs.Parent = c.scope.rs
		}
		s.binds = map[string]*resolve.Binding{}
	}
	c.scope = s
}

// bindAt tells the Recorder, if there is one, that name was just declared in the current
// scope at pos. A second declaration of a name in one scope writes the same variable,
// so it is an occurrence of the binding already there rather than a new one.
func (c *compiler) bindAt(name string, pos token.Pos, kind resolve.Kind, use resolve.UseKind) {
	if c.rec == nil || name == "" {
		return
	}
	if b := c.scope.binds[name]; b != nil && b.Scope == c.scope.rs {
		// A declaration that writes an existing binding (an include that rebinds a
		// name, a parameter an earlier default assigned) leaves the binding's kind as
		// it was: rename reads what the declaration is from its position.
		c.rec.Use(resolve.Use{Pos: pos, Name: name, Kind: use, B: b, Write: true, Scope: c.scope.rs})
		// The compile pass visits an expression's parts in the order they run, so the
		// first such declaration it meets is the first to run.
		if c.maybe == 0 && !b.Sure.IsValid() {
			b.Sure = pos
		}
		return
	}
	// A binding of an enclosing scope that an include here wrote is not this scope's:
	// a declaration after it creates the scope's own, as `:=` does at run time.
	b := c.rec.Bind(name, pos, kind, c.scope.rs, use)
	b.Maybe = c.maybe > 0
	if !b.Maybe {
		b.Sure = pos
	}
	c.scope.binds[name] = b
}

// useAt tells the Recorder, if there is one, that the name at pos reaches the nearest
// binding of name in scope, or none. A MethodLocal `.name` with no binding in scope is
// recorded only because a method, field or imported field has the name, and that answers
// it until a binding exists (§8.7), so it is marked as answered too.
func (c *compiler) useAt(name string, pos token.Pos, kind resolve.UseKind, write bool) {
	if c.rec == nil || name == "" {
		return
	}
	var b *resolve.Binding
	if kind != resolve.MethodFree {
		// No binding answers a `.name` that is MethodFree, whatever is in scope.
		b = c.nearest(name)
	}
	answered := kind == resolve.MethodLocal || c.hasFunc(name)
	c.rec.Use(resolve.Use{Pos: pos, Name: name, Kind: kind, B: b, Write: write, Scope: c.scope.rs, Builtin: b == nil && answered})
}

// calleeAt is useAt for the name a prefix call calls. With a first argument, a stdlib
// row of that name answers the call too while no binding does (§12: `first(xs)` is
// `xs.first()`), so the use is marked as one a builtin answers, as for a builtin function.
func (c *compiler) calleeAt(name string, pos token.Pos, recv bool) {
	if c.rec == nil || name == "" {
		return
	}
	b := c.nearest(name)
	answered := c.hasFunc(name) || recv && c.hasMethod(name)
	c.rec.Use(resolve.Use{Pos: pos, Name: name, Kind: resolve.Name, B: b, Scope: c.scope.rs, Builtin: b == nil && answered})
}

// nearest is the binding of name in scope, or nil; only with a Recorder attached.
func (c *compiler) nearest(name string) *resolve.Binding {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			return s.binds[name]
		}
	}
	return nil
}

func (c *compiler) pop() {
	c.settlePending()
	c.maybe = c.scope.maybe
	c.scope = c.scope.parent
}

// writeKnown records a write at pos to a name that is already bound (RFC 0004). Where
// no function boundary stands between the write and the binding it resolves to, the code
// runs in order and the binding is the one it writes: a const there is refused now. A
// write inside a function body runs when the body is called, by which time a scope in
// between may bind the name first, or a const may shadow the binding, so the decision is
// left to the scope that declares the const, once everything in between is known.
func (c *compiler) writeKnown(name string, pos token.Pos) {
	crossed := false
	for s := c.scope; s != nil; s = s.parent {
		// An include's mark is not a binding: the include writes the binding further
		// out, so the search goes on past it.
		if s.names[name] && !s.marks[name] {
			if d, ok := s.consts[name]; ok && !crossed {
				c.constError(name, pos, d)
				return
			}
			if d, ok := s.decls[name]; ok && !crossed {
				c.declWarnAt(name, pos, d)
				return
			}
			break
		}
		crossed = crossed || s.fn
	}
	c.notePending(name, pos, false)
}

func (c *compiler) constError(name string, pos, decl token.Pos) {
	c.syntaxErrorf(pos, "cannot assign to const '%s' (declared at %d:%d); use ':=' for a new local", name, decl.Line, decl.Col)
}

// noteDecl records that a named `fn` or a `record` bound name in the current scope.
func (c *compiler) noteDecl(name string, pos token.Pos, kind string) {
	if c.scope.decls == nil {
		c.scope.decls = map[string]declSite{}
	}
	d := declSite{pos: pos, kind: kind}
	if n := len(c.scope.pending); n > 0 {
		if w := c.scope.pending[n-1]; w.own && w.name == name && w.pos == pos {
			d.prov = w
		}
	}
	c.scope.decls[name] = d
}

// declWarnAt is declWarn for a write that reached d: now, unless d is provisional, in
// which case the write waits on the declaration's own write. If that write reaches a
// binding further out, the name was never the declaration's, and the write that
// reaches that binding has had its say (RFC 0004).
func (c *compiler) declWarnAt(name string, pos token.Pos, d declSite) {
	if d.prov != nil {
		if pos != d.pos {
			d.prov.after = append(d.prov.after, declAfter{pos: pos, site: d})
		}
		return
	}
	c.declWarn(name, pos, d)
}

// declWarn reports a write to a name a named `fn` or a `record` bound (RFC 0004). The
// declaration's own write, a hoisted one reaching its binding, is not one.
//
// A declared name is constant, so an assignment, a `:=` in its scope, a destructuring or
// an `include` that writes it is a compile error, worded as a write to a `const` is. A
// `fn` or `record` declaration that replaces it is only warned about
// (assign-to-declaration): writing the definition again is how a REPL session and an
// edit loop fix a function, and the REPL compiles its whole history each time.
func (c *compiler) declWarn(name string, pos token.Pos, d declSite) {
	if pos == d.pos {
		return
	}
	if kind, ok := c.declAt[pos]; ok {
		article := "a"
		if d.kind == "enum" {
			article = "an"
		}
		c.warnAt(pos, "assign-to-declaration", "'%s' is %s %s declared at %d:%d; this %s replaces it", name, article, d.kind, d.pos.Line, d.pos.Col, kind)
		return
	}
	c.syntaxErrorf(pos, "cannot assign to %s '%s' (declared at %d:%d); a declared name is constant, so use ':=' in an inner scope or another name", d.kind, name, d.pos.Line, d.pos.Col)
}

// noteDeclName records that the name at pos is the name a `fn` or `record` declaration
// binds, so a write it makes to another declaration is a replacement and not an
// assignment (declWarn).
func (c *compiler) noteDeclName(pos token.Pos, kind string) {
	if c.declAt == nil {
		c.declAt = map[token.Pos]string{}
	}
	c.declAt[pos] = kind
}

// warnOutward is assign-outward (RFC 0004): a plain `=` in a named function's body that
// writes a binding outside that function which the body has not read first. A counter
// (`n = n + 1`, `n += 1`) reads first and stays quiet; a closure inside the function is
// part of its body, so one setting a flag of the function it is in is not reported. The
// write is decided where it settles (settlePending), once every scope it passes is known:
// a binding the function itself makes later may receive it, an include mark does not, and
// a write the assign-to-declaration warning covers is left to it.
func (c *compiler) warnOutward(w *pendingWrite) {
	if w.kind != "" {
		c.warnAt(w.pos, "assign-outward", "this %s replaces '%s' declared outside this function; rename it for a local", w.kind, w.name)
		return
	}
	c.warnAt(w.pos, "assign-outward", "'=' assigns to '%s' declared outside this function; use ':=' for a local", w.name)
}

// inFunc reports whether the code being compiled runs when a function is called rather
// than where it is written: a body, a closure, or a parameter's or field's default.
func (c *compiler) inFunc() bool {
	for s := c.scope; s != nil; s = s.parent {
		if s.fn {
			return true
		}
	}
	return false
}

// notePending records a write inside a function body for settlePending. own is set when
// the write itself declared the name in the current scope because nothing bound it yet:
// that local is only made if the name is still unbound when the write runs, so it does
// not stand between the write and an enclosing const.
func (c *compiler) notePending(name string, pos token.Pos, own bool) {
	if !c.inFunc() {
		return
	}
	w := &pendingWrite{name: name, pos: pos, scope: c.scope, own: own}
	if c.outward {
		for s := c.scope; s != nil; s = s.parent {
			if s.named {
				w.outFn, w.read = s, s.reads[name]
				break
			}
		}
	}
	c.scope.pending = append(c.scope.pending, w)
}

// settlePending decides, as the current scope closes, each pending write it holds. A
// const of this scope refuses the write when a function boundary lies between them and
// no scope in between binds the name itself — a parameter, a `:=`, a `const`, or an
// ordinary binding the write resolved to; code before the const in this scope with no
// boundary ran before the const existed, and is not refused. A write this scope binds
// the name for is settled: nothing further out can receive it. The rest move to the
// enclosing scope, so each write is looked at once per scope around it.
func (c *compiler) settlePending() {
	s := c.scope
	var up []*pendingWrite
	for _, w := range s.pending {
		// A provisional declaration that lands on a const or on another declaration takes
		// the writes waiting on it along: they write that binding too.
		if decl, ok := s.consts[w.name]; ok && w.deferred {
			c.constError(w.name, w.pos, decl)
			for _, a := range w.after {
				c.constError(w.name, a.pos, decl)
			}
			continue
		}
		if d, ok := s.decls[w.name]; ok && w.deferred {
			c.declWarnAt(w.name, w.pos, d)
			for _, a := range w.after {
				c.declWarnAt(w.name, a.pos, d)
			}
			continue
		}
		if s.names[w.name] && !s.marks[w.name] && (s != w.scope || !w.own) {
			if _, decl := s.decls[w.name]; w.outside && !w.read && !decl {
				c.warnOutward(w)
			}
			if !w.deferred {
				// A provisional declaration meeting a binding with no function boundary
				// between: that binding is later in the code, so it did not exist when the
				// declaration ran, which made its own local; the waiting writes replaced it.
				for _, a := range w.after {
					c.declWarn(w.name, a.pos, a.site)
				}
			}
			continue
		}
		w.outside = w.outside || s == w.outFn
		w.deferred = w.deferred || s.fn
		up = append(up, w)
	}
	s.pending = nil
	if s.parent != nil {
		s.parent.pending = append(s.parent.pending, up...)
		return
	}
	// A provisional declaration that rose this far met no binding: it made its local,
	// so the writes waiting on it did replace the function or record.
	for _, w := range up {
		for _, a := range w.after {
			c.declWarn(w.name, a.pos, a.site)
		}
	}
}

// constWatch counts, while a const's initializer and targets compile, how often each
// name it binds is bound in its scope. Each must be bound exactly once, by its own
// target: `const x = (x = 1)` and `const y, y = pair` bind a const's name a second time.
type constWatch struct {
	scope  *cscope
	counts map[string]int
	prev   *constWatch
}

// constDecl compiles `const …` (RFC 0004): the binding is made as `:=` makes one, in the
// current scope, and every name it binds is recorded as const there. A name this scope
// already binds is refused: the const would otherwise be a second binding of a variable
// that something else already writes.
func (c *compiler) constDecl(n *ast.ConstDecl) {
	w := &constWatch{scope: c.scope, counts: map[string]int{}, prev: c.watch}
	for _, id := range n.Names {
		if id.Name == blankName {
			continue
		}
		if c.scope.names[id.Name] && !c.scope.marks[id.Name] {
			c.syntaxErrorf(id.Start, "'%s' is already bound in this scope; a const must be the first binding of its name here", id.Name)
		}
		w.counts[id.Name] = 0
	}
	c.watch = w
	n.X = c.expr(n.X)
	c.watch = w.prev
	reported := map[string]bool{}
	for _, id := range n.Names {
		if id.Name == blankName {
			continue
		}
		if w.counts[id.Name] > 1 && !reported[id.Name] {
			reported[id.Name] = true
			c.syntaxErrorf(id.Start, "'%s' is bound more than once by this const; a const must be the only binding of its name here", id.Name)
		}
		if c.scope.consts == nil {
			c.scope.consts = map[string]token.Pos{}
		}
		if _, dup := c.scope.consts[id.Name]; !dup {
			c.scope.consts[id.Name] = id.Start
		}
	}
}

// maybeExpr compiles x where it might not run (resolve.Binding.Maybe).
func (c *compiler) maybeExpr(x ast.Expr) ast.Expr {
	c.maybe++
	defer func() { c.maybe-- }()
	return c.expr(x)
}

// markUsed records a read of name against the scope that declares it, which is what the
// unused-closure-parameter warning of §17 reads back.
func (c *compiler) markUsed(name string) {
	credited := false
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			s.used[name] = true
			// An include mark binds nothing: the read is of the binding further out, so
			// the named function it passes still reads it.
			if !s.marks[name] {
				return
			}
		}
		if s.named && !credited {
			// The read is the nearest named function's: an enclosing named function
			// has not read the name just because one written inside it did.
			if s.reads == nil {
				s.reads = map[string]bool{}
			}
			s.reads[name] = true
			credited = true
		}
	}
}

// warnAt records a §17 warning under its stable code (§21.1). Warnings never fail a
// compile unless StrictWarnings.
func (c *compiler) warnAt(pos token.Pos, code, format string, a ...any) {
	c.warns = append(c.warns, Warning{Code: code, Msg: fmt.Sprintf(format, a...), Line: pos.Line, Col: pos.Col})
}

// fixLast attaches a fix-it to the error just reported. It does nothing when the error
// budget dropped that error, so a fix never lands on an unrelated one.
func (c *compiler) fixLast(before int, fix *Fix) {
	if fix == nil || len(c.errs) != before+1 {
		return
	}
	if e, ok := c.errs[before].(*Error); ok {
		e.Fix = fix
	}
}

// includeFix is the fix-it of "add `include time` at the top of the file": a line after
// the program's leading includes, or ahead of its first statement when it has none, so
// a header comment or a `#!` line stays first.
func (c *compiler) includeFix(name string) *Fix {
	line := "include " + name
	// The line goes ahead of the first statement that is not an include. A statement's
	// first line is where its first token is, which is not always where its node says it
	// starts: `f(\n  x\n) if c` starts at the `f`, not at the modifier.
	at := 0
	for _, s := range c.top {
		if _, ok := s.(*ast.IncludeDecl); ok {
			continue
		}
		ast.Walk(s, func(n ast.Node) bool {
			if p := n.Pos(); p.IsValid() && (at == 0 || p.Line < at) {
				at = p.Line
			}
			return true
		})
		break
	}
	if at == 0 {
		return nil
	}
	// A `##` comment directly above is that statement's documentation (§3.2), so the
	// include goes above it, not between the two.
	lines := sourceLines(c.src)
	for at > 1 && at-2 < len(lines) && strings.HasPrefix(strings.TrimLeft(lines[at-2], " \t"), "##") {
		at--
	}
	return &Fix{Title: "Add '" + line + "'", Edits: []Edit{{Line: at, Col: 1, New: line + "\n"}}}
}

// sourceLines splits src into lines the way the lexer counts them (§3.1): `\n`, `\r\n`
// and a lone `\r` each end one.
func sourceLines(src string) []string {
	src = strings.TrimPrefix(src, "\ufeff")
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n"), "\n")
}

// declare records a binding in the current scope and grows its frame.
func (c *compiler) declare(name string) {
	if name == "" {
		return
	}
	c.scope.names[name] = true
	delete(c.scope.marks, name)
	c.scope.size++
	c.countBinding(name)
	// A new binding of the name is not the record any more, even in the record's own
	// scope: `M := …` after `record M(…)` makes `M {…}` the call it reads as (RFC 0002).
	delete(c.scope.recs, name)
	delete(c.scope.enums, name)
}

// countBinding tells the const watches of this scope that name was bound here once more.
func (c *compiler) countBinding(name string) {
	for w := c.watch; w != nil; w = w.prev {
		if n, ok := w.counts[name]; ok && w.scope == c.scope {
			w.counts[name] = n + 1
		}
	}
}

// known reports whether the name is bound anywhere up the chain, which is what decides
// between assigning to an existing binding and creating one (§8.2).
// declareModule declares an include's name and remembers that it is a module.
func (c *compiler) declareModule(name string) {
	c.declare(name)
	c.scope.mods[name] = true
}

// markModule records, for an include that writes a binding of an enclosing scope, what
// this scope must know about the name (it reads members with `.`) without counting it as
// a binding made here: a const may still be the first binding of the name in this scope,
// and a write to a const checked later is not shielded by the mark (cscope.marks).
func (c *compiler) markModule(name string) {
	c.scope.names[name] = true
	c.scope.size++
	c.scope.mods[name] = true
	delete(c.scope.recs, name)
	if c.scope.marks == nil {
		c.scope.marks = map[string]bool{}
	}
	c.scope.marks[name] = true
}

// missingInclude reports whether name is a module the program can include but did not.
func (c *compiler) missingInclude(name string) bool {
	if c.known(name) {
		return false
	}
	_, ok := lookupIncludable(c.in, name)
	return ok
}

// hoistRecord declares a top-level record ahead of the statements, so a call above the
// declaration reaches it (§8.2, §7.8).
func (c *compiler) hoistRecord(d *ast.RecordDecl) {
	if d.Name == "" {
		return
	}
	if !c.known(d.Name) {
		c.declare(d.Name)
		c.bindAt(d.Name, d.NamePos, resolve.Record, resolve.Name)
		c.noteDecl(d.Name, d.NamePos, "record")
	}
	c.declareRecord(d)
}

// someEnum stands for "an enum, but which one depends on the path taken", as someRecord
// does for records: a match naming it is not checked (RFC 0005).
var someEnum = &ast.EnumDecl{}

// declareEnum marks the binding an `enum` writes as that declaration, by the rule
// declareRecord follows.
func (c *compiler) declareEnum(d *ast.EnumDecl) {
	name := d.Name
	s := c.scope
	for ; s != nil && !s.names[name]; s = s.parent {
	}
	if s == nil {
		c.declare(name)
		s = c.scope
	}
	if s.enums == nil {
		s.enums = map[string]*ast.EnumDecl{}
	}
	if prev := s.enums[name]; (prev != nil && prev != d) || (s != c.scope && prev != d) {
		d = someEnum
	}
	if s.recs[name] != nil {
		s.recs[name], d = someRecord, someEnum
	}
	if s.fns[name] {
		d = someEnum
	}
	s.enums[name] = d
}

// enumDecl is the `enum` name resolves to, or nil when the nearest binding of the name
// is anything else.
func (c *compiler) enumDecl(name string) *ast.EnumDecl {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			if d := s.enums[name]; d != someEnum {
				return d
			}
			return nil
		}
	}
	return nil
}

// variantOf is the enum a match pattern names a variant of — `Circle` or `Circle {r}`
// resolving to a variant's declaration — or nil for any other pattern.
func (c *compiler) variantOf(pat ast.Expr) (*ast.EnumDecl, *ast.RecordDecl) {
	var name string
	switch t := pat.(type) {
	case *ast.Ident:
		name = t.Name
	case *ast.DictPattern:
		if t.Record == nil || t.Module != nil {
			return nil, nil
		}
		name = t.Record.Name
	default:
		return nil, nil
	}
	d := c.recordDecl(name)
	if d == nil || d == someRecord || d.Enum == nil {
		return nil, nil
	}
	return d.Enum, d
}

// checkCoverage is the checked match of RFC 0005. A match with a subject and no `else`
// whose every arm pattern names a variant of one enum — bare, as a record pattern, with or
// without a guard — or the enum itself, must cover every variant with an arm that matches
// all of its values: a bare variant with no guard, or the enum's own name. A record
// pattern can fall through on a value missing a key, and a guard on any arm can be false,
// so neither counts. It runs before the arms compile, on the patterns as written.
//
// The rule reads the arms alone; it never needs the subject's type. A match it does not
// apply to is the ordinary match of §5.2, which yields nil when no arm fires — and so is
// one where a variant's name does not reach that variant, since no arm could name it.
func (c *compiler) checkCoverage(n *ast.MatchExpr) {
	if n.Subject == nil || len(n.Arms) == 0 {
		return
	}
	var enum *ast.EnumDecl
	covered := map[*ast.RecordDecl]bool{}
	all := false
	for i := range n.Arms {
		arm := &n.Arms[i]
		if arm.Kind != ast.ArmValue || len(arm.Pats) == 0 {
			return
		}
		for _, pat := range arm.Pats {
			e, v := c.variantOf(pat)
			if e == nil {
				id, ok := pat.(*ast.Ident)
				if !ok {
					return
				}
				if e = c.enumDecl(id.Name); e == nil {
					return
				}
			}
			if enum != nil && e != enum {
				return
			}
			enum = e
			if arm.Guard != nil {
				continue
			}
			switch {
			case v == nil:
				all = true
			case !isDictPattern(pat):
				covered[v] = true
			}
		}
	}
	// A variant whose name here reaches something else — a local, or a declaration that
	// replaced it — cannot be named in an arm, so the match cannot be held to it. Nor can
	// one that any other declaration in the unit shares a name with: a body that runs
	// before the match may replace it, and which bodies run first is not the compile
	// pass's to know. The enum's own name is held to the same rule.
	if c.decls[enum.Name] > 1 {
		return
	}
	for _, v := range enum.Variants {
		if c.recordDecl(v.Name) != v || c.decls[v.Name] > 1 {
			return
		}
	}
	// A guard runs before the arms after it are tried, and what it binds is still bound
	// when they are: `A if (A := false) -> …` leaves a later `A` naming that local. So a
	// guard that writes the enum's name or a variant's leaves the match unchecked.
	names := map[string]bool{enum.Name: true}
	for _, v := range enum.Variants {
		names[v.Name] = true
	}
	for i := range n.Arms {
		if g := n.Arms[i].Guard; g != nil && writesAny(g, names) {
			return
		}
	}
	n.Enum = enum
	if all {
		return
	}
	var missing []string
	for _, v := range enum.Variants {
		if !covered[v] {
			missing = append(missing, v.Name)
		}
	}
	if len(missing) > 0 {
		c.syntaxErrorf(n.Kw, "match over %s does not cover %s: add an arm, or 'else ->' to say the rest is deliberate",
			enum.Name, strings.Join(missing, ", "))
	}
}

// writesAny reports whether an assignment anywhere in x, a destructuring one included,
// has one of names among its targets. Every identifier in a target counts, an index or a field's receiver included:
// the answer may only err towards "yes".
func writesAny(x ast.Node, names map[string]bool) bool {
	found := false
	ast.Walk(x, func(m ast.Node) bool {
		if found {
			return false
		}
		var target ast.Node
		switch a := m.(type) {
		case *ast.AssignExpr:
			target = a.Target
		case *ast.DestructureAssign:
			target = a.Pattern
		}
		if target != nil {
			ast.Walk(target, func(t ast.Node) bool {
				if id, ok := t.(*ast.Ident); ok && names[id.Name] {
					found = true
				}
				return !found
			})
		}
		return !found
	})
	return found
}

func isDictPattern(x ast.Expr) bool {
	_, ok := x.(*ast.DictPattern)
	return ok
}

// someRecord stands for "a record, but which one depends on the path taken": the name
// holds a record constructor, so `Name {…}` is a record pattern, but the fields are not
// known statically and the shape test at run time is the whole answer.
var someRecord = &ast.RecordDecl{}

// declareRecord marks the binding a `record` writes as that declaration. Like `=`, the
// declaration writes the nearest binding of its name when there is one (§8.2) — a top-level
// record was declared ahead, to hoist — and declares one here otherwise. A record that
// writes a binding of an enclosing scope does so only if its block runs, so that binding
// becomes someRecord: still a record, its fields no longer the compile pass's to check.
func (c *compiler) declareRecord(d *ast.RecordDecl) {
	name := d.Name
	s := c.scope
	for ; s != nil && !s.names[name]; s = s.parent {
	}
	if s == nil {
		c.declare(name)
		s = c.scope
	}
	if s.recs == nil {
		s.recs = map[string]*ast.RecordDecl{}
	}
	// Two declarations of one name in a scope are both hoisted, and which one the name
	// holds when a function body runs depends on when it is called — so that name is
	// someRecord too, as is one a block's record may rewrite.
	if prev := s.recs[name]; (prev != nil && prev != d) || (s != c.scope && prev != d) {
		d = someRecord
	}
	// An enum or a `fn` of this name in the scope is replaced by one declaration or the
	// other, depending on which ran last: neither is the compile pass's to pin down
	// (RFC 0005).
	if s.enums[name] != nil {
		s.enums[name], d = someEnum, someRecord
	}
	if s.fns[name] {
		d = someRecord
	}
	s.recs[name] = d
}

// declaredAsFn marks a name a named `fn` binds: a record or an enum the same scope
// declares under that name is replaced by whichever runs last, so neither is pinned
// down any more (RFC 0005).
func (c *compiler) declaredAsFn(name string) {
	for s := c.scope; s != nil; s = s.parent {
		if !s.names[name] {
			continue
		}
		if s.fns == nil {
			s.fns = map[string]bool{}
		}
		s.fns[name] = true
		if s.recs[name] != nil {
			s.recs[name] = someRecord
		}
		if s.enums[name] != nil {
			s.enums[name] = someEnum
		}
		return
	}
}

// patternRecord is the declaration a record shape names, or nil when it names none:
// `Money {…}` resolves Money in this unit (RFC 0002), `money.Money {…}` asks the exports
// CompileIncludes read for the module the qualifier still names (RFC 0003). An imported
// record comes back as a declaration built from its field names, which is all a pattern
// can be checked against.
func (c *compiler) patternRecord(dp *ast.DictPattern) *ast.RecordDecl {
	if dp.Module == nil {
		return c.recordDecl(dp.Record.Name)
	}
	if !c.knownModule(dp.Module.Name) {
		return nil
	}
	fields, ok := c.imports[dp.Module.Name][dp.Record.Name]
	if !ok {
		return nil
	}
	d := &ast.RecordDecl{Name: dp.RecordName(), Fields: make([]ast.Param, len(fields))}
	for i, f := range fields {
		d.Fields[i] = ast.Param{Name: f}
	}
	return d
}

// recordDecl is the `record` name resolves to, or nil when the nearest binding of the
// name is anything else — a variable that shadows a record is not one (RFC 0002).
func (c *compiler) recordDecl(name string) *ast.RecordDecl {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			return s.recs[name]
		}
	}
	return nil
}

// knownModule reports whether name was introduced by an `include` still in scope.
// builtinModule reports whether name, where it is used, is the binding a built-in
// `include` made — not a script module of the same name, and not a host module that
// replaced the built-in one.
func (c *compiler) builtinModule(name string) bool {
	if _, ok := c.in.hostModule(name); ok {
		return false
	}
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			return s.mods[name] && s.builtin[name]
		}
	}
	return false
}

func (c *compiler) knownModule(name string) bool {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			return s.mods[name]
		}
	}
	return false
}

func (c *compiler) known(name string) bool {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			return true
		}
	}
	return false
}

// visible lists every binding in scope, for a did-you-mean over the script's own names.
func (c *compiler) visible() []string {
	var out []string
	for s := c.scope; s != nil; s = s.parent {
		for n := range s.names {
			out = append(out, n)
		}
	}
	return out
}

// hasFunc reports whether the name is callable without being a local: a host function
// or a builtin. `defined` is always callable — it is a special form the evaluator
// handles structurally (§12.1), so it must resolve even before builtins.go registers it.
func (c *compiler) hasFunc(name string) bool {
	if name == definedName {
		return true
	}
	if c.in.isRemoved(name) {
		return false
	}
	if _, ok := c.in.hostFunc(name); ok {
		return true
	}
	b, ok := LookupBuiltin(name)
	return ok && b.Available(&c.in.opts)
}

func (c *compiler) errorf(pos token.Pos, format string, a ...any) {
	if len(c.errs) >= maxCompileErrors {
		return
	}
	c.errs = append(c.errs, nameErrorf(format, a...).At(c.file, pos.Line, pos.Col))
}

func (c *compiler) syntaxErrorf(pos token.Pos, format string, a ...any) {
	if len(c.errs) >= maxCompileErrors {
		return
	}
	c.errs = append(c.errs, syntaxErrorf(format, a...).At(c.file, pos.Line, pos.Col))
}

// argErrorf is the compile pass reporting an argument list the callee cannot accept. It
// exists so a mistake the compiler can see keeps the kind the same mistake carries at run
// time: `filter(xs = 1)` and `filter([1], xs = 1)` are one complaint, and printing one of
// them as `name:` and the other as `argument:` would make them look like two (§17).
func (c *compiler) argErrorf(pos token.Pos, format string, a ...any) {
	if len(c.errs) >= maxCompileErrors {
		return
	}
	c.errs = append(c.errs, argErrorf(format, a...).At(c.file, pos.Line, pos.Col))
}

// ---------------------------------------------------------------------------
// Statements
// ---------------------------------------------------------------------------

func (c *compiler) stmts(list []ast.Stmt) { c.stmtsValued(list, true) }

// stmtsValued is stmts for a block whose value may be thrown away. valued says something
// receives it; when nothing does, the last statement is as dead as the others, and an
// assignment there is not the block's result.
func (c *compiler) stmtsValued(list []ast.Stmt, valued bool) {
	leftAt := -1 // the index of a statement that always leaves the block, once seen
	for i, s := range list {
		last := i == len(list)-1
		c.discarded = (!last || !valued) && takesValue(s)
		list[i] = c.stmt(s)
		c.discarded = false
		if leftAt < 0 && i < len(list)-1 && c.leaves(list[i]) {
			leftAt = i
			c.warnAt(list[i+1].Pos(), "unreachable", "unreachable: the statement above always leaves")
		}
		if last && valued {
			// The last statement is the block's value (§8.1): an assignment there is
			// its result, not a dead store. Only a local the assignment created is
			// exempted — it is not a read, so a parameter it overwrites stays unread.
			for _, t := range assignedNames(list[i]) {
				c.exemptLocal(t)
			}
		}
		// §17: a closure literal whose value nothing receives. The last statement of a
		// block is its value (§8.1), so only an earlier one is genuinely thrown away —
		// which is what `xs.each` written on the line above its `{ … }` looks like.
		if i < len(list)-1 {
			if x, ok := list[i].(*ast.ExprStmt); ok {
				switch fn := x.X.(type) {
				case *ast.FuncLit:
					c.warnAt(fn.Start, "discarded-closure", "closure literal in statement position: its value is discarded")
				case *ast.FnDecl:
					// A named `fn` is a declaration and never reaches here; an anonymous
					// one is a value, and a value nobody receives is the same mistake.
					if fn.Name == "" {
						c.warnAt(fn.Kw, "discarded-closure", "anonymous 'fn' in statement position: its value is discarded")
					}
				}
			}
		}
	}
}

// takesValue reports whether n is a group, an `if`, a `try` or a bare block: a node whose
// value is the last statement of a block inside it, and so can be thrown away with it.
func takesValue(n ast.Node) bool {
	if x, ok := n.(*ast.ExprStmt); ok {
		n = x.X
	}
	switch n.(type) {
	case *ast.GroupExpr, *ast.IfExpr, *ast.TryExpr, *ast.BlockStmt:
		return true
	}
	return false
}

// exprValued compiles x, telling a group, `if`, `try` or block in it whether its value is
// received.
func (c *compiler) exprValued(x ast.Expr, valued bool) ast.Expr {
	c.discarded = !valued && takesValue(x)
	x = c.expr(x)
	c.discarded = false
	return x
}

// takeDiscarded reads and clears discarded, so the flag reaches the one node it was set
// for and none of the expressions inside it.
func (c *compiler) takeDiscarded() bool {
	d := c.discarded
	c.discarded = false
	return d
}

func (c *compiler) stmt(s ast.Stmt) ast.Stmt {
	switch n := s.(type) {
	case *ast.ExprStmt:
		n.X = c.expr(n.X)
		return n
	case *ast.ReturnStmt:
		n.X = c.expr(n.X)
		return n
	case *ast.BreakStmt:
		c.useLabel(n.Label, n.LabelPos, "break")
		n.X = c.expr(n.X)
		return n
	case *ast.NextStmt:
		c.useLabel(n.Label, n.LabelPos, "next")
		n.X = c.expr(n.X)
		return n
	case *ast.IncludeDecl:
		c.include(n)
		return n
	case *ast.ExportDecl:
		c.export(n)
		return n
	case *ast.ConstDecl:
		c.constDecl(n)
		return n
	case *ast.FnDecl:
		c.fnName(n)
		c.namedFn = n.Name != ""
		c.funcScope(n.Params, n.Body, false, resolve.Param)
		return n
	case *ast.RecordDecl:
		c.record(n)
		return n
	case *ast.EnumDecl:
		c.enum(n)
		return n
	case *ast.BlockStmt:
		c.blockValued(n, !c.takeDiscarded())
		return n
	case ast.Expr:
		x := c.expr(n)
		if rs, ok := x.(ast.Stmt); ok {
			return rs
		}
		return &ast.ExprStmt{X: x}
	}
	return s
}

// loopLabel is one `@name` on a `for` or `while` whose body is being compiled.
type loopLabel struct {
	name string
	pos  token.Pos
	fn   int // compiler.funcs where the loop stands
	used bool
}

// openLabel puts a loop's label in force for its body. A label the same function already
// has in force is refused: `break@x` would have two loops to mean. One outside a closure
// is out of reach anyway, so the closure may reuse it.
func (c *compiler) openLabel(name string, pos token.Pos) {
	if name == "" {
		return
	}
	for _, l := range c.labels {
		if l.name == name && l.fn == c.funcs {
			c.syntaxErrorf(pos, "label '@%s' is already in use at %d:%d", name, l.pos.Line, l.pos.Col)
			break
		}
	}
	c.labels = append(c.labels, loopLabel{name: name, pos: pos, fn: c.funcs})
}

// closeLabel takes a loop's label out of force when its body ends, and warns about one
// no `break` or `next` named.
func (c *compiler) closeLabel(name string) {
	if name == "" {
		return
	}
	l := c.labels[len(c.labels)-1]
	c.labels = c.labels[:len(c.labels)-1]
	if !l.used {
		c.warnAt(l.pos, "unused-label", "label '@%s' is never used", name)
	}
}

// useLabel resolves the label of a `break@x` or `next@x` to the innermost loop carrying
// it. A loop outside the function the statement is in cannot be left from inside it: a
// closure runs whenever its callee calls it, perhaps after the loop is over, which is
// the rule an unlabelled `break` follows too (§8.10).
func (c *compiler) useLabel(name string, pos token.Pos, kw string) {
	if name == "" {
		return
	}
	for i := len(c.labels) - 1; i >= 0; i-- {
		l := &c.labels[i]
		if l.name != name {
			continue
		}
		if l.fn != c.funcs {
			l.used = true
			verb := "break it"
			if kw == "next" {
				verb = "start its next iteration"
			}
			c.syntaxErrorf(pos, "'@%s' labels a loop outside this function; a closure or 'fn' cannot %s", name, verb)
			return
		}
		l.used = true
		return
	}
	c.syntaxErrorf(pos, "no enclosing loop is labelled '@%s'", name)
}

// fnName binds a `fn` declaration's name where it is compiled. Like `=`, it writes the
// nearest binding of the name when there is one (§8.2) — a top-level `fn` was declared
// ahead, to hoist — and declares one here otherwise. The anonymous form binds nothing.
func (c *compiler) fnName(n *ast.FnDecl) {
	c.noteDeclName(n.NamePos, "function")
	if !c.known(n.Name) {
		c.declare(n.Name)
		c.bindAt(n.Name, n.NamePos, resolve.Fn, resolve.Name)
		c.notePending(n.Name, n.NamePos, true)
		c.noteDecl(n.Name, n.NamePos, "function")
		c.declWrite(n.Name, n.NamePos, "function")
		c.declaredAsFn(n.Name)
		return
	}
	c.writeKnown(n.Name, n.NamePos)
	c.useAt(n.Name, n.NamePos, resolve.Name, true)
	c.noteDeclAt(n.Name, n.NamePos, "function")
	c.declWrite(n.Name, n.NamePos, "function")
	c.declaredAsFn(n.Name)
}

// noteDeclAt records a named `fn` or a `record` that writes a binding already there,
// on the binding it writes, keeping a site recorded first. A binding outside the
// function is not given the site: which binding the declaration writes depends on when
// the body runs, so its write is an outward one instead (declWrite).
func (c *compiler) noteDeclAt(name string, pos token.Pos, kind string) {
	// Any function boundary stops the search, a closure's included: which binding a body's
	// declaration reaches is decided when the body runs, so a site recorded across one could
	// name a binding the declaration never writes. Missing that diagnostic is the
	// conservative side, now that most such writes are errors (RFC 0004).
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] && !s.marks[name] {
			if _, ok := s.decls[name]; !ok {
				if s.decls == nil {
					s.decls = map[string]declSite{}
				}
				s.decls[name] = declSite{pos: pos, kind: kind}
			}
			return
		}
		if s.fn {
			return
		}
	}
}

// declWrite makes the pending write a named `fn` or a `record` just recorded a candidate
// for assign-outward, as a plain `=` is: one that reaches a binding outside the nearest
// named function replaces it (RFC 0004).
func (c *compiler) declWrite(name string, pos token.Pos, kind string) {
	n := len(c.scope.pending)
	if n == 0 {
		return
	}
	w := c.scope.pending[n-1]
	if w.name != name || w.pos != pos {
		return
	}
	w.kind = kind
	for s := c.scope; s != nil; s = s.parent {
		if s.named {
			w.outFn, w.read = s, s.reads[name]
			return
		}
	}
}

// block walks a body block in a scope of its own and records the frame it needs.
func (c *compiler) block(b *ast.BlockStmt) { c.blockValued(b, true) }

// blockValued is block for a body whose value may be thrown away (stmtsValued).
func (c *compiler) blockValued(b *ast.BlockStmt, valued bool) {
	if b == nil {
		return
	}
	c.push()
	c.stmtsValued(b.Stmts, valued)
	c.warnUnusedVars()
	b.FrameSize = c.scope.size
	c.pop()
}

// funcScope walks a function or closure body with the parameters bound in the body's
// own scope, because the braces the parameters belong to are the body's braces. warnUnused
// is set for a closure literal, whose unused parameter is one of §17's warnings — a named
// `fn` is an interface and may legitimately ignore an argument.
func (c *compiler) funcScope(params []ast.Param, body *ast.BlockStmt, warnUnused bool, kind resolve.Kind) {
	c.funcs++
	defer func() { c.funcs-- }()
	// A contract is read in the scope the function stands in, before its own parameters
	// exist, so `fn f(Money: Money)` still names the record.
	for _, p := range params {
		c.contractUse(p)
	}
	c.push()
	if c.scope.rs != nil {
		c.scope.rs.Func = true
	}
	c.scope.fn = true
	c.scope.named, c.namedFn = c.namedFn, false
	for i := range params {
		if params[i].Default != nil {
			// A default runs only for a call that leaves its parameter out.
			params[i].Default = c.maybeExpr(params[i].Default)
		}
		c.declare(params[i].Name)
		c.bindAt(params[i].Name, params[i].NamePos, kind, resolve.Name)
	}
	c.fnDepth++
	if body != nil {
		c.stmts(body.Stmts)
		body.FrameSize = c.scope.size
	}
	c.warnUnusedVars()
	c.fnDepth--
	if warnUnused {
		for _, p := range params {
			if p.Name != "" && p.Name != itName && p.Name != blankName && !c.scope.used[p.Name] {
				c.warnAt(p.NamePos, "unused-parameter", "closure parameter '%s' is never used", p.Name)
			}
		}
	}
	c.pop()
}

// contractUse records a parameter contract that names a record, variant or enum as a use
// of that binding (RFC 0010), so references find it and a rename carries it along. The run
// resolves a contract by shape name, not by lexical scope, so a binding of the same name
// that is not a shape — `fn take(Money) { { (m: Money) -> m } }` — does not hide the
// record here either: the nearest *shape* of that name is the one recorded. A kind
// name is not a use of anything: the kinds answer before any record (§7.2), so a contract
// `int` means the kind even beside `record int(x)`. Only `number` and `task` defer to a
// record of their name, and they reach this binding test like any other name. A rename
// that would turn a contract into a kind name changes how many uses the file has, which
// the rename refuses.
func (c *compiler) contractUse(p ast.Param) {
	if c.rec == nil || p.Contract == "" {
		return
	}
	if _, kind := isKindName(Nil(), p.Contract); kind {
		return
	}
	for sc := c.scope; sc != nil; sc = sc.parent {
		if !sc.names[p.Contract] {
			continue
		}
		if b := sc.binds[p.Contract]; b != nil && (b.Kind == resolve.Record || b.Kind == resolve.Enum) {
			c.rec.Use(resolve.Use{Pos: p.ContractPos, Name: p.Contract, Kind: resolve.Name, B: b, Scope: c.scope.rs})
			return
		}
	}
}

// record compiles a `record` declaration (§7.8). The name becomes an ordinary binding —
// the constructor is a function value like any other — and the field defaults are
// compiled in a scope holding the fields, exactly as a `fn`'s are, so a later default may
// read an earlier field.
//
// The *RecordType is built here rather than at run time so that identity belongs to the
// declaration: a `match Money ->` arm asks which shape a value has, and two Runs of one
// *Program must agree on the answer.
func (c *compiler) record(n *ast.RecordDecl) {
	if n.Name == "" {
		return
	}
	c.noteDeclName(n.NamePos, "record")
	if !c.known(n.Name) {
		c.declare(n.Name)
		c.bindAt(n.Name, n.NamePos, resolve.Record, resolve.Name)
		c.notePending(n.Name, n.NamePos, true)
		c.noteDecl(n.Name, n.NamePos, "record")
		c.declWrite(n.Name, n.NamePos, "record")
	} else {
		c.writeKnown(n.Name, n.NamePos)
		c.useAt(n.Name, n.NamePos, resolve.Name, true)
		c.noteDeclAt(n.Name, n.NamePos, "record")
		c.declWrite(n.Name, n.NamePos, "record")
	}
	c.declareRecord(n)
	c.funcScope(n.Fields, nil, false, resolve.Field)
	n.Type = newRecordType(n)
	for _, f := range n.Fields {
		if methodExists(f.Name) {
			// §17: the field wins on this shape, which is what the shape is for — but
			// `m.len` then reads the field and not the count, and that is worth saying
			// once, here, rather than leaving it to be discovered.
			c.warnAt(f.NamePos, "field-shadows-method",
				"record field '%s' shadows the method of that name: on a %s, '.%s' reads the field — write %s(m) for the method",
				f.Name, n.Name, f.Name, f.Name)
		}
	}
}

// enum compiles an `enum` declaration (RFC 0005): its name binds as a record's does, and
// each variant is compiled as the record it is. The *EnumType is built here, for the reason
// a record's type is: identity belongs to the declaration.
func (c *compiler) enum(n *ast.EnumDecl) {
	if n.Name != "" {
		c.noteDeclName(n.NamePos, "enum")
		if !c.known(n.Name) {
			c.declare(n.Name)
			c.bindAt(n.Name, n.NamePos, resolve.Enum, resolve.Name)
			c.notePending(n.Name, n.NamePos, true)
			c.noteDecl(n.Name, n.NamePos, "enum")
			c.declWrite(n.Name, n.NamePos, "enum")
		} else {
			c.writeKnown(n.Name, n.NamePos)
			c.useAt(n.Name, n.NamePos, resolve.Name, true)
			c.noteDeclAt(n.Name, n.NamePos, "enum")
			c.declWrite(n.Name, n.NamePos, "enum")
		}
		c.declareEnum(n)
	}
	for _, v := range n.Variants {
		c.record(v)
	}
	n.Type = newEnumType(n)
}

// itName is the parameter a bare `{ … }` gets (§8.9). It is synthesised rather than
// written, so `{ 1 }` must not be warned about for ignoring it.
const itName = "it"

// blankName is the conventional name of a parameter you do not use (§3.4, §4.1). It is
// an ordinary identifier in every other way; it only exempts `{ (_, v) -> v }` from the
// unused-parameter warning, which is the spelling the spec itself recommends.
const blankName = "_"

// warnIfAssignCond is §17's fourth warning: an assignment that is the whole condition of
// an `if` is almost always a typed `==`. Only a plain `=` qualifies — `:=` is a
// deliberate declaration and a compound assign cannot be confused with a comparison.
func (c *compiler) warnIfAssignCond(cond ast.Expr) {
	a, ok := cond.(*ast.AssignExpr)
	if !ok || a.Op != token.ASSIGN {
		return
	}
	c.warnAt(a.OpPos, "assign-in-condition", "'=' assigns; did you mean '==' ?")
	c.warns[len(c.warns)-1].Fix = &Fix{
		Title: "Replace with '=='",
		Edits: []Edit{{Line: a.OpPos.Line, Col: a.OpPos.Col, Old: "=", New: "=="}},
	}
}

// ---------------------------------------------------------------------------
// Expressions
// ---------------------------------------------------------------------------

func (c *compiler) expr(x ast.Expr) ast.Expr {
	switch n := x.(type) {
	case nil:
		return nil
	case *ast.BlockStmt:
		// A braced `try` clause (§8.11): a block in expression position, and a scope
		// like every other brace.
		c.blockValued(n, !c.takeDiscarded())
		return n
	case *ast.RegexLit:
		c.compileRegex(n)
		return n
	case *ast.StrLit:
		for i := range n.Parts {
			if n.Parts[i].Expr != nil {
				n.Parts[i].Expr = c.expr(n.Parts[i].Expr)
			}
		}
		return n
	case *ast.ArrayLit:
		for i := range n.Elems {
			n.Elems[i] = c.expr(n.Elems[i])
		}
		return n
	case *ast.DictLit:
		c.dict(n)
		return n
	case *ast.DictPattern:
		// Every place a dict pattern may stand converted it already, so one reached as a
		// value is a `{ … }` the parser read in pattern position and something then used
		// as an operand: `{a} + x -> …` (RFC 0002).
		c.syntaxErrorf(n.Lbrace, "a dict pattern stands alone: on the left of '=', as a match arm, as a for variable, or as an element of another pattern")
		return n
	case *ast.Splat:
		// Reached as an element of a literal or an argument list. The anonymous `*` of
		// a match pattern never gets here — the arm turned it into a pattern — so here
		// it has nothing to spread (RFC 0001).
		if n.X == nil {
			c.syntaxErrorf(n.Star, "a bare '*' skips positions only in a match pattern; here it needs a value: *xs")
			return n
		}
		n.X = c.expr(n.X)
		return n
	case *ast.Ident:
		c.ident(n)
		return n
	case *ast.UnaryExpr:
		n.X = c.expr(n.X)
		return foldUnary(n)
	case *ast.BinaryExpr:
		c.warnSelfCompare(n)
		n.L, n.R = c.expr(n.L), c.expr(n.R)
		c.checkRegexEquality(n)
		return foldBinary(n)
	case *ast.LogicalExpr:
		n.L, n.R = c.expr(n.L), c.maybeExpr(n.R)
		return n
	case *ast.TernaryExpr:
		n.Cond, n.Then, n.Else = c.expr(n.Cond), c.maybeExpr(n.Then), c.maybeExpr(n.Else)
		return n
	case *ast.RangeExpr:
		n.Lo, n.Hi = c.expr(n.Lo), c.expr(n.Hi)
		return n
	case *ast.AssignExpr:
		c.assign(n)
		return n
	case *ast.DestructureAssign:
		n.Value = c.expr(n.Value)
		// The names a destructuring creates are locals like any other's; a `for`
		// header's are loop variables, which the same walk binds without tracking.
		prev := c.trackTargets
		c.trackTargets = true
		c.targets(n.Pattern, n.Op)
		c.trackTargets = prev
		return n
	case *ast.IndexExpr:
		n.X, n.Index, n.Index2 = c.expr(n.X), c.expr(n.Index), c.expr(n.Index2)
		return n
	case *ast.CallExpr:
		return c.call(n)
	case *ast.MethodCall:
		return c.methodCall(n)
	case *ast.FuncLit:
		kind := resolve.Param
		if n.ImplicitIt {
			kind = resolve.It
		}
		c.funcScope(n.Params, n.Body, !n.ImplicitIt, kind)
		return n
	case *ast.FnDecl:
		c.fnName(n)
		c.namedFn = n.Name != ""
		c.funcScope(n.Params, n.Body, false, resolve.Param)
		return n
	case *ast.GroupExpr:
		// Parentheses group statements without opening a scope: only a brace does that.
		valued := !c.takeDiscarded()
		c.stmtsValued(n.Stmts, valued)
		return n
	case *ast.IfExpr:
		valued := !c.takeDiscarded()
		c.warnIfAssignCond(n.Cond)
		if b, ok := n.Cond.(*ast.BoolLit); ok {
			c.warnAt(b.Start, "constant-condition", "the condition is always %t: write the branch that runs, or remove the 'if'", b.Value)
		}
		n.Cond = c.expr(n.Cond)
		c.blockValued(n.Then, valued)
		if n.Else != nil {
			// The `else` is a block or the next `if` of a chain, and its value goes
			// where this one's does.
			c.discarded = !valued && takesValue(n.Else)
			n.Else = c.stmt(n.Else)
			c.discarded = false
		}
		return n
	case *ast.WhileExpr:
		// `while true` is how a loop that ends by `break` is spelled; only `false` is dead.
		if b, ok := n.Cond.(*ast.BoolLit); ok && !b.Value {
			c.warnAt(b.Start, "constant-condition", "'while false' never runs its body")
		}
		n.Cond = c.expr(n.Cond)
		// A loop's value is never its body's last statement — `while` gives nil and
		// `for` its iterable — so an assignment there is not a result.
		c.openLabel(n.Label, n.LabelPos)
		c.blockValued(n.Body, false)
		c.closeLabel(n.Label)
		return n
	case *ast.ForExpr:
		n.Iter = c.expr(n.Iter)
		c.push()
		c.declare(n.KeyVar)
		c.bindAt(n.KeyVar, n.KeyPos, resolve.Loop, resolve.Name)
		c.declare(n.ValVar)
		c.bindAt(n.ValVar, n.ValPos, resolve.Loop, resolve.Name)
		// A pattern in the header binds fresh names for each item, which is `:=` (RFC
		// 0002): the loop scope is new, so nothing outside it is written.
		prev, prevHeader := c.trackTargets, c.loopHeader
		c.trackTargets, c.loopHeader = false, true
		c.targets(n.KeyPat, token.DECLARE)
		c.targets(n.ValPat, token.DECLARE)
		c.trackTargets, c.loopHeader = prev, prevHeader
		c.openLabel(n.Label, n.LabelPos)
		if n.Body != nil {
			c.stmtsValued(n.Body.Stmts, false)
			n.Body.FrameSize = c.scope.size
		}
		c.closeLabel(n.Label)
		c.warnUnusedVars()
		c.pop()
		return n
	case *ast.MatchExpr:
		n.Subject = c.expr(n.Subject)
		c.checkCoverage(n)
		if c.rec != nil && n.Subject != nil {
			var at token.Pos
			if n.Enum != nil {
				at = n.Enum.NamePos
			}
			c.rec.Checked = append(c.rec.Checked, at)
		}
		for i := range n.Arms {
			arm := &n.Arms[i]
			c.recordArm(arm, n.Subject != nil)
			if arm.Kind == ast.ArmArray || arm.Kind == ast.ArmDict {
				c.armPattern(arm)
				continue
			}
			for j := range arm.Pats {
				arm.Pats[j] = c.maybeExpr(arm.Pats[j])
			}
			arm.Guard = c.maybeExpr(arm.Guard)
			c.block(arm.Body)
		}
		return n
	case *ast.TryExpr:
		// The value of a `try` is its body's or its fallback's, so both are thrown away
		// when it is.
		valued := !c.takeDiscarded()
		// The body stops where it raises and the fallback runs only then, so neither
		// is sure to run to its end (a braced one opens its own scope anyway).
		c.maybe++
		defer func() { c.maybe-- }()
		n.X = c.exprValued(n.X, valued)
		if n.Var == "" {
			n.Fallback = c.exprValued(n.Fallback, valued)
		} else {
			// `(e) -> …` binds the error dict for the fallback only, in a scope of its
			// own so that a braced fallback still opens its own on top of it.
			c.push()
			c.declare(n.Var)
			c.bindAt(n.Var, n.VarPos, resolve.Rescue, resolve.Name)
			n.Fallback = c.exprValued(n.Fallback, valued)
			c.warnUnusedVars()
			c.pop()
		}
		// An `ensure` runs for its effect; its own value is discarded (§8.11).
		c.blockValued(n.Ensure, false)
		c.warnEmptyTry(n)
		return n
	}
	return x
}

func (c *compiler) dict(n *ast.DictLit) {
	seen := map[string]bool{}
	for _, k := range n.Keys {
		id, shown, pos, ok := constKey(k)
		if !ok {
			continue
		}
		if seen[id] {
			c.warnAt(pos, "duplicate-key", "key %s is written twice; the second wins", shown)
		}
		seen[id] = true
	}
	for i := range n.Keys {
		n.Keys[i] = c.expr(n.Keys[i])
		n.Vals[i] = c.expr(n.Vals[i])
	}
}

// compileRegex is step 1: a bad pattern is a compile error rather than a surprise at
// eval time, and the §11.5 `\\b` lint runs here too.
func (c *compiler) compileRegex(n *ast.RegexLit) {
	for _, msg := range rx.LintPattern(n.Pattern) {
		c.warns = append(c.warns, Warning{Code: "regex-word-boundary", Msg: msg, Line: n.Start.Line, Col: n.Start.Col})
	}
	r, err := c.in.compileRegex(n.Pattern, n.Flags)
	if err != nil {
		if len(c.errs) < maxCompileErrors {
			c.errs = append(c.errs, asError(err).At(c.file, n.Start.Line, n.Start.Col))
		}
		return
	}
	n.Compiled = r
}

// checkRegexEquality is step 6 (D5): `==`/`!=` against a regex literal is the one type
// error that is catchable statically, and the likeliest paste mistake.
func (c *compiler) checkRegexEquality(n *ast.BinaryExpr) {
	if n.Op != token.EQ && n.Op != token.NEQ {
		return
	}
	if !isRegexLit(n.L) && !isRegexLit(n.R) {
		return
	}
	c.syntaxErrorf(n.OpPos, "'%s' with a regex operand: use '~' to match", n.Op)
}

func isRegexLit(x ast.Expr) bool { _, ok := x.(*ast.RegexLit); return ok }

// ident is step 4: every name resolves to a local, a parameter, a declared `fn`, an
// included module, a host function or a builtin, and anything left over is an error —
// there is no bareword-to-string shim (§9.3) and no ambient module (§12.8).
func (c *compiler) ident(n *ast.Ident) {
	if n == nil {
		return
	}
	n.Slot = -1
	switch {
	case c.known(n.Name):
		c.useAt(n.Name, n.Start, resolve.Name, false)
		// An included name is an ordinary binding — the include statement assigns it —
		// but the receiver of a `.` must read members rather than dispatch a method.
		if c.knownModule(n.Name) {
			n.Ref = ast.RefModule
		} else {
			n.Ref = ast.RefLocal
		}
		c.markUsed(n.Name)
	case c.hasFunc(n.Name):
		n.Ref = ast.RefFunc
		c.useAt(n.Name, n.Start, resolve.Name, false)
	default:
		before := len(c.errs)
		msg, fix := undefinedNameMessage(c.in, n.Name, c.visible())
		c.errorf(n.Start, "%s", msg)
		if fix.include != "" {
			c.fixLast(before, c.includeFix(fix.include))
		} else {
			c.fixLast(before, renameFix(n.Start.Line, n.Start.Col, n.Name, fix.rename))
		}
	}
}

// include is the compile-time half of `include` (§12.8). The name it declares is what
// makes a module reachable at all, and the checks here are the ones that can be made
// before anything runs: a built-in module must exist and be enabled, and a path needs a
// host loader. What the module *contains* is settled at run time, exactly as a dict's
// keys always were.
func (c *compiler) include(n *ast.IncludeDecl) {
	if n.Name == "" {
		return
	}
	switch {
	case n.HasPath:
		if c.in.opts.ModuleLoader == nil {
			c.errorf(n.Kw, "cannot include %q: the host did not enable module loading", n.Path)
		}
	default:
		if _, ok := lookupIncludable(c.in, n.Name); !ok {
			c.errorf(n.NamePos, "%s", unknownModuleMessage(c.in, n.Name))
		}
	}
	rebinds := c.known(n.Name)
	if rebinds {
		c.writeKnown(n.Name, n.NamePos)
		c.warnAt(n.NamePos, "include-rebinds", "'%s' is already bound; the include replaces it", n.Name)
		// The include writes the name as `=` does (Env.Set): where it already lives,
		// in this scope or an enclosing one, so it is an occurrence of that binding,
		// and so are the reads after it in this scope.
		c.useAt(n.Name, n.NamePos, resolve.Name, true)
		b := c.nearest(n.Name)
		if !c.scope.names[n.Name] || c.scope.marks[n.Name] {
			c.markModule(n.Name)
		} else {
			c.declareModule(n.Name)
		}
		if c.rec != nil {
			c.scope.binds[n.Name] = b
		}
	} else {
		c.declareModule(n.Name)
		kind := resolve.Module
		if n.HasPath {
			kind = resolve.Include
		}
		c.bindAt(n.Name, n.NamePos, kind, resolve.Name)
		c.notePending(n.Name, n.NamePos, true)
	}
	if n.HasPath {
		delete(c.scope.builtin, n.Name)
	} else {
		if c.scope.builtin == nil {
			c.scope.builtin = map[string]bool{}
		}
		c.scope.builtin[n.Name] = true
	}
}

// export compiles the declaration an `export` wraps and checks the bare form names a
// binding that exists. Exports are only read when the file is included (§12.8); running
// it directly ignores them, so the same script is both a program and a module.
func (c *compiler) export(n *ast.ExportDecl) {
	if n.Decl != nil {
		n.Decl = c.stmt(n.Decl)
		return
	}
	for i, name := range n.Names {
		if !c.known(name) {
			c.errorf(n.Kw, "cannot export '%s': it is not defined", name)
			continue
		}
		c.markUsed(name)
		if i < len(n.NamePos) {
			c.useAt(name, n.NamePos[i], resolve.Name, false)
		}
	}
}

// assign resolves an assignment target. `=`, `:=`, `||=` and `??=` may create the
// binding; every other compound operator reads the current value first and therefore
// needs one to exist (§8.5).
func (c *compiler) assign(n *ast.AssignExpr) {
	// An index or field target's receiver and key run before the value (§8.8), so they
	// are compiled first: a `:=` in the index binds before the value's names resolve.
	switch t := n.Target.(type) {
	case *ast.IndexExpr:
		n.Target = c.expr(t)
	case *ast.FieldExpr:
		c.fieldTarget(t)
	}
	if t, ok := n.Target.(*ast.Ident); ok && n.Op != token.ASSIGN && n.Op != token.DECLARE {
		// A compound operator reads its target before the value runs, so a write in the
		// value comes after that read (assign-outward), even when the binding it reads is
		// one written below the function.
		c.markUsed(t.Name)
	}
	switch n.Op {
	case token.OR_EQ, token.AND_EQ, token.NIL_EQ:
		// The value runs only when the target's current value asks for it. A target
		// nothing binds yet at compile time may still be bound when this runs (a
		// function body looks names up at run time), so the value stays conditional.
		n.Value = c.maybeExpr(n.Value)
	default:
		n.Value = c.expr(n.Value)
	}
	switch t := n.Target.(type) {
	case *ast.Ident:
		t.Slot = -1
		t.Ref = ast.RefLocal
		switch n.Op {
		case token.DECLARE:
			if d, ok := c.scope.consts[t.Name]; ok {
				c.constError(t.Name, t.Start, d)
			}
			if d, ok := c.scope.decls[t.Name]; ok {
				c.declWarnAt(t.Name, t.Start, d)
			}
			c.declare(t.Name)
			c.bindAt(t.Name, t.Start, resolve.Declared, resolve.Name)
			c.noteLocal(t)
		case token.ASSIGN, token.OR_EQ, token.NIL_EQ:
			c.outward = n.Op == token.ASSIGN
			defer func() { c.outward = false }()
			if !c.known(t.Name) {
				c.declare(t.Name)
				c.bindAt(t.Name, t.Start, resolve.Assigned, resolve.Name)
				c.noteLocal(t)
				c.notePending(t.Name, t.Start, true)
			} else {
				c.writeKnown(t.Name, t.Start)
				c.useAt(t.Name, t.Start, resolve.Name, true)
				if n.Op != token.ASSIGN {
					// `||=` and `??=` read the binding to decide whether to write it.
					c.markUsed(t.Name)
				}
			}
		default:
			// Every other compound operator reads the target before writing it, so it
			// both requires a binding and counts as a use of one.
			if !c.known(t.Name) {
				c.errorf(t.Start, "undefined variable '%s'", t.Name)
			}
			c.writeKnown(t.Name, t.Start)
			c.useAt(t.Name, t.Start, resolve.Name, true)
			c.markUsed(t.Name)
		}
	case *ast.IndexExpr, *ast.FieldExpr:
		// Compiled before the value.
	case *ast.GlobalVar:
		// A $var needs no declaration: writing one inserts into the globals table (§10).
	default:
		c.syntaxErrorf(n.OpPos, "cannot assign to this expression")
	}
}

// fieldTarget resolves `m.amount = …` (RFC 0003) by the rule that governs the read
// (§7.8): the name must be a field of some record this unit declares. A write has no
// UFCS reading to fall back on — `x.len = 3` cannot mean a call — so any other name is
// the diagnostic, and the spelling that writes a plain dict's entry is the fix.
func (c *compiler) fieldTarget(t *ast.FieldExpr) {
	t.X = c.expr(t.X)
	if c.recordField(t.Name) || c.importedField(t.Name) {
		return
	}
	fields := make([]string, 0, len(c.fields)+len(c.importedFields))
	for f := range c.fields {
		fields = append(fields, f)
	}
	for f := range c.importedFields {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	if s := suggest(t.Name, fields); s != "" {
		before := len(c.errs)
		c.syntaxErrorf(t.NamePos, "cannot assign to '.%s': not a record field; did you mean '.%s'?", t.Name, s)
		c.fixLast(before, renameFix(t.NamePos.Line, t.NamePos.Col, t.Name, s))
		return
	}
	c.syntaxErrorf(t.NamePos, "cannot assign to '.%s': not a record field (a dict entry is written d[\"%s\"] = …)", t.Name, t.Name)
}

// targets resolves the left side of a destructuring assignment: the rule a single `=`
// follows (§8.2), applied once per position (§8.15).
func (c *compiler) targets(x ast.Expr, op token.Kind) {
	switch pat := x.(type) {
	case *ast.ArrayPattern:
		c.arrayTargets(pat, op)
	case *ast.DictPattern:
		for i := range pat.Entries {
			en := &pat.Entries[i]
			switch t := en.Value.(type) {
			case *ast.Ident:
				c.target(t, op, shortUse(en.Short))
			case *ast.IndexExpr:
				en.Value = c.expr(t)
			case *ast.FieldExpr:
				c.fieldTarget(t)
			case *ast.ArrayPattern, *ast.DictPattern:
				c.targets(t, op)
			}
		}
		if pat.Rest != nil {
			c.target(pat.Rest, op, resolve.Name)
		}
	}
}

func (c *compiler) arrayTargets(pat *ast.ArrayPattern, op token.Kind) {
	for i, el := range pat.Elems {
		switch t := el.(type) {
		case *ast.ArrayPattern, *ast.DictPattern:
			c.targets(t, op)
		case *ast.Ident:
			c.target(t, op, resolve.Name)
		case *ast.Splat:
			if id, ok := t.X.(*ast.Ident); ok {
				c.target(id, op, resolve.Name)
			}
		case *ast.IndexExpr:
			pat.Elems[i] = c.expr(t)
		case *ast.FieldExpr:
			c.fieldTarget(t)
		case *ast.GlobalVar:
			// A $var needs no declaration: writing one inserts into the globals table (§10).
		}
	}
}

// target resolves one name a destructuring writes: `:=` declares it, and `=` declares it
// only where no enclosing scope already has it, exactly as a single `=` does (§8.2).
func (c *compiler) target(t *ast.Ident, op token.Kind, use resolve.UseKind) {
	t.Slot, t.Ref = -1, ast.RefLocal
	c.outward = op == token.ASSIGN && !c.loopHeader
	defer func() { c.outward = false }()
	if op == token.DECLARE {
		if d, ok := c.scope.consts[t.Name]; ok {
			c.constError(t.Name, t.Start, d)
		}
		if d, ok := c.scope.decls[t.Name]; ok && !c.loopHeader {
			c.declWarnAt(t.Name, t.Start, d)
		}
	}
	if op == token.DECLARE || !c.known(t.Name) {
		if op != token.DECLARE {
			c.notePending(t.Name, t.Start, true)
		}
		c.declare(t.Name)
		kind := resolve.Assigned
		switch {
		case c.loopHeader:
			kind = resolve.Loop
		case op == token.DECLARE:
			kind = resolve.Declared
		}
		c.bindAt(t.Name, t.Start, kind, use)
		if c.trackTargets {
			c.noteLocal(t)
		}
		return
	}
	c.writeKnown(t.Name, t.Start)
	c.useAt(t.Name, t.Start, use, true)
}

// shortUse is how a dict pattern entry's binding is recorded: a `{name}` entry spells the
// key and the binding once (internal/resolve).
func shortUse(short bool) resolve.UseKind {
	if short {
		return resolve.Short
	}
	return resolve.Name
}

// recordArm settles each `Name {…}` the parser left in a value arm (RFC 0002). When Name
// is a record the arm is a record shape — a dict pattern that also asks for the shape,
// alone in its arm and with a subject, as a dict pattern is. When it is not, the pattern
// gives way to the call it also reads as, `choose {it}`, and the arm means what it meant.
func (c *compiler) recordArm(arm *ast.MatchArm, hasSubject bool) {
	if arm.Kind != ast.ArmValue {
		return
	}
	guessed := arm.Guard != nil && c.recordShape(arm)
	for j, pat := range arm.Pats {
		dp, ok := pat.(*ast.DictPattern)
		if !ok || dp.Record == nil {
			continue
		}
		// collectRebinds guessed what a guarded arm is before any scope existed; when the
		// name reaches something else here, the pass must run again with the answer.
		if found := c.patternRecord(dp) != nil; arm.Guard != nil && len(arm.Pats) == 1 && found != guessed {
			if c.redo == nil {
				c.redo = map[int]bool{}
			}
			c.redo[dp.Pos().Offset] = found
		}
		if c.patternRecord(dp) == nil {
			arm.Pats[j] = c.notARecord(dp)
			continue
		}
		switch {
		case len(arm.Pats) > 1:
			c.syntaxErrorf(dp.Pos(), "a record pattern must be the only pattern in its arm")
		case !hasSubject:
			c.syntaxErrorf(dp.Pos(), "a record pattern needs a subject: match m { %s {…} -> … }", dp.RecordName())
		default:
			arm.Kind = ast.ArmDict
		}
	}
}

// notARecord is what `Name {…}` becomes when Name is not a record: the call with a
// trailing closure it also reads as, or — for a shape no closure has, `f {a, b}` — the
// diagnostic that names the rule.
func (c *compiler) notARecord(dp *ast.DictPattern) ast.Expr {
	if dp.Alt != nil {
		return dp.Alt
	}
	if dp.Module != nil {
		why := "it exports no record of that name"
		switch {
		case !c.knownModule(dp.Module.Name):
			why = fmt.Sprintf("'%s' is not a module this file includes", dp.Module.Name)
		case !c.in.opts.CompileIncludes:
			why = "the host compiles without reading includes (Options.CompileIncludes)"
		case c.twice[dp.Module.Name]:
			why = fmt.Sprintf("the file includes '%s' more than once, so which module it names depends on when the arm runs", dp.Module.Name)
		case c.imports[dp.Module.Name] == nil:
			why = "the module could not be read at compile time"
		}
		c.syntaxErrorf(dp.Pos(), "'%s {…}' is not a record pattern: %s", dp.RecordName(), why)
		return dp
	}
	c.syntaxErrorf(dp.Pos(), "'%s' is not a record, so '%s {…}' is not a pattern: a record pattern takes the name of a record declaration",
		dp.Record.Name, dp.Record.Name)
	return dp
}

// recordFields checks a record pattern's keys against the declaration (RFC 0002): a field
// the record does not have is a misspelling, and the pattern could never fire.
func (c *compiler) recordFields(dp *ast.DictPattern, d *ast.RecordDecl) {
	have := make(map[string]bool, len(d.Fields))
	names := make([]string, len(d.Fields))
	for i, f := range d.Fields {
		have[f.Name] = true
		names[i] = f.Name
	}
	for _, en := range dp.Entries {
		if !have[en.Key] {
			c.syntaxErrorf(en.KeyPos, "record %s has no field '%s'; it has %s", d.Name, en.Key, strings.Join(names, ", "))
		}
	}
}

// armPattern compiles an arm whose pattern binds (§5.3). The names go into a scope of
// their own — the arm body's — so the guard and the body both see them and nothing after
// the arm does, which is exactly how a `for` treats its loop variables.
func (c *compiler) armPattern(arm *ast.MatchArm) {
	c.push()
	for _, pat := range arm.Pats {
		c.bindings(pat)
	}
	arm.Guard = c.expr(arm.Guard)
	if arm.Body != nil {
		c.stmts(arm.Body.Stmts)
		arm.Body.FrameSize = c.scope.size
	}
	c.warnUnusedVars()
	c.pop()
}

// bindings declares the names an array pattern binds and compiles the elements that are
// comparisons rather than bindings.
func (c *compiler) bindings(x ast.Expr) {
	switch pat := x.(type) {
	case *ast.ArrayPattern:
		c.arrayBindings(pat)
	case *ast.DictPattern:
		if pat.Record != nil {
			// The shape is asked of the constructor the name holds when the arm runs,
			// as the bare `Money ->` arm does (§7.8); the fields are checked now.
			if d := c.patternRecord(pat); d != nil && d != someRecord {
				c.recordFields(pat, d)
			}
			if pat.Module != nil {
				// The constructor is the module's member, read when the arm runs.
				if id, ok := c.expr(pat.Module).(*ast.Ident); ok {
					pat.Module = id
				}
			} else if id, ok := c.expr(pat.Record).(*ast.Ident); ok {
				pat.Record = id
			}
		}
		// Left to right, as an array's positions are: a comparison may name what an
		// earlier key bound.
		for i := range pat.Entries {
			en := &pat.Entries[i]
			switch t := en.Value.(type) {
			case *ast.Ident:
				if en.In {
					en.Value = c.expr(t)
					continue
				}
				t.Slot, t.Ref = -1, ast.RefLocal
				c.declare(t.Name)
				c.bindAt(t.Name, t.Start, resolve.Arm, shortUse(en.Short))
			case *ast.ArrayPattern, *ast.DictPattern:
				en.Value = c.nestedPattern(t)
			default:
				en.Value = c.expr(t)
			}
		}
		if pat.Rest != nil {
			pat.Rest.Slot, pat.Rest.Ref = -1, ast.RefLocal
			c.declare(pat.Rest.Name)
			c.bindAt(pat.Rest.Name, pat.Rest.Start, resolve.Arm, resolve.Name)
		}
	}
}

// nestedPattern compiles a pattern inside another and returns what stands in its place:
// a `Name {…}` whose Name is not a record gives way to the call it also reads as, which
// is then compared like any other value (RFC 0002).
func (c *compiler) nestedPattern(x ast.Expr) ast.Expr {
	if dp, ok := x.(*ast.DictPattern); ok && dp.Record != nil && c.patternRecord(dp) == nil {
		if alt := c.notARecord(dp); alt != dp {
			return c.expr(alt)
		}
		return dp
	}
	c.bindings(x)
	return x
}

func (c *compiler) arrayBindings(pat *ast.ArrayPattern) {
	for i, el := range pat.Elems {
		switch t := el.(type) {
		case *ast.ArrayPattern, *ast.DictPattern:
			pat.Elems[i] = c.nestedPattern(t)
		case *ast.Ident:
			t.Slot, t.Ref = -1, ast.RefLocal
			c.declare(t.Name)
			c.bindAt(t.Name, t.Start, resolve.Arm, resolve.Name)
		case *ast.Splat:
			// `*rest` binds the tail; the anonymous `*` binds nothing (RFC 0001).
			if id, ok := t.X.(*ast.Ident); ok {
				id.Slot, id.Ref = -1, ast.RefLocal
				c.declare(id.Name)
				c.bindAt(id.Name, id.Start, resolve.Arm, resolve.Name)
			}
		default:
			pat.Elems[i] = c.expr(el)
		}
	}
}

// creditCallee credits, in source order, the reads a computed callee makes before the
// call's arguments run: the name it starts from (d under `d[k]`, `d.f()` or `d()`), then
// each link left to right, an index, a method name, the arguments. A receiver that is
// itself pure (`[1].pick()`) is walked past the same way. It stops at the first
// operand that could write a name (an assignment, a call, a literal function): a read
// after a write in source order must not count for it (§17). `defined(k)` asks about k
// and does not read it, unless a binding of the program's answers to defined.
func (c *compiler) creditCallee(e ast.Expr) {
	var chain []ast.Expr
	for base := false; !base; {
		switch x := e.(type) {
		case *ast.IndexExpr:
			chain, e = append(chain, x), x.X
		case *ast.MethodCall:
			chain, e = append(chain, x), x.Recv
		case *ast.CallExpr:
			chain, e = append(chain, x), x.Fn
		default:
			base = true
		}
	}
	if !c.creditPure(e) {
		return
	}
	for i := len(chain) - 1; i >= 0; i-- {
		switch x := chain[i].(type) {
		case *ast.IndexExpr:
			if !c.creditPure(x.Index) || !c.creditPure(x.Index2) {
				return
			}
		case *ast.MethodCall:
			if id, ok := x.Recv.(*ast.Ident); !ok || !c.knownModule(id.Name) {
				if c.localCandidate(x.Name) {
					c.markUsed(x.Name)
				}
			}
			// The invocation itself could write a name: its receiver, name and
			// arguments come first, and the walk stops after them.
			c.creditArgs(x.Args, x.Named)
			return
		case *ast.CallExpr:
			if id, ok := x.Fn.(*ast.Ident); ok && id.Name == definedName && !c.known(id.Name) && !c.definedReaches(id.Pos().Offset) && len(x.Args) == 1 {
				// The form call treats as a question about a name, not a read of it.
				// A binding of defined in a scope around the call can shadow it at run
				// time (evalCallExpr looks the name up), so that case counts as a read.
				switch x.Args[0].(type) {
				case *ast.Ident, *ast.GlobalVar:
					continue
				}
			}
			c.creditArgs(x.Args, x.Named)
			return
		}
	}
}

func (c *compiler) creditArgs(args []ast.Expr, named []ast.NamedArg) bool {
	for _, a := range args {
		if !c.creditPure(a) {
			return false
		}
	}
	for _, a := range named {
		if !c.creditPure(a.Value) {
			return false
		}
	}
	return true
}

// creditPure credits the names in an operand that cannot write one, built of names,
// literals and operators, and reports whether it was one; it credits nothing past the
// first part that could. A nil operand (`d[k]` has no second index) is pure.
func (c *compiler) creditPure(e ast.Expr) bool {
	switch x := e.(type) {
	case nil, *ast.NilLit, *ast.BoolLit, *ast.IntLit, *ast.FloatLit, *ast.RegexLit, *ast.GlobalVar:
		// A regex literal does not interpolate, and a $var reads the globals table:
		// neither can write a name a function binds.
		return true
	case *ast.StrLit:
		// An interpolated part is an expression like any other, in source order.
		for _, part := range x.Parts {
			if !c.creditPure(part.Expr) {
				return false
			}
		}
		return true
	case *ast.Ident:
		c.creditRead(x)
		return true
	case *ast.UnaryExpr:
		return c.creditPure(x.X)
	case *ast.BinaryExpr:
		return c.creditPure(x.L) && c.creditPure(x.R)
	case *ast.LogicalExpr:
		return c.creditPure(x.L) && c.creditPure(x.R)
	case *ast.IndexExpr:
		return c.creditPure(x.X) && c.creditPure(x.Index) && c.creditPure(x.Index2)
	case *ast.GroupExpr:
		if len(x.Stmts) == 1 {
			if es, ok := x.Stmts[0].(*ast.ExprStmt); ok {
				return c.creditPure(es.X)
			}
		}
		return false
	case *ast.TernaryExpr:
		// Both branches count, even the one that does not run.
		return c.creditPure(x.Cond) && c.creditPure(x.Then) && c.creditPure(x.Else)
	case *ast.RangeExpr:
		return c.creditPure(x.Lo) && c.creditPure(x.Hi)
	case *ast.ArrayLit:
		return c.creditArgs(x.Elems, nil)
	case *ast.DictLit:
		for i := range x.Keys {
			if !c.creditPure(x.Keys[i]) || !c.creditPure(x.Vals[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func (c *compiler) creditRead(id *ast.Ident) {
	if c.localCandidate(id.Name) {
		c.markUsed(id.Name)
	}
}

// call resolves `f(…)`. A bare name here must be callable; a module is not.
func (c *compiler) call(n *ast.CallExpr) ast.Expr {
	id, isName := n.Fn.(*ast.Ident)
	if isName && id.Name == definedName && !c.known(id.Name) {
		// `defined(x)` takes a name, not a value, so its argument is not resolved.
		if len(n.Args) == 1 {
			switch a := n.Args[0].(type) {
			case *ast.Ident:
				// The name is asked about, not read; it still names the binding it asks
				// about, which a rename has to follow.
				c.useAt(id.Name, id.Start, resolve.Name, false)
				c.useAt(a.Name, a.Start, resolve.Name, false)
				return n
			case *ast.GlobalVar:
				c.useAt(id.Name, id.Start, resolve.Name, false)
				return n
			}
		}
	}
	// A named callee stands before its arguments, so it is read first in source order,
	// which is the order assign-outward counts (§17): `cb((cb = g))` reads cb before
	// writing it. A binding the unit declares further down counts too, since the call
	// looks the binding up before any function of that name when it runs. Any other
	// callee still compiles after the arguments: a function literal's body may read a
	// name an argument binds (`{ (a) -> n + a }((n := 1))`), and runs after it. Only the
	// read is credited early, for the names a computed callee reads (creditCallee):
	// `d[k]((d = g))` reads d and k before the argument writes either.
	if isName {
		if c.localCandidate(id.Name) {
			c.markUsed(id.Name)
		}
	} else {
		c.creditCallee(n.Fn)
	}
	for i := range n.Args {
		n.Args[i] = c.expr(n.Args[i])
	}
	for i := range n.Named {
		n.Named[i].Value = c.expr(n.Named[i].Value)
	}
	if !isName {
		n.Fn = c.expr(n.Fn)
		return n
	}
	id.Slot = -1
	c.calleeAt(id.Name, id.Start, len(n.Args) > 0)
	switch {
	case c.knownModule(id.Name):
		// A module is a dict of names; calling it means nothing. `include json` used to
		// leave `json(x)` the §12.1 function — one name with two roles, decided by the
		// call position — and that is exactly the ambiguity §12.8 refuses everywhere
		// else, so it is now the error it always looked like.
		c.markUsed(id.Name)
		c.errorf(id.Start, "%s", moduleNotCallableMessage(c.in, id.Name, c.hasFunc(id.Name)))
	case c.known(id.Name):
		id.Ref = ast.RefLocal
		c.markUsed(id.Name)
	case c.hasFunc(id.Name):
		id.Ref = ast.RefFunc
	case len(n.Args) == 0 && len(n.Named) > 0 && c.hasMethod(id.Name):
		// A stdlib row is reached through the first argument's kind, so a call that
		// gives only names has no receiver to dispatch on and can never resolve. Left
		// to the run time it comes out as `undefined function 'filter'` — about a name
		// that plainly exists — so the one true thing is said here instead (§5.6).
		what := "'" + n.Named[0].Name + " = …'"
		if n.Named[0].Spread {
			what = "a '**' spread"
		}
		c.argErrorf(n.Named[0].NamePos,
			"%s takes its arguments by position, so %s has no parameter to bind", id.Name, what)
	case len(n.Args) > 0 && c.hasMethod(id.Name):
		// One namespace, not two (§12): `filter(xs, f)` is `xs.filter(f)`, so a name
		// that is only a stdlib row of some kind is callable in prefix position too.
		// Which kind it belongs to depends on the first argument's value, so the
		// resolution itself stays at run time, in callFunction.
		id.Ref = ast.RefBuiltin
	default:
		if len(c.errs) < maxCompileErrors {
			err := undefinedFunctionError(id.Name, c.visible())
			if gap := capabilityGap(c.in, id.Name); gap != "" {
				err = nameErrorf("undefined function '%s': %s", id.Name, gap)
			} else {
				err.Fix = renameFix(id.Start.Line, id.Start.Col, id.Name, suggest(id.Name, namePool(c.visible())))
			}
			c.errs = append(c.errs, err.At(c.file, id.Start.Line, id.Start.Col))
		}
	}
	return n
}

// methodCall is step 2, UFCS resolution. A name the receiver's kind cannot possibly
// answer is a call of the function of that name with the receiver as its first
// argument (D18); a name that is neither a method of any kind nor a visible function is
// `undefined method`.
func (c *compiler) methodCall(n *ast.MethodCall) ast.Expr {
	module := false
	if id, ok := n.Recv.(*ast.Ident); ok {
		c.ident(id)
		module = id.Ref == ast.RefModule
		// A member the module has but the host withholds — io.rm without
		// Options.FSMutations — is said to be that here, with what is missing, rather
		// than as an unknown name when the line runs (§12.13).
		if module && !c.rebound[id.Name] && c.builtinModule(id.Name) {
			if msg := closedMemberMessage(id.Name, n.Name, &c.in.opts); msg != "" {
				c.errorf(n.NamePos, "%s", msg)
			}
		}
		// `json.parse(s)` without `include json` used to work by ambience and now must
		// not. The name still resolves — `json` is also the §12.1 function — so say the
		// one useful thing instead of letting it fail as `undefined method` (§12.8).
		if !module && id.Ref == ast.RefFunc && c.missingInclude(id.Name) {
			before := len(c.errs)
			c.errorf(id.Start, "'%s' is a module: add `include %s` at the top of the file", id.Name, id.Name)
			c.fixLast(before, c.includeFix(id.Name))
			// Treat it as the module it is meant to be: one diagnostic is the fix, and
			// `undefined method 'parse'` underneath it is only noise (§17).
			module = true
		}
	} else {
		n.Recv = c.expr(n.Recv)
	}
	if !module && c.localCandidate(n.Name) {
		// A name the unit binds is tried before the stdlib table when this runs (§8.7),
		// and it stands before the arguments, so it is read first in source order, which
		// assign-outward counts (§17): `xs.each((each = g))` reads each before writing it,
		// also where each is declared further down.
		c.markUsed(n.Name)
	}
	if n.Safe {
		// `?.` on nil evaluates none of its arguments.
		c.maybe++
	}
	for i := range n.Args {
		n.Args[i] = c.expr(n.Args[i])
	}
	for i := range n.Named {
		n.Named[i].Value = c.expr(n.Named[i].Value)
	}
	if n.Safe {
		c.maybe--
	}
	funcClaims := (c.known(n.Name) && !c.knownModule(n.Name)) || c.hasFunc(n.Name)
	if c.rec != nil && !module && c.enumMeta(n.Name) {
		c.rec.Variants = append(c.rec.Variants, n.NamePos)
	}
	if module || c.hasMethod(n.Name) || c.recordField(n.Name) || c.enumMeta(n.Name) && !funcClaims {
		// A module member, a real method and a record's field are all resolved by the
		// receiver's value, so the dispatch stays where it belongs, at run time. The
		// field is tested before the UFCS rewrite below on purpose: where a record's
		// field and a function share a name, `m.total` must reach the field and `x.total`
		// on anything else must still reach the function, and only the value can say
		// which (§7.8).
		//
		// A binding of the same name in scope is recorded here, and tried before the
		// stdlib table at run time (§8.7): whether it holds a function is the value's to
		// say, so the decision cannot be made now.
		if !module && c.localCandidate(n.Name) {
			n.Local = true
			c.markUsed(n.Name)
			c.useAt(n.Name, n.NamePos, resolve.MethodLocal, false)
		} else if !module {
			c.useAt(n.Name, n.NamePos, resolve.MethodFree, false)
		}
		return n
	}
	if funcClaims {
		kind := resolve.Method
		if n.Safe && !module && c.localCandidate(n.Name) {
			// `?.` keeps the dispatch for run time (below), where the receiver's own
			// field is read before the binding, as for MethodLocal.
			kind = resolve.MethodLocal
		}
		if c.known(n.Name) && !c.knownModule(n.Name) {
			c.useAt(n.Name, n.NamePos, kind, false)
		} else if c.rec != nil {
			c.rec.Use(resolve.Use{Pos: n.NamePos, Name: n.Name, Kind: kind, Scope: c.scope.rs, Builtin: c.hasFunc(n.Name)})
		}
		if r := c.importedFields[n.Name]; r != "" && !(c.enumMeta(n.Name) && c.namesEnum(n.Recv)) {
			// A field another module's record declares never takes a call away from a
			// function this unit can see (RFC 0003): the call stays what it compiled to
			// before CompileIncludes, and the overlap is said once, here.
			c.warnAt(n.NamePos, "function-shadows-field", "'%s' is also a field of %s; this calls the function — read the field with m[\"%s\"]", n.Name, r, n.Name)
		}
		if n.Safe {
			// `?.` must not evaluate anything when the receiver is nil (§4.3), which a
			// plain call cannot express; the evaluator's UFCS fallback handles it — and
			// it must see the script's binding before a host function of the same name.
			if !module && c.localCandidate(n.Name) {
				n.Local = true
				c.markUsed(n.Name)
			}
			return n
		}
		fn := &ast.Ident{Name: n.Name, Slot: -1, Start: n.NamePos, Stop: n.NamePos}
		fn.Ref = ast.RefFunc
		if c.known(n.Name) && !c.knownModule(n.Name) {
			// RefFunc where the name is also a module: the step over the binding is the
			// point, since `x.json` means the function even where `json` is included.
			fn.Ref = ast.RefLocal
			c.markUsed(n.Name)
		}
		args := make([]ast.Expr, 0, len(n.Args)+1)
		args = append(append(args, n.Recv), n.Args...)
		// Where an enum is in sight, an enum receiver still answers `.variants` itself;
		// anything else gets this call exactly as it is without one (RFC 0005).
		return &ast.CallExpr{Fn: fn, Args: args, Named: n.Named, Lparen: n.NamePos, Stop: n.Stop, Variants: c.enumMeta(n.Name)}
	}
	if c.importedField(n.Name) {
		// A field of a record an included module exports (RFC 0003). Only where nothing
		// else claimed the name: the dispatch at run time reads the receiver's own shape
		// first, as for a field this unit declares (§7.8).
		if c.localCandidate(n.Name) {
			n.Local = true
			c.markUsed(n.Name)
			c.useAt(n.Name, n.NamePos, resolve.MethodLocal, false)
		} else {
			c.useAt(n.Name, n.NamePos, resolve.MethodFree, false)
		}
		return n
	}
	c.useAt(n.Name, n.NamePos, resolve.MethodFree, false)
	c.undefinedMethod(n.Name, n.NamePos)
	return n
}

// undefinedMethod produces §5.6's message shape, with a suggestion drawn from every
// method table and every function name — the receiver's kind is not known statically,
// so the whole namespace is the candidate pool.
func (c *compiler) undefinedMethod(name string, pos token.Pos) {
	if gap := capabilityGap(c.in, name); gap != "" {
		c.errorf(pos, "undefined method '%s': %s", name, gap)
		return
	}
	if c.pool == nil {
		for _, k := range dispatchKinds {
			c.pool = append(c.pool, MethodNames(k)...)
		}
		c.pool = append(c.pool, BuiltinNames()...)
		c.pool = append(c.pool, c.visible()...)
		for f := range c.fields {
			// A record's field is reached with a '.' like a method (§7.8), so a mistyped
			// one is this diagnostic and its fix belongs in this pool.
			c.pool = append(c.pool, f)
		}
		for f := range c.importedFields {
			c.pool = append(c.pool, f)
		}
		if c.enums {
			c.pool = append(c.pool, "variants")
		}
	}
	why := ""
	if len(c.importFails) > 0 {
		// A field of a module's record is only known when the module could be read, so
		// a name nothing resolved may be one: say which include was not (RFC 0003).
		why = "; " + strings.Join(c.importFails, "; ")
	}
	if s := suggest(name, c.pool); s != "" {
		before := len(c.errs)
		c.errorf(pos, "undefined method '%s'; did you mean '%s'?%s", name, s, why)
		c.fixLast(before, renameFix(pos.Line, pos.Col, name, s))
		return
	}
	c.errorf(pos, "undefined method '%s'%s", name, why)
}

// dispatchKinds is every kind a method may be registered under, plus the universal
// table. It is what makes "is this name a method of anything?" a decidable question at
// compile time.
var dispatchKinds = [...]Kind{
	KNil, KBool, KInt, KFloat, KString, KRegex, KArray, KDict, KFunc, KTime, KRange, KTask, KSeq, KAny,
}

// hasMethod is methodExists with this interpreter's Unregister list applied, so a name
// the host has taken away is reported at compile time in both of its spellings rather
// than resolving to a stdlib row the script is no longer allowed to reach.
func (c *compiler) hasMethod(name string) bool {
	return !c.in.isRemoved(name) && methodExists(name)
}

func methodExists(name string) bool {
	for _, k := range dispatchKinds {
		if _, ok := LookupMethod(k, name); ok {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Constant folding (§6.3 step 5)
// ---------------------------------------------------------------------------

// foldBinary folds literal arithmetic and literal string concatenation. Division and
// modulo are deliberately left alone: their error cases belong to the evaluator, and
// nobody writes `7 / 0` in a condition.
func foldBinary(n *ast.BinaryExpr) ast.Expr {
	switch n.Op {
	case token.PLUS, token.MINUS, token.STAR:
	default:
		return n
	}
	if a, ok := numLit(n.L); ok {
		if b, ok := numLit(n.R); ok {
			switch n.Op {
			case token.PLUS:
				return litOf(addNum(a, b), n.Pos(), n.End())
			case token.MINUS:
				return litOf(subNum(a, b), n.Pos(), n.End())
			}
			return litOf(mulNum(a, b), n.Pos(), n.End())
		}
	}
	if n.Op != token.PLUS {
		return n
	}
	l, lok := n.L.(*ast.StrLit)
	r, rok := n.R.(*ast.StrLit)
	if lok && rok && l.IsConst() && r.IsConst() {
		return litOf(Str(l.ConstText()+r.ConstText()), n.Pos(), n.End())
	}
	return n
}

// foldUnary folds `-1` and `+1` into a literal, so a negative constant costs no node.
func foldUnary(n *ast.UnaryExpr) ast.Expr {
	v, ok := numLit(n.X)
	if !ok {
		return n
	}
	switch n.Op {
	case token.PLUS:
		return litOf(v, n.Pos(), n.End())
	case token.MINUS:
		if v.Kind() == KInt {
			if v.Int() == math.MinInt64 { // negating it promotes to Float; leave that to the evaluator
				return n
			}
			return litOf(Int(-v.Int()), n.Pos(), n.End())
		}
		return litOf(Float(-v.Float()), n.Pos(), n.End())
	}
	return n
}

func numLit(x ast.Expr) (Value, bool) {
	switch n := x.(type) {
	case *ast.IntLit:
		return Int(n.Value), true
	case *ast.FloatLit:
		return Float(n.Value), true
	}
	return Nil(), false
}

func litOf(v Value, start, stop token.Pos) ast.Expr {
	switch v.Kind() {
	case KInt:
		return &ast.IntLit{Value: v.Int(), Start: start, Stop: stop}
	case KFloat:
		return &ast.FloatLit{Value: v.Float(), Start: start, Stop: stop}
	default:
		return &ast.StrLit{Parts: []ast.StrPart{{Text: v.Str()}}, Start: start, Stop: stop}
	}
}

// ---------------------------------------------------------------------------
// Running
// ---------------------------------------------------------------------------

// Eval compiles through the program cache and runs in one call — the shape a hot
// dialogue uses, where the same condition text recurs thousands of times.
func (in *Interp) Eval(ctx context.Context, src string, vars map[string]Value) (Value, error) {
	p, err := in.Compile("eval", src)
	if err != nil {
		return Nil(), err
	}
	return in.Run(ctx, p, vars)
}

// Run executes a compiled program against a fresh globals table seeded from vars. Two
// concurrent Runs of the same *Program never see each other's $vars (§10).
func (in *Interp) Run(ctx context.Context, p *Program, vars map[string]Value) (Value, error) {
	res, err := in.RunResult(ctx, p, vars)
	return res.Value, err
}

// RunResult additionally reports the mutated globals — how a set_var-style script hands
// values back — plus the steps taken and the wall time.
func (in *Interp) RunResult(ctx context.Context, p *Program, vars map[string]Value) (res Result, err error) {
	in.ensureState()
	in.started.Store(true)
	if p == nil || p.tree() == nil {
		return Result{Value: Nil()}, newError(ErrKindInternal, "mzs: nil program")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	globals := make(map[string]Value, len(in.globals)+len(vars))
	for k, v := range in.globals {
		globals[k] = v
	}
	for k, v := range vars {
		globals[globalName(k)] = v
	}

	// The Run's own context: cancelling it is how the tasks of §8.14 are stopped when
	// the program is over, whatever the host's context is doing.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	rs := newRunState(in, ctx, p.name, globals)
	rs.sh.cancel = cancel
	if in.opts.Profile {
		// The program's own statements are the root of the call tree (RFC 0019 §4).
		rs.sh.prof = &profNode{key: profKey{name: "(top level)", file: p.name, line: 1}, calls: 1}
		rs.pnode = rs.sh.prof
	}
	rs.startMemory(vars)
	start := time.Now()
	res = Result{Value: Nil(), Globals: globals}

	// The main program holds the Run's lock from here, and gives it up only where a task
	// may take it over (§8.14).
	rs.lock()

	// A7: a panic anywhere below — a bug in the evaluator or in a host function — is
	// converted here rather than reaching the embedder. Tasks are joined on this path
	// too: a Run never returns with a goroutine of its own still running, so the host
	// reads Result.Globals with nothing left to write to it (A5).
	defer func() {
		r := recover()
		rs.joinTasks()
		if err == nil && r == nil && rs.sh.failedFast {
			// A case failed under fail-fast in a task the program never awaited. The
			// tasks are joined, so the flag is final: the failure is in Result.Tests,
			// and the Run still says it stopped for it (§12.18).
			res.Value, err = Nil(), &testSignal{}
		}
		if err == nil && r == nil {
			// The live set is the Run's, so going over MaxMemory ends the Run in a task
			// as anywhere else (§14.2), awaited or not: a task nobody awaited would
			// otherwise keep the limit to itself.
			if terr := rs.unawaitedMemoryError(); terr != nil {
				res.Value, err = Nil(), terr
			}
		}
		rs.stopMemory()
		rs.unlock()
		res.Steps, res.Elapsed, res.Tests = rs.sh.steps, time.Since(start), rs.sh.tests
		if rs.sh.prof != nil {
			res.Profile = rs.sh.prof.report()
		}
		res.PeakMemory = rs.sh.memPeak
		if r != nil {
			res.Value = Nil()
			err = internalError(p.name, r, in.opts.StrictWarnings)
		}
	}()

	e := ev{rs: rs, cx: newCtx(rs), env: newEnv(nil, p.frameSize)}
	v, rerr := e.runProgram(p.tree(), p.src)
	res.Value = v
	if rerr != nil && rs.sh.failedFast {
		if _, ok := testSignalOf(rerr); !ok {
			// A case failed under fail-fast while this program had the lock given up —
			// in a host call that then failed on its own, say — so its error came after
			// the stop it would hide (§12.18). The flag is read with the lock held: it
			// was set before the program returned, not by a task draining after it.
			rerr = &testSignal{}
		}
	}
	if s, ok := testSignalOf(rerr); ok && s.skip {
		// `test.skip` outside every case: the file chose to stop, and that is a result,
		// not a failure (§12.18).
		rs.sh.tests = append(rs.sh.tests, fileSkipped(s))
		if !rs.opts.Test.Quiet {
			_, _ = io.WriteString(rs.opts.out(), "skip (rest of file)  ("+s.reason+")\n")
		}
		res.Value = Nil()
		return res, nil
	}
	if rerr != nil {
		res.Value = Nil()
		return res, e.at(rerr, p.tree().Start)
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Error conversion
// ---------------------------------------------------------------------------

// syntaxErrors turns the parser's diagnostics into *Error values of kind "syntax",
// preserving the errors.Join shape when recovery found several (§17).
func syntaxErrors(name string, err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		parts := joined.Unwrap()
		out := make([]error, 0, len(parts))
		for _, p := range parts {
			out = append(out, syntaxErrors(name, p))
		}
		if len(out) == 1 {
			return out[0]
		}
		if len(out) > 0 {
			return errors.Join(out...)
		}
	}
	var pe *parser.Error
	if errors.As(err, &pe) {
		file := pe.File
		if file == "" {
			file = name
		}
		return (&Error{Kind: ErrKindSyntax, Msg: pe.Msg, Fix: parserFix(pe.Fix)}).At(file, pe.Pos.Line, pe.Pos.Col)
	}
	var me *Error
	if errors.As(err, &me) {
		return me
	}
	return &Error{Kind: ErrKindSyntax, Msg: err.Error(), File: name, wrapped: err}
}

// parserFix carries a parser fix-it over into the public form.
func parserFix(f *parser.Fix) *Fix {
	if f == nil {
		return nil
	}
	out := &Fix{Title: f.Title, Edits: make([]Edit, 0, len(f.Edits))}
	for _, e := range f.Edits {
		out.Edits = append(out.Edits, Edit{Line: e.At.Line, Col: e.At.Col, Old: e.Old, New: e.New})
	}
	return out
}

// internalError converts a recovered panic. The Go stack is attached only under
// StrictWarnings, so a production embedding never leaks implementation detail into a
// message a bot might echo back to a user (§13.5).
func internalError(file string, r any, withStack bool) *Error {
	msg := fmt.Sprintf("internal error: %v", r)
	if withStack {
		msg += "\n" + string(debug.Stack())
	}
	e := &Error{Kind: ErrKindInternal, Msg: msg, File: file}
	if err, ok := r.(error); ok {
		e.wrapped = err
	}
	return e
}

// ---------------------------------------------------------------------------
// RFC 0019 §1: the warnings with a code
// ---------------------------------------------------------------------------

// noteLocal records a local an assignment just created, inside a function, as a
// candidate for `unused-variable`. A `_`-prefixed name is the spelling of "unused on
// purpose" and is never a candidate.
func (c *compiler) noteLocal(t *ast.Ident) {
	if c.fnDepth == 0 || strings.HasPrefix(t.Name, "_") {
		return
	}
	if c.scope.vars == nil {
		c.scope.vars = map[string]token.Pos{}
	}
	if _, seen := c.scope.vars[t.Name]; !seen {
		c.scope.vars[t.Name] = t.Start
	}
}

// warnUnusedVars is `unused-variable` for the scope about to close: a local written and
// never read is a value computed for nothing, or a name typed twice two ways. In source
// order, so the warnings of one compile are always the same list.
func (c *compiler) warnUnusedVars() {
	s := c.scope
	if len(s.vars) == 0 {
		return
	}
	names := make([]string, 0, len(s.vars))
	for name := range s.vars {
		if !s.used[name] {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := s.vars[names[i]], s.vars[names[j]]
		return a.Line < b.Line || a.Line == b.Line && a.Col < b.Col
	})
	for _, name := range names {
		c.warnAt(s.vars[name], "unused-variable", "'%s' is assigned and never used", name)
	}
}

// assignedNames are the plain names a statement assigns: one for `x = …`, every name
// of the pattern for a destructuring assignment, none for anything else.
func assignedNames(s ast.Stmt) []string {
	e, ok := s.(*ast.ExprStmt)
	if !ok {
		return nil
	}
	switch a := e.X.(type) {
	case *ast.AssignExpr:
		if id, ok := a.Target.(*ast.Ident); ok {
			return []string{id.Name}
		}
	case *ast.DestructureAssign:
		var out []string
		ast.Walk(a.Pattern, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				out = append(out, id.Name)
			}
			return true
		})
		return out
	}
	return nil
}

// exemptLocal takes name off the unused-variable candidates of the scope that declares
// it. Nothing is marked as read, so an unread parameter is still warned about.
func (c *compiler) exemptLocal(name string) {
	for s := c.scope; s != nil; s = s.parent {
		if s.names[name] {
			delete(s.vars, name)
			return
		}
	}
}

// constKey is a dict key written as a constant: a string without interpolation, an int
// or a bool. id tells kinds apart, so `1` and `"1"` are two keys, as they are at run time.
func constKey(k ast.Expr) (id, shown string, pos token.Pos, ok bool) {
	switch n := k.(type) {
	case *ast.StrLit:
		if !n.IsConst() {
			return "", "", pos, false
		}
		text := ""
		for _, p := range n.Parts {
			text += p.Text
		}
		return "s:" + text, quoteString(text), n.Start, true
	case *ast.IntLit:
		v := strconv.FormatInt(n.Value, 10)
		return "i:" + v, v, n.Start, true
	case *ast.UnaryExpr:
		// A sign on an int literal is still a constant key; folding runs after this.
		lit, ok := n.X.(*ast.IntLit)
		if !ok || (n.Op != token.MINUS && n.Op != token.PLUS) {
			return "", "", pos, false
		}
		val := lit.Value
		if n.Op == token.MINUS {
			val = -val
		}
		v := strconv.FormatInt(val, 10)
		return "i:" + v, v, n.OpPos, true
	case *ast.BoolLit:
		v := strconv.FormatBool(n.Value)
		return "b:" + v, v, n.Start, true
	}
	return "", "", pos, false
}

// leaves reports a statement after which nothing in its block runs: `return`, `break`,
// `next`, and a call of the built-in `raise` or `exit`. A local of that name, or a host
// function registered under it — which a call reaches before the built-in — is someone
// else's function and may well come back.
func (c *compiler) leaves(s ast.Stmt) bool {
	switch n := s.(type) {
	case *ast.ReturnStmt, *ast.BreakStmt, *ast.NextStmt:
		return true
	case *ast.ExprStmt:
		// Parentheses group statements and open no scope: `(raise(x))` leaves as surely as
		// `raise(x)` does, and so does a group any statement of which leaves.
		if g, ok := n.X.(*ast.GroupExpr); ok {
			for _, s := range g.Stmts {
				if c.leaves(s) {
					return true
				}
			}
			return false
		}
		if call, ok := n.X.(*ast.CallExpr); ok {
			if id, ok := call.Fn.(*ast.Ident); ok && id.Ref == ast.RefFunc && (id.Name == "raise" || id.Name == "exit") {
				_, host := c.in.hostFunc(id.Name)
				return !host
			}
		}
	}
	return false
}

// warnSelfCompare is `self-compare`: `x == x` is true for every value but NaN and `x !=
// x` false for every value but NaN, so either is a typo or a NaN test, and the NaN test
// has a name (RFC 0016).
func (c *compiler) warnSelfCompare(n *ast.BinaryExpr) {
	if n.Op != token.EQ && n.Op != token.NEQ {
		return
	}
	l, lok := n.L.(*ast.Ident)
	r, rok := n.R.(*ast.Ident)
	if !lok || !rok || l.Name != r.Name {
		return
	}
	c.warnAt(n.OpPos, "self-compare", "'%s %s %s' compares a value with itself; to test for NaN write %s.is_nan",
		l.Name, token.Kind(n.Op).String(), l.Name, l.Name)
}

// warnEmptyTry is `empty-else` and `empty-ensure`. A braced `try { … } else { }` reads
// as "ignore the error" and answers an empty dict; `else nil` says the first on purpose.
// The expression form is left alone: `try json.parse(s) else {}` is a default value.
func (c *compiler) warnEmptyTry(n *ast.TryExpr) {
	if _, braced := n.X.(*ast.BlockStmt); braced && n.Var == "" {
		if d, ok := n.Fallback.(*ast.DictLit); ok && len(d.Keys) == 0 {
			c.warnAt(d.Lbrack, "empty-else", "this 'else { }' discards every error and answers {}; write 'else nil' to discard on purpose")
		}
	}
	if n.Ensure != nil && len(n.Ensure.Stmts) == 0 {
		c.warnAt(n.Ensure.Start, "empty-ensure", "this 'ensure' block is empty and does nothing")
	}
}

// keepWarnings orders a compile's warnings by position and drops the ones the program or
// the host allowed (§17). A `# mzs:allow code[, code]` comment allows its codes on its
// own line when it trails code, and on the next line when it stands alone — the two
// places a reader looks for it. Options.AllowWarnings allows a code everywhere.
func (in *Interp) keepWarnings(name, src string, ws []Warning) []Warning {
	if len(ws) == 0 {
		return ws
	}
	sort.SliceStable(ws, func(i, j int) bool {
		return ws[i].Line < ws[j].Line || ws[i].Line == ws[j].Line && ws[i].Col < ws[j].Col
	})
	allowed := map[int][]string{}
	if strings.Contains(src, allowMarker) {
		_, comments, _, _ := lexer.Scan(name, src)
		for _, cm := range comments {
			codes := allowCodes(cm.Text)
			if len(codes) == 0 {
				continue
			}
			line := cm.Pos.Line
			if cm.OwnLine {
				line++
			}
			allowed[line] = append(allowed[line], codes...)
		}
	}
	out := ws[:0]
	for _, w := range ws {
		if slices.Contains(in.opts.AllowWarnings, w.Code) || slices.Contains(allowed[w.Line], w.Code) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// allowMarker opens a suppression comment: `# mzs:allow unused-variable`.
const allowMarker = "mzs:allow"

// allowCodes reads the codes of a suppression comment, separated by commas or blanks;
// any other comment has none.
func allowCodes(text string) []string {
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "#"))
	rest, ok := strings.CutPrefix(t, allowMarker)
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return nil
	}
	return strings.FieldsFunc(rest, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
