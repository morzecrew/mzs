// Package parser implements the grammar of SPEC §4 with the precedence of §5.1, the
// `match` forms of §5.2–§5.5, the static restrictions of §4.5 and the ambiguity
// diagnostics of §5.6. It is a precedence-climbing parser over the lexer's token stream,
// recovers at statement boundaries, and reports at most MaxErrors syntax errors per
// compile, joined with errors.Join (§17).
//
// One counter carries the whole of the `{` question. `[` is **always** an array (D3), and
// a `{` is read by position (D2): the body after a header, the trailing closure after a
// call, and in operand position a dict or a closure by the §3.12 lookahead. The single
// restriction of §3.11 is that inside the header of `if`, `while`, `for` or `match` a `{`
// at bracket depth zero ends the header and opens the body, which is what header counts.
// Descending into `(`, `[`, an argument list, an interpolation or a body re-opens
// ordinary expression position, which is what push/pop do. Nothing needs backtracking:
// decision, no `blockPos`, no `=>` mode, and no block concept at all — a trailing closure
// is appended to the call's Args (§4.2).
//
// Array versus dict is the bounded lookahead of §3.12: five rules, decided before any
// node is built, so no parse action is ever undone. Closure parameters are decided the
// same way (§4.1): after `{`, a `(` is a parameter list only when the token after the
// matching `)` is `->`.
//
// The §5.6 fix-its are first-class here, not an afterthought. Each one is recognised at
// the exact point where the offending shape becomes visible, reported once at the column
// the message names, and followed by a recovery that keeps the rest of the statement
// parseable, so a paste of Ruby yields one precise diagnostic instead of a cascade. Four
// of the rows are lexical (`=~`, `=!`, `&.`, `{ |x| … }`) and arrive from the lexer.
package parser

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"mzs/internal/ast"
	"mzs/internal/lexer"
	"mzs/internal/token"
)

// MaxErrors bounds how many syntax errors one Parse reports (§17).
const MaxErrors = 10

// maxDepth bounds recursive descent so that `((((((…` from a fuzz corpus is a
// diagnostic rather than a stack overflow (A7).
const maxDepth = 400

// Error is one syntax diagnostic. Msg is the bare message ("unexpected '!' after '=';
// did you mean '!='?"); the caller renders it as `<file>:<line>:<col>: syntax: <msg>`.
type Error struct {
	File string
	Msg  string
	Pos  token.Pos
	// Fix is the mechanical correction the message names, when there is exactly one
	// (§17): `def` → `fn`, `...` → `..<`. Nil when the message describes a change that
	// needs a person (`use braces: if c { … }`).
	Fix *Fix
}

func (e *Error) Error() string { return e.Msg }

// Fix is a fix-it as edits to the source. Every edit replaces text on one line, and
// Old is that text exactly as the parser read it, so a fix applied to a copy that has
// changed since can be recognised as stale instead of corrupting it.
type Fix struct {
	Title string
	Edits []Edit
}

// Edit replaces Old, which starts at At, with New. An empty Old inserts.
type Edit struct {
	At       token.Pos
	Old, New string
}

// replaceFix is the common case: the text at pos swapped for another.
func replaceFix(pos token.Pos, old, to string) *Fix {
	return &Fix{
		Title: "Replace with '" + to + "'",
		Edits: []Edit{{At: pos, Old: old, New: to}},
	}
}

// errAbort unwinds the recursive descent once the error budget is spent. It never
// escapes ParseTokens.
var errAbort = errors.New("mzs/parser: too many errors")

type parser struct {
	file  string
	toks  []token.Token
	pos   int
	errs  []*Error
	depth int

	// elseAt is one more than the index of the token just after an `if` that ended
	// without an `else`: where an `else` could have gone (0 when there is none). A Ruby
	// `elsif` there is fixed by writing `else if`; anywhere else that edit would not
	// parse.
	elseAt int

	// header counts the control-flow headers we are inside at bracket depth zero
	// (§3.11). While it is non-zero a `{` closes the header instead of opening a
	// closure.
	header int

	// openEnd says the expression being read is the whole of a one-argument index, at
	// its own bracket depth, where a range may leave out its upper bound because the
	// `]` ends it (RFC 0006). Every other bracket resets it.
	openEnd bool

	// openRange is the open range read under openEnd in the current index, which must
	// turn out to be the whole index; `xs[0 ?? 1..]` reads one inside an operand.
	openRange *ast.RangeExpr

	// arm counts the `match` arm patterns we are inside at bracket depth zero (§5.3).
	// While it is non-zero a `->` closes the pattern, so `(1) -> { … }` is an arm and
	// not the arrow function of §4.1 — the same kind of rule as header's, over the
	// other token that can end a construct.
	arm int

	// stmt is the index of the first token of the statement being parsed, which
	// restStartsLine scans from to learn its bracket depth.
	stmt int

	// patNext says that the operand about to be read stands in pattern position — the
	// left of `=`, a `match` arm, a `for` variable, or an element of a pattern already
	// being read — so a `{ … }` that is the whole element is a dict pattern (RFC 0002).
	// parsePrimary takes it and clears it, which is what keeps it from reaching any
	// operand but the first: `{a} + x` reads `{a}` as the pattern and nothing after it.
	patNext bool
}

// state is what push saves: both counters answer "what does this token close", and
// both are off inside a bracket, an argument list, an interpolation or a body.
type state struct {
	header, arm int
	openEnd     bool
}

// push saves the positional counters and re-opens ordinary expression position; every
// descent into a bracket, an argument list, an interpolation or a body does it.
func (p *parser) push() state {
	saved := state{header: p.header, arm: p.arm, openEnd: p.openEnd}
	p.header, p.arm, p.openEnd = 0, 0, false
	return saved
}

func (p *parser) pop(saved state) {
	p.header, p.arm, p.openEnd = saved.header, saved.arm, saved.openEnd
}

// Parse lexes and parses src into a program. name is the file name used in
// diagnostics. On failure it returns a nil program and an error that is either a
// *Error or an errors.Join of several *Error values.
func Parse(name, src string) (*ast.Program, error) {
	toks, lerrs := lexer.Lex(name, src)
	if len(lerrs) > 0 {
		// A broken token stream makes every downstream message noise, so the lexical
		// diagnostics — four of the §5.6 rows among them — are reported alone.
		errs := make([]*Error, 0, MaxErrors)
		for i, e := range lerrs {
			if i >= MaxErrors {
				break
			}
			errs = append(errs, &Error{File: name, Msg: e.Msg, Pos: caretOf(e)})
		}
		return nil, joinErrors(errs)
	}
	return ParseTokens(name, toks)
}

// ParseTokens parses an already-lexed stream. The CLI's --tokens path and the golden
// tests share the lexer output this way instead of lexing twice.
func ParseTokens(name string, toks []token.Token) (prog *ast.Program, err error) {
	if len(toks) == 0 || toks[len(toks)-1].Kind != token.EOF {
		toks = append(append(make([]token.Token, 0, len(toks)+1), toks...), token.Token{Kind: token.EOF})
	}
	p := &parser{file: name, toks: toks}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if r != errAbort {
			p.errs = append(p.errs, &Error{
				File: name,
				Msg:  fmt.Sprintf("internal parser error: %v", r),
				Pos:  p.cur().Pos,
			})
		}
		if len(p.errs) == 0 {
			p.errs = append(p.errs, &Error{File: name, Msg: "unparsable input", Pos: p.cur().Pos})
		}
		prog, err = nil, joinErrors(p.errs)
	}()

	prog = p.parseProgram()
	if len(p.errs) > 0 {
		return nil, joinErrors(p.errs)
	}
	return prog, nil
}

func joinErrors(errs []*Error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	list := make([]error, len(errs))
	for i, e := range errs {
		list[i] = e
	}
	return errors.Join(list...)
}

// diagBangAfterAssign is the `=!` fix-it, read out of the lexer's poison table rather
// than spelled twice.
var diagBangAfterAssign = poisonDiag("=!")

func poisonDiag(text string) string {
	for _, o := range token.Poison {
		if o.Text == text {
			return o.Diag
		}
	}
	return ""
}

// caretOf places a lexical diagnostic. The lexer reports a poison lexeme at its first
// rune; for `=!` SPEC §16.3 pins the message at `one.mzs:3:6`, the column of the `!`,
// which is also the character the message names. Every other lexical position is used
// exactly as the lexer produced it.
func caretOf(e *lexer.Error) token.Pos {
	if e.Msg == diagBangAfterAssign && diagBangAfterAssign != "" {
		p := e.Pos
		p.Offset++
		p.Col++
		return p
	}
	return e.Pos
}

// ---------------------------------------------------------------------------
// Token cursor
// ---------------------------------------------------------------------------

func (p *parser) cur() token.Token { return p.toks[p.pos] }

func (p *parser) kind() token.Kind { return p.toks[p.pos].Kind }

func (p *parser) peek(n int) token.Token {
	if i := p.pos + n; i < len(p.toks) {
		return p.toks[i]
	}
	return p.toks[len(p.toks)-1]
}

func (p *parser) peekKind(n int) token.Kind { return p.peek(n).Kind }

// kindAt is the kind of the token at an absolute index, for the bounded lookaheads that
// scan from an index of their own. Past the end it is EOF, so a scan that runs off the
// stream declines instead of panicking.
func (p *parser) kindAt(i int) token.Kind {
	if i < 0 || i >= len(p.toks) {
		return token.EOF
	}
	return p.toks[i].Kind
}

// advance consumes the current token and returns it. It never moves past the EOF
// sentinel, so every caller can read p.cur() unconditionally.
func (p *parser) advance() token.Token {
	t := p.toks[p.pos]
	if p.pos < len(p.toks)-1 {
		p.pos++
	}
	return t
}

func (p *parser) accept(k token.Kind) bool {
	if p.kind() == k {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expect(k token.Kind, ctx string) token.Token {
	if p.kind() == k {
		return p.advance()
	}
	p.errorAt(p.cur().Pos, "expected '%s' in %s, found %s", k.String(), ctx, describe(p.cur()))
	return p.cur()
}

func (p *parser) skipNewlines() {
	for p.kind() == token.NEWLINE {
		p.advance()
	}
}

func (p *parser) skipSeps() {
	for p.kind() == token.NEWLINE || p.kind() == token.SEMI {
		p.advance()
	}
}

func (p *parser) errorAt(pos token.Pos, format string, a ...any) {
	p.errorFixAt(pos, nil, format, a...)
}

// errorFixAt is errorAt for a diagnostic that carries its fix-it as edits.
func (p *parser) errorFixAt(pos token.Pos, fix *Fix, format string, a ...any) {
	if n := len(p.errs); n > 0 && p.errs[n-1].Pos == pos {
		return // one diagnostic per position; the rest is cascade
	}
	p.errs = append(p.errs, &Error{File: p.file, Msg: fmt.Sprintf(format, a...), Pos: pos, Fix: fix})
	if len(p.errs) >= MaxErrors {
		panic(errAbort)
	}
}

// describe names a token the way a message should: quoted source text, or a category
// for the value-carrying kinds.
func describe(t token.Token) string {
	switch t.Kind {
	case token.EOF:
		return "end of input"
	case token.NEWLINE:
		return "end of line"
	case token.IDENT, token.GVAR:
		return "'" + t.Value + "'"
	case token.INT, token.FLOAT:
		return t.Value
	case token.STR_BEGIN, token.STR_TEXT, token.STR_END, token.INTERP_BEGIN, token.INTERP_END:
		return "a string"
	case token.REGEX:
		return "a regex"
	}
	return "'" + t.Kind.String() + "'"
}

func contains(ks []token.Kind, k token.Kind) bool {
	for _, x := range ks {
		if x == k {
			return true
		}
	}
	return false
}

// adjacent reports whether b starts exactly where a ends, which is how the parser tells
// the two-rune spellings of §5.6 (`=>`, `::`, `...`) from two separate operators.
func adjacent(a, b token.Token) bool { return a.End.Offset == b.Pos.Offset }

// startsExpr reports whether a token of kind k can begin an expression. It decides
// whether `return` carries a value, whether a `?` opens a ternary, and whether a Ruby
// word is being used as a keyword.
func startsExpr(k token.Kind) bool {
	switch k {
	case token.INT, token.FLOAT, token.STR_BEGIN, token.REGEX, token.IDENT, token.GVAR,
		token.LPAREN, token.LBRACKET, token.LBRACE,
		token.BANG, token.MINUS, token.PLUS,
		token.KW_TRUE, token.KW_FALSE, token.KW_NIL,
		token.KW_FN, token.KW_IF, token.KW_WHILE, token.KW_FOR, token.KW_MATCH, token.KW_TRY:
		return true
	}
	return false
}

// skipBalanced returns the index just past the close token that matches the open token
// at index i. It is the bounded lookahead of §3.12 rule 4 and §4.1; it inspects tokens
// only and never builds or undoes a node.
func (p *parser) skipBalanced(i int, open, close token.Kind) int {
	depth := 0
	for ; i < len(p.toks); i++ {
		switch p.toks[i].Kind {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		case token.EOF:
			return i
		}
	}
	return len(p.toks) - 1
}

// skipString returns the index just past the STR_END that closes the string literal
// beginning at index i. Strings nest through interpolation, so the depth counter is not
// optional.
func (p *parser) skipString(i int) int {
	return p.skipBalanced(i, token.STR_BEGIN, token.STR_END)
}

// ---------------------------------------------------------------------------
// Program and statements
// ---------------------------------------------------------------------------

func (p *parser) parseProgram() *ast.Program {
	start := p.cur().Pos
	stmts := p.parseStmtList()
	return &ast.Program{File: p.file, Stmts: stmts, Start: start, Stop: p.cur().End}
}

// parseStmtList reads `StmtList` up to EOF or any of stops, which it does not consume.
func (p *parser) parseStmtList(stops ...token.Kind) []ast.Stmt {
	var out []ast.Stmt
	outer := p.stmt
	defer func() { p.stmt = outer }()
	for {
		p.skipSeps()
		if p.kind() == token.EOF || contains(stops, p.kind()) {
			return out
		}
		before := p.pos
		p.stmt = before
		s := p.parseStmt()
		if s != nil {
			out = append(out, s)
		}
		if p.pos == before {
			// Defensive: every statement consumes at least one token, but a malformed
			// stream must not spin here.
			p.advance()
		}
		switch p.kind() {
		case token.SEMI, token.NEWLINE, token.EOF:
		default:
			if contains(stops, p.kind()) || p.restStartsLine() {
				continue
			}
			// A Ruby word left dangling after a statement (`a and b`, `a rescue b`) is
			// one of the §5.6 rows, and its fix-it is more useful than "unexpected".
			if msg, ok := p.rubyWordHere(); ok {
				var fix *Fix
				if endsInValue(s) {
					fix = p.rubyFixHere(true)
				}
				p.errorFixAt(p.cur().Pos, fix, "%s", msg)
			} else {
				p.errorAt(p.cur().Pos, "unexpected %s after statement", describe(p.cur()))
			}
			p.sync(stops)
		}
	}
}

// sync drops tokens until a statement boundary, so one bad line costs one diagnostic.
func (p *parser) sync(stops []token.Kind) {
	for {
		switch k := p.kind(); {
		case k == token.EOF, k == token.SEMI, k == token.NEWLINE, contains(stops, k):
			return
		}
		p.advance()
	}
}

func (p *parser) parseStmt() ast.Stmt {
	s := p.parseBareStmt()
	// §4.4: only `if` and `while` are modifiers, they apply left to right, and each
	// wraps everything to its left.
	for {
		switch p.kind() {
		case token.KW_IF:
			kw := p.advance().Pos
			cond := p.parseExpr()
			s = &ast.IfExpr{Cond: cond, Then: blockOf(s), Kw: kw, Stop: cond.End()}
		case token.KW_WHILE:
			kw := p.advance().Pos
			if p.kind() == token.LABEL {
				// A modifier has no body of its own for a `break@x` to name.
				t := p.advance()
				p.errorAt(t.Pos, "a label names a loop with a body: write 'while@%s cond { … }'", t.Value)
			}
			cond := p.parseExpr()
			s = &ast.WhileExpr{Cond: cond, Body: blockOf(s), Kw: kw, Stop: cond.End()}
		default:
			return s
		}
	}
}

func (p *parser) parseBareStmt() ast.Stmt {
	switch p.kind() {
	case token.KW_INCLUDE:
		return p.parseInclude()
	case token.KW_EXPORT:
		return p.parseExport()
	case token.IDENT:
		if p.constAhead() {
			return p.parseConst()
		}
		if s := p.parseAsyncFn(); s != nil {
			return s
		}
		if p.recordAhead() {
			return p.parseRecord()
		}
		if p.enumAhead() {
			return p.parseEnum()
		}
		if p.destructureAhead() {
			return &ast.ExprStmt{X: p.parseDestructure()}
		}
	case token.STAR:
		// `*init, last = xs` (RFC 0001). A rest element alone has no neighbour to be the
		// rest *of*, and the plain assignment already says it: name the fix.
		if p.destructureAhead() {
			return &ast.ExprStmt{X: p.parseDestructure()}
		}
		if p.peekKind(1) == token.IDENT && token.IsAssignOp(p.peekKind(2)) {
			name := p.peek(1)
			p.errorAt(p.cur().Pos, "a rest element needs a neighbour; write %s = xs.array", name.Value)
			p.advance() // the '*': the assignment after it is the one the fix-it names
		}
	case token.GVAR, token.LBRACKET, token.LBRACE:
		// `[a, b] = xs` needs no lookahead — parseAssign sees the pattern where the
		// target would be — but `[a, b], c = xs` does, because its comma is the one at
		// depth zero.
		if p.destructureAhead() {
			return &ast.ExprStmt{X: p.parseDestructure()}
		}
	case token.KW_FN:
		if p.peekKind(1) == token.IDENT {
			// A named `fn` is a declaration statement so the evaluator can hoist it
			// (§8.2) without digging through ExprStmts. The anonymous form is a value
			// and falls through to the expression statement below.
			return p.parseFn()
		}
	case token.KW_RETURN:
		t := p.advance()
		st := &ast.ReturnStmt{Kw: t.Pos, Stop: t.End}
		if p.stmtValueFollows() {
			st.X = p.parseExpr()
			st.Stop = st.X.End()
		}
		return st
	case token.KW_BREAK:
		t := p.advance()
		st := &ast.BreakStmt{Kw: t.Pos, Stop: t.End}
		if p.kind() == token.LABEL {
			l := p.advance()
			st.Label, st.LabelPos, st.Stop = l.Value, l.Pos, l.End
		}
		if p.stmtValueFollows() {
			st.X = p.parseExpr()
			st.Stop = st.X.End()
		}
		return st
	case token.KW_NEXT:
		t := p.advance()
		st := &ast.NextStmt{Kw: t.Pos, Stop: t.End}
		if p.kind() == token.LABEL {
			l := p.advance()
			st.Label, st.LabelPos, st.Stop = l.Value, l.Pos, l.End
		}
		if p.stmtValueFollows() {
			st.X = p.parseExpr()
			st.Stop = st.X.End()
		}
		return st
	}
	return &ast.ExprStmt{X: p.parseExpr()}
}

// parseAsyncFn reads `async fn name(…) { … }` (§8.14) and returns nil when the current
// identifier is not that shape, so the caller carries on with an ordinary expression.
//
// `async` is positional, not a keyword (§3.5): it means something only immediately
// before `fn`, exactly as `from` does only inside an `include`. It costs the keyword table
// no entry, so a variable may still be called `async`.
func (p *parser) parseAsyncFn() ast.Stmt {
	if p.cur().Value != "async" || p.peekKind(1) != token.KW_FN {
		return nil
	}
	kw := p.advance().Pos
	fd := p.parseFn()
	fd.Async, fd.Kw = true, kw
	if fd.Name == "" {
		// An anonymous `async fn` is a value, not a declaration: there is no name to
		// hoist and none to bind, so it reaches the statement list as an expression and
		// §17 warns about the value nobody receives.
		return &ast.ExprStmt{X: fd}
	}
	return fd
}

// constAhead reports whether the statement starting here is a `const` declaration
// (RFC 0004): `const name =`, `const name,` or `const {…} =`. Like `record`, `const` is
// positional rather than a keyword (§3.5). None of these shapes is a program today, since
// two names in a row are not an expression and a call with a trailing closure cannot be
// assigned to, so a variable may still be called `const`. `const [i] = [7]` is not one
// either: it writes an index of a variable named `const`, and keeps doing so. `const x :=`
// and `const $x =` are taken here only to say the fix.
func (p *parser) constAhead() bool {
	if p.kind() != token.IDENT || p.cur().Value != "const" {
		return false
	}
	switch p.peekKind(1) {
	case token.IDENT:
		switch p.peekKind(2) {
		case token.ASSIGN, token.DECLARE, token.COMMA:
			return true
		}
	case token.LBRACE:
		return p.kindAt(p.closeOf(p.pos+1)) == token.ASSIGN
	case token.GVAR:
		// `const $x = 1` is no program either; taking it here names the reason.
		return p.peekKind(2) == token.ASSIGN
	}
	return false
}

// parseConst reads a `const` declaration. The binding part is read exactly as an
// assignment or a destructuring is, then held to what a const may bind: names, and only
// with `=`. The inner node is turned into a `:=`, which is what creating the binding in
// the current scope means (§8.2).
func (p *parser) parseConst() ast.Stmt {
	kw := p.advance().Pos
	var x ast.Expr
	if p.kind() == token.IDENT && p.peekKind(1) == token.COMMA {
		x = p.parseDestructure()
	} else {
		x = p.parseAssign()
	}
	st := &ast.ConstDecl{Kw: kw, X: x}
	var op *token.Kind
	var opPos token.Pos
	switch n := x.(type) {
	case *ast.AssignExpr:
		op, opPos = &n.Op, n.OpPos
		p.constNames(st, n.Target, false)
	case *ast.DestructureAssign:
		op, opPos = &n.Op, n.OpPos
		p.constNames(st, n.Pattern, true)
	default:
		p.errorAt(kw, "'const' expects a name, a list of names or a dict pattern, then '='")
		return st
	}
	if *op != token.ASSIGN {
		p.errorAt(opPos, "a const is bound with '=', not '%s': write `const name = value`", op.String())
	}
	*op = token.DECLARE
	return st
}

// constNames collects what a const binds into st.Names and refuses any target that is
// not a name: a const is a binding, and `$x`, `d["k"]` and `m.f` are not bindings this
// statement creates. list is set for the comma list itself, the one array pattern a const
// has: a nested `[…]` is refused, as a leading one would be read as an index (RFC 0004).
func (p *parser) constNames(st *ast.ConstDecl, t ast.Expr, list bool) {
	switch n := t.(type) {
	case *ast.Ident:
		st.Names = append(st.Names, n)
	case *ast.Splat:
		p.constNames(st, n.X, false)
	case *ast.ArrayPattern:
		if !list {
			p.errorAt(n.Pos(), "a const does not take an array pattern; bind positions with the comma form: `const a, b = pair`")
			return
		}
		for _, el := range n.Elems {
			p.constNames(st, el, false)
		}
	case *ast.DictPattern:
		for _, en := range n.Entries {
			p.constNames(st, en.Value, false)
		}
		if n.Rest != nil {
			st.Names = append(st.Names, n.Rest)
		}
	default:
		if t != nil {
			p.errorAt(t.Pos(), "a const binds names only; a host global, an index or a field is not one")
		}
	}
}

// recordAhead reports whether the statement starting here is `record Name(`, which is the
// declaration of §7.8 and cannot be anything else: two identifiers in a row are not an
// expression in any reading of §4.
//
// That is why `record` is positional rather than a keyword (§3.5), the same rule `from`
// and `async` follow. The keyword table costs a name the whole language over, and this
// construct does not need one: it is recognisable from three tokens, it never hangs on a
// line of its own, and a variable may still be called `record`.
func (p *parser) recordAhead() bool {
	return p.kind() == token.IDENT && p.cur().Value == "record" &&
		p.peekKind(1) == token.IDENT && p.peekKind(2) == token.LPAREN
}

// parseRecord reads `record Name(field, field = default)`. The field list is an ordinary
// parameter list (D14), so a default is an expression and the whole of §8.7 applies at the
// call — with one thing taken away: a `*rest` field would collect positions instead of
// naming one, and a record is exactly the fields it names.
func (p *parser) parseRecord() *ast.RecordDecl {
	kw := p.advance().Pos
	name := p.advance()
	d := &ast.RecordDecl{Name: name.Value, Kw: kw, NamePos: name.Pos, Stop: name.End}
	d.Fields = p.parseParams()
	d.Stop = p.toks[max(p.pos-1, 0)].End
	p.checkFields(d)
	return d
}

// checkFields refuses what a record's field list may not say: a `*rest` field, and one
// name twice. A variant of an `enum` is held to the same rules, being a record.
func (p *parser) checkFields(d *ast.RecordDecl) {
	for i, f := range d.Fields {
		if f.Rest {
			p.errorAt(f.NamePos,
				"a record has no rest field: '%s' would collect the remaining positions rather than name one", f.Name)
		}
		for _, prev := range d.Fields[:i] {
			if prev.Name == f.Name {
				p.errorAt(f.NamePos, "record %s names the field '%s' twice", d.Name, f.Name)
			}
		}
	}
}

// enumAhead reports whether the statement starting here is `enum Name {` (RFC 0005).
// Like `record`, `enum` is positional rather than a keyword (§3.5): two identifiers in a
// row are not an expression, so a variable may still be called `enum`.
func (p *parser) enumAhead() bool {
	return p.kind() == token.IDENT && p.cur().Value == "enum" &&
		p.peekKind(1) == token.IDENT && p.peekKind(2) == token.LBRACE
}

// parseEnum reads `enum Name { A(fields), B, … }`. Each variant is read as the record
// it is: `A(fields)` is the field list of `record A(fields)`, and a bare `B` is a record
// with no fields, so `B()` builds it. Variants are separated by commas or line breaks.
func (p *parser) parseEnum() *ast.EnumDecl {
	kw := p.advance().Pos
	name := p.advance()
	d := &ast.EnumDecl{Name: name.Value, Kw: kw, NamePos: name.Pos, Stop: name.End}
	p.expect(token.LBRACE, "enum")
	for {
		p.skipSeps()
		if p.kind() == token.RBRACE || p.kind() == token.EOF {
			break
		}
		t := p.cur()
		if t.Kind != token.IDENT {
			p.errorAt(t.Pos, "expected a variant name in enum %s, found %s", d.Name, describe(t))
			for p.kind() != token.RBRACE && p.kind() != token.EOF {
				p.advance()
			}
			break
		}
		p.advance()
		v := &ast.RecordDecl{Name: t.Value, Kw: t.Pos, NamePos: t.Pos, Stop: t.End, Enum: d}
		if p.kind() == token.LPAREN {
			v.Fields = p.parseParams()
			v.Stop = p.toks[max(p.pos-1, 0)].End
		}
		p.checkFields(v)
		switch {
		case v.Name == d.Name:
			p.errorAt(v.NamePos, "enum %s cannot have a variant of its own name", d.Name)
		default:
			for _, prev := range d.Variants {
				if prev.Name == v.Name {
					p.errorAt(v.NamePos, "enum %s names the variant '%s' twice", d.Name, v.Name)
					break
				}
			}
		}
		d.Variants = append(d.Variants, v)
		if p.accept(token.COMMA) {
			continue
		}
		switch p.kind() {
		case token.NEWLINE, token.SEMI, token.RBRACE, token.EOF:
			continue
		}
		p.errorAt(p.cur().Pos, "expected ',' or a new line after variant %s, found %s", v.Name, describe(p.cur()))
		for p.kind() != token.RBRACE && p.kind() != token.EOF && p.kind() != token.NEWLINE {
			p.advance()
		}
	}
	if len(d.Variants) == 0 {
		p.errorAt(d.NamePos, "enum %s has no variants", d.Name)
	}
	d.Stop = p.cur().End
	p.expect(token.RBRACE, "enum")
	return d
}

// parseInclude reads `include name` or `include name from "path"` (§12.8). The path is a
// plain string literal: it is resolved by the host's loader before anything runs, so it
// cannot be computed and cannot interpolate.
func (p *parser) parseInclude() ast.Stmt {
	kw := p.advance()
	st := &ast.IncludeDecl{Kw: kw.Pos, Stop: kw.End}

	if p.kind() != token.IDENT {
		p.errorAt(p.cur().Pos, "'include' expects a name: `include json` or `include lib from \"./lib.mzs\"`")
		return st
	}
	name := p.advance()
	st.Name, st.NamePos, st.Stop = name.Value, name.Pos, name.End

	// `from` is positional, not a keyword (§3.5): only right here does the identifier
	// mean anything, so a variable called `from` keeps working everywhere else.
	if p.kind() != token.IDENT || p.cur().Value != "from" {
		return st
	}
	p.advance()
	if p.kind() != token.STR_BEGIN {
		p.errorAt(p.cur().Pos, "'include %s from' expects a string path, found %s", st.Name, describe(p.cur()))
		return st
	}
	pos := p.cur().Pos
	lit, ok := p.parsePrimary().(*ast.StrLit)
	if !ok {
		return st
	}
	if !lit.IsConst() {
		p.errorAt(pos, "an include path cannot interpolate: the module is resolved before anything runs")
		return st
	}
	st.Path, st.PathPos, st.HasPath, st.Stop = lit.ConstText(), pos, true, lit.End()
	return st
}

// parseExport reads the three forms of §12.8: `export fn f(…) { … }`, `export x = …` and
// `export name`. The first two wrap a declaration that runs exactly as it would without
// the keyword; the third names a binding that already exists.
func (p *parser) parseExport() ast.Stmt {
	kw := p.advance()
	st := &ast.ExportDecl{Kw: kw.Pos, Stop: kw.End}

	switch {
	case p.kind() == token.KW_FN,
		p.kind() == token.IDENT && p.cur().Value == "async" && p.peekKind(1) == token.KW_FN:
		// `export async fn f(…)` exports the async function like any other (§8.14):
		// the importer calls it and gets a task, which is the whole difference.
		inner := p.parseBareStmt()
		fd, ok := inner.(*ast.FnDecl)
		if !ok || fd.Name == "" {
			// An anonymous `fn` has no name for the module table (§12.8), and the
			// declaration form is not the only way to export one.
			p.errorAt(kw.Pos, "'export' needs a name: write `export fn f(…) { … }` or `export f = fn(…) { … }`")
			return st
		}
		st.Names, st.NamePos, st.Decl, st.Stop = []string{fd.Name}, []token.Pos{fd.NamePos}, fd, fd.End()
		return st

	case p.recordAhead():
		// A record is a shape a module hands out (§7.8, §12.8): the importer calls the
		// constructor and matches on it exactly as the module does.
		rd := p.parseRecord()
		st.Names, st.NamePos, st.Decl, st.Stop = []string{rd.Name}, []token.Pos{rd.NamePos}, rd, rd.End()
		return st

	case p.enumAhead():
		// An exported enum exports its name and every variant's constructor (RFC 0005):
		// the variants are what an importer builds and matches on.
		ed := p.parseEnum()
		st.Names, st.NamePos = []string{ed.Name}, []token.Pos{ed.NamePos}
		for _, v := range ed.Variants {
			st.Names, st.NamePos = append(st.Names, v.Name), append(st.NamePos, v.NamePos)
		}
		st.Decl, st.Stop = ed, ed.End()
		return st

	case p.constAhead():
		// `export const rate = 0.2` exports every name the const binds (RFC 0004).
		inner := p.parseConst()
		st.Decl, st.Stop = inner, inner.End()
		if cd, ok := inner.(*ast.ConstDecl); ok {
			for _, id := range cd.Names {
				st.Names = append(st.Names, id.Name)
				st.NamePos = append(st.NamePos, id.Start)
			}
		}
		return st

	case p.kind() == token.IDENT:
		name := p.cur()
		// `export x = 1` exports the binding the assignment creates; a bare
		// `export x` exports one that already exists.
		if p.peekKind(1) != token.ASSIGN && p.peekKind(1) != token.DECLARE {
			p.advance()
			st.Names, st.NamePos, st.Stop = []string{name.Value}, []token.Pos{name.Pos}, name.End
			return st
		}
		inner := p.parseBareStmt()
		st.Names, st.NamePos, st.Decl, st.Stop = []string{name.Value}, []token.Pos{name.Pos}, inner, inner.End()
		return st
	}

	p.errorAt(p.cur().Pos, "'export' expects `fn`, `record`, `const`, an assignment or a name, found %s", describe(p.cur()))
	return st
}

// stmtValueFollows reports whether `return`/`break`/`next` carries a value, as opposed
// to being followed by a terminator or by one of its own statement modifiers.
func (p *parser) stmtValueFollows() bool {
	switch p.kind() {
	case token.KW_IF, token.KW_WHILE:
		return false // a modifier, not a value (§4.4)
	}
	return startsExpr(p.kind())
}

func blockOf(s ast.Stmt) *ast.BlockStmt {
	return &ast.BlockStmt{Stmts: []ast.Stmt{s}, Start: s.Pos(), Stop: s.End()}
}

func exprBlock(e ast.Expr) *ast.BlockStmt {
	return &ast.BlockStmt{Stmts: []ast.Stmt{&ast.ExprStmt{X: e}}, Start: e.Pos(), Stop: e.End()}
}

// ---------------------------------------------------------------------------
// Expressions, loosest to tightest (§5.1)
// ---------------------------------------------------------------------------

func (p *parser) parseExpr() ast.Expr { return p.parseAssign() }

// parseAssign is level 14, right associative.
func (p *parser) parseAssign() ast.Expr {
	// A bracket whose close stands right in front of an assignment operator is a target,
	// wherever the expression is — `f({a} = d)` as much as a statement (RFC 0002) — so a
	// `{ … }` in it is a pattern. A closure or a dict literal is never assigned to, so the
	// brace has no second reading.
	if p.startsPattern() && token.IsAssignOp(p.kindAt(p.closeOf(p.pos))) {
		p.patNext = true
	}
	l := p.parseTernary()
	// §5.6: `k => v` lexes as ASSIGN followed by GT, and is the commonest paste from a
	// Ruby hash or lambda.
	if p.kind() == token.ASSIGN && p.peekKind(1) == token.GT && adjacent(p.cur(), p.peek(1)) {
		p.errorAt(p.cur().Pos,
			"'=>' is not an mzs operator; write {k: v} for a dict, { (x) -> … } for a closure")
		p.advance()
		p.advance()
		p.parseAssign() // consume the right side so the statement ends here
		return l
	}
	if token.IsAssignOp(p.kind()) {
		op := p.advance()
		// `[` is always an array (D3), so the left side of `=` arrives here as an array
		// literal and becomes a pattern now — the one place the two spellings of §8.15
		// meet.
		switch t := l.(type) {
		case *ast.ArrayLit:
			return p.parseDestructureTail(p.targetPattern(t), op)
		case *ast.DictPattern:
			return p.parseDestructureTail(p.targetDict(t), op)
		}
		l = p.fieldTarget(l)
		if !assignable(l) {
			p.errorAt(op.Pos, "cannot assign to this expression")
		}
		return &ast.AssignExpr{Target: l, Op: op.Kind, Value: p.parseAssign(), OpPos: op.Pos}
	}
	return l
}

func assignable(e ast.Expr) bool {
	switch e.(type) {
	case *ast.Ident, *ast.GlobalVar, *ast.IndexExpr, *ast.FieldExpr:
		return true
	}
	return false
}

// fieldTarget turns `m.amount`, parsed as the zero-argument call it is on the right of
// `=`, into the field write it is on the left (RFC 0003). Only the bare spelling is a
// field: `m.amount()` and `m.f { … }` are calls with an argument list, and `m?.amount`
// has no write to skip, so each of them stays what it is and is not assignable.
func (p *parser) fieldTarget(x ast.Expr) ast.Expr {
	mc, ok := x.(*ast.MethodCall)
	if !ok || mc.Safe || len(mc.Args) != 0 || len(mc.Named) != 0 {
		return x
	}
	if mc.Stop.Offset != mc.NamePos.Offset+utf8.RuneCountInString(mc.Name) {
		return x // `m.amount()`: the parentheses are an argument list
	}
	return &ast.FieldExpr{X: mc.Recv, Name: mc.Name, NamePos: mc.NamePos, Stop: mc.Stop}
}

// destructureAhead reports whether the statement starting here is `a, b = …`: a target
// list whose comma stands at bracket depth zero in front of an assignment operator. It
// is the bounded lookahead of §3.12 applied to the left of `=` — decided over tokens
// alone, before any node is built, so no parse action is ever undone.
//
// The bare form is a statement, not an expression: a comma at depth zero means something
// else inside a call, a collection, a `for` header and a `match` arm, and every one of
// those is reached through a bracket this scan stops at.
func (p *parser) destructureAhead() bool {
	depth, comma := 0, false
	for i := p.pos; i < len(p.toks); i++ {
		switch k := p.toks[i].Kind; k {
		case token.LPAREN, token.LBRACKET, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			if depth == 0 {
				return false
			}
			depth--
		case token.STR_BEGIN:
			i = p.skipString(i) - 1
		case token.COMMA:
			if depth == 0 {
				comma = true
			}
		case token.NEWLINE, token.SEMI, token.EOF, token.ARROW:
			if depth == 0 {
				return false
			}
		case token.STAR:
			// A `*` starting a line at depth zero starts the next statement's target
			// list, never this one's (restStartsLine): §3.10 dropped the line break in
			// front of it, so the break is read back from the positions.
			if depth == 0 && i > p.pos && p.brokeLineBefore(i) {
				return false
			}
		default:
			if depth == 0 && token.IsAssignOp(k) {
				return comma
			}
		}
	}
	return false
}

// restStartsLine reports whether the `*` under the cursor begins a new statement rather
// than continuing the line before it: `*init, last = xs` at the start of a line (RFC 0001).
//
// §3.10 drops a line break in front of a binary operator, so `a\n* b` is one expression,
// and that stays true. The exception is narrow enough to change no program that runs: the
// `*` must start its line, stand at bracket depth zero of a statement, and begin a target
// list — a comma at depth zero and then `=` before the line ends. Read as a continuation,
// that line is `a * init, last = xs`, which is a syntax error today.
func (p *parser) restStartsLine() bool {
	if p.kind() != token.STAR || !p.brokeLineBefore(p.pos) {
		return false
	}
	depth := 0
	for i := p.stmt; i < p.pos; i++ {
		switch p.toks[i].Kind {
		case token.LPAREN, token.LBRACKET, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			depth--
		}
	}
	return depth == 0 && p.destructureAhead()
}

// brokeLineBefore reports whether a line break that the lexer would have kept as a
// NEWLINE stands in front of token i — one it dropped only because a binary operator
// follows (§3.10). A break after a continuation token such as `,` was never a NEWLINE,
// so `a,\n*rest = xs` is one target list, read across the break.
func (p *parser) brokeLineBefore(i int) bool {
	if i == 0 {
		return false
	}
	prev := p.toks[i-1]
	return prev.End.Line < p.toks[i].Pos.Line && !token.SuppressesNewlineAfter(prev.Kind)
}

// parseDestructure reads the bare `a, b = xs` form, which destructureAhead has already
// confirmed. Targets are read below the assignment level, so the operator that ends the
// list is still current when the loop stops.
func (p *parser) parseDestructure() ast.Expr {
	pat := &ast.ArrayPattern{Start: p.cur().Pos}
	for {
		var el ast.Expr
		if p.kind() == token.STAR {
			el = p.targetElem(p.parseElem())
		} else {
			p.patNext = p.startsPattern()
			el = p.targetElem(p.parseTernary())
		}
		pat.Elems = append(pat.Elems, el)
		pat.Stop = el.End()
		if !p.accept(token.COMMA) {
			break
		}
		p.skipNewlines()
	}
	if !token.IsAssignOp(p.kind()) {
		t := p.cur()
		p.errorAt(t.Pos, "expected '=' after a destructuring target list, found %s", describe(t))
		return &ast.NilLit{Start: t.Pos, Stop: t.End}
	}
	p.checkRest(pat)
	return p.parseDestructureTail(pat, p.advance())
}

// parseDestructureTail reads the right side once the pattern and the operator are in
// hand. Only `=` and `:=` destructure: `a, b += xs` has no reading that is not a
// surprise, so it is a diagnostic rather than a definition.
func (p *parser) parseDestructureTail(pat ast.Expr, op token.Token) ast.Expr {
	kind := op.Kind
	if kind != token.ASSIGN && kind != token.DECLARE {
		p.errorAt(op.Pos, "destructuring assigns with '=' or ':=', not '%s'", kind.String())
		kind = token.ASSIGN
	}
	return &ast.DestructureAssign{Pattern: pat, Op: kind, Value: p.parseAssign(), OpPos: op.Pos}
}

// targetPattern converts an array literal on the left of `=` into a pattern. Every
// element has to be something a value can be written to (§8.15).
func (p *parser) targetPattern(lit *ast.ArrayLit) *ast.ArrayPattern {
	pat := &ast.ArrayPattern{Brackets: true, Start: lit.Lbrack, Stop: lit.Rbrack}
	for _, el := range lit.Elems {
		pat.Elems = append(pat.Elems, p.targetElem(el))
	}
	p.checkRest(pat)
	return pat
}

func (p *parser) targetElem(x ast.Expr) ast.Expr {
	x = p.fieldTarget(x)
	switch t := x.(type) {
	case *ast.Ident, *ast.GlobalVar, *ast.IndexExpr, *ast.FieldExpr:
		return x
	case *ast.ArrayLit:
		return p.targetPattern(t)
	case *ast.DictPattern:
		return p.targetDict(t)
	case *ast.Splat:
		// `*rest` collects the positions no other target takes, into a new array; it is
		// a binding, so it names one (RFC 0001).
		if _, ok := t.X.(*ast.Ident); !ok || t.Double {
			p.errorAt(t.Star, "a rest element is '*' and a name: write *rest")
		}
		return x
	}
	p.errorAt(x.Pos(), "cannot assign to this expression: a destructuring target is a name, a $var, an index, a record field or a nested [ … ]")
	return x
}

// checkRest enforces the one-rest rule of RFC 0001 on one level of a pattern: with two,
// where one ends and the other begins would be a guess. A nested pattern is its own
// level and may have its own.
func (p *parser) checkRest(pat *ast.ArrayPattern) {
	seen := false
	for _, el := range pat.Elems {
		if s, ok := el.(*ast.Splat); ok {
			if seen {
				p.errorAt(s.Star, "a pattern takes one rest element")
				return
			}
			seen = true
		}
	}
}

// parseElem reads one element of an array literal, a call's argument list or a
// destructuring target list (RFC 0001): an expression, or `*` and the expression whose
// elements go there. `*` is a prefix only at the start of an element — after `[`, `(`
// or `,`, where a binary operator cannot stand — so `a * b` keeps its one reading (D16).
// A `*` with nothing after it is the anonymous rest of a `match` pattern; anywhere else
// the compile pass reports it.
func (p *parser) parseElem() ast.Expr {
	if p.kind() != token.STAR {
		return p.parseExpr()
	}
	star := p.advance()
	switch p.kind() {
	case token.COMMA, token.RBRACKET, token.RPAREN:
		return &ast.Splat{Star: star.Pos, Stop: star.End}
	}
	x := p.parseTernary()
	return &ast.Splat{X: x, Star: star.Pos, Stop: x.End()}
}

// matchPattern converts an array literal in a `match` arm into a pattern: a bare name
// binds that position, a nested `[ … ]` recurses, and anything else stays an expression
// the evaluator compares against (§5.3).
func (p *parser) matchPattern(lit *ast.ArrayLit) *ast.ArrayPattern {
	pat := &ast.ArrayPattern{Brackets: true, Start: lit.Lbrack, Stop: lit.Rbrack}
	for _, el := range lit.Elems {
		switch t := el.(type) {
		case *ast.ArrayLit:
			pat.Elems = append(pat.Elems, p.matchPattern(t))
			continue
		case *ast.DictPattern:
			pat.Elems = append(pat.Elems, p.matchDict(t))
			continue
		case *ast.Splat:
			// `[head, *tail]` binds the rest and `[head, *]` skips it; what would a
			// rest *compare* against? Nothing, so a rest is a name or nothing.
			if _, ok := t.X.(*ast.Ident); t.X != nil && !ok {
				p.errorAt(t.Star, "a rest element in a pattern is '*' and a name, or a bare '*' to skip")
			}
		}
		pat.Elems = append(pat.Elems, el)
	}
	p.checkRest(pat)
	return pat
}

// parseTernary is level 13: `? :` and `try … else …`, both right associative.
func (p *parser) parseTernary() ast.Expr {
	if p.kind() == token.KW_TRY {
		return p.parseTry()
	}
	cond := p.parseBinary(token.PrecNilNil)
	if p.kind() != token.QUESTION {
		return cond
	}
	q := p.advance()
	// §3.4: there is no `?` suffix on an identifier. A `?` that cannot open a ternary
	// is the Ruby predicate spelling, and gets its own fix-it rather than "expected ':'".
	if !startsExpr(p.kind()) {
		p.reportPredicateQuestion(q)
		return cond
	}
	then := p.parseExpr()
	if p.kind() != token.COLON {
		if p.reportPredicateQuestion(q) {
			return cond
		}
		p.expect(token.COLON, "ternary")
		return cond
	}
	p.advance()
	return &ast.TernaryExpr{Cond: cond, Then: then, Else: p.parseTernary()}
}

// reportPredicateQuestion emits the §5.6 fix-it for `x.empty?`. The name it suggests is
// the identifier the `?` was written against; with no such name in front there is
// nothing to suggest and the caller falls back to the generic message.
func (p *parser) reportPredicateQuestion(q token.Token) bool {
	name := ""
	if i := p.indexOf(q); i > 0 && p.toks[i-1].Kind == token.IDENT {
		name = p.toks[i-1].Value
	}
	if name == "" {
		p.errorAt(q.Pos, "'?' is not part of an identifier")
		return true
	}
	fix := &Fix{Title: "Remove the '?'", Edits: []Edit{{At: q.Pos, Old: "?"}}}
	p.errorFixAt(q.Pos, fix, "'?' is not part of an identifier; did you mean '%s'?", name)
	return true
}

// indexOf locates a token the parser has already consumed, so a diagnostic can look at
// what preceded it. Tokens are unique by position, so the offset is the key.
func (p *parser) indexOf(t token.Token) int {
	for i := p.pos; i >= 0; i-- {
		if p.toks[i].Pos == t.Pos && p.toks[i].Kind == t.Kind {
			return i
		}
	}
	return -1
}

// parseTry reads the whole `try` form (§4, §8.11):
//
//	try X else Y                 try { … } else { … }
//	try X else (e) -> Y          try { … } else (e) { … }
//	                             try { … } ensure { … }
//
// The braced form needs no new grammar. A `{` in operand position is a closure and never
// a body (D2, §3.11), so the only reading `try {` ever had was "a closure the try
// evaluates" — a value that cannot fail, which is to say nothing anyone wrote. Claiming
// it here is therefore an extension, and the block it reads is a scope like every other
// brace. §3.12 still runs first, so `try {a: 1} else 0` is the dict it always was.
func (p *parser) parseTry() ast.Expr {
	kw := p.advance()
	n := &ast.TryExpr{Kw: kw.Pos, Stop: kw.End}
	inHeader := false
	n.X = p.tryClause("try", &inHeader)
	if p.accept(token.KW_ELSE) {
		n.Var, n.VarPos = p.tryBinder()
		n.Fallback = p.tryClause("try else", &inHeader)
	}
	if p.kind() == token.KW_ENSURE {
		p.advance()
		p.headerBrace(&inHeader)
		n.Ensure = p.parseBody("ensure")
	}
	if n.Fallback == nil && n.Ensure == nil {
		p.errorAt(p.cur().Pos, "expected 'else' or 'ensure' in try, found %s", describe(p.cur()))
	}
	n.Stop = tryStop(n)
	return n
}

// tryClause reads one side of a `try`: a block when the brace is there for the taking,
// and otherwise the expression `try` has always taken.
func (p *parser) tryClause(what string, reported *bool) ast.Expr {
	if p.blockFollows() {
		p.headerBrace(reported)
		return p.parseBody(what)
	}
	return p.parseExpr()
}

// blockFollows reports whether the cursor is on a `{` that opens a `try` clause's block.
// `{}` and `{a: 1}` are the dict of §3.12 and stay operands, so the braced form takes
// nothing away from the expression one.
func (p *parser) blockFollows() bool {
	return p.kind() == token.LBRACE && p.peekKind(1) != token.RBRACE && !p.dictFollowsAt(p.pos+1)
}

// headerBrace reports the §3.11 clash: inside a header the `{` is the body's, exactly as
// it is for a trailing closure and for `(x) -> { … }`, so a braced clause there needs
// parentheses. Saying so beats "unexpected '{'" and names the fix. It fires once per
// `try` — reported carries that across the three clauses — and the braces are then read
// as the blocks they plainly are, so one mistake stays one diagnostic (§17).
func (p *parser) headerBrace(reported *bool) {
	if p.header == 0 || *reported {
		return
	}
	*reported = true
	p.errorAt(p.cur().Pos, "a braced 'try' cannot open a header; parenthesise it: if (try { … } else { … }) { … }")
}

// tryBinder reads the optional `(e)` that names the error dict. The arrow is what the
// expression form needs to separate the name from the value; before a `{` it is optional,
// because the brace already separates them.
//
// That is a brace of either sort, and deliberately so: what the §3.12 lookahead goes on to
// decide — block or dict — answers a different question than "where does the binder end",
// and letting it answer both would make `else (e) {code: 1}` an undefined variable while
// `else (e) { code(1) }` binds. The binder rule stays one token wide and free of the
// lookahead, as §3.11 asks of everything that reads a brace.
func (p *parser) tryBinder() (string, token.Pos) {
	if p.kind() != token.LPAREN || p.peekKind(1) != token.IDENT || p.peekKind(2) != token.RPAREN {
		return "", token.Pos{}
	}
	arrow := p.peekKind(3) == token.ARROW
	if !arrow && p.peekKind(3) != token.LBRACE {
		return "", token.Pos{}
	}
	name := p.peek(1)
	p.advance() // (
	p.advance() // the name
	p.advance() // )
	if arrow {
		p.advance()
	}
	return name.Value, name.Pos
}

// tryStop is the end of the whole form, which is the end of its last clause. The body is
// always there — a clause that failed to parse is still a node (§17 recovery) — so there
// is no fourth case.
func tryStop(n *ast.TryExpr) token.Pos {
	switch {
	case n.Ensure != nil:
		return n.Ensure.End()
	case n.Fallback != nil:
		return n.Fallback.End()
	}
	return n.X.End()
}

// parseBinary is the precedence-climbing core of §5.1 levels 4..12 plus the ranges of
// level 6. Levels 1, 2, 3, 13, 14 and 15 are structural and live in the callers.
func (p *parser) parseBinary(min int) ast.Expr {
	l := p.parseUnary()
	for {
		k := p.kind()
		prec := token.Precedence(k)
		if prec == token.PrecNone || prec < min {
			return l
		}
		if k == token.DOTDOT || k == token.DOTLT {
			l = p.parseRangeTail(l)
			continue
		}
		if k == token.STAR && p.restStartsLine() {
			return l
		}
		op := p.advance()
		next := prec + 1
		if token.IsRightAssoc(k) {
			next = prec
		}
		r := p.parseBinary(next)
		switch k {
		case token.ANDAND, token.OROR, token.NILNIL:
			l = &ast.LogicalExpr{Op: k, L: l, R: r, OpPos: op.Pos}
		default:
			if k == token.EQ || k == token.NEQ {
				p.checkRegexEquality(k, op.Pos, l, r)
			}
			l = &ast.BinaryExpr{Op: k, L: l, R: r, OpPos: op.Pos}
			if k == token.KW_IN && p.kind() == token.KW_IN {
				// `a in b in c` asks a question with two readings — "is (a in b) in c"
				// and Python's chained "a in b and b in c" — so it is refused rather
				// than guessed at (§5.1, §5.6). The third operand is read and dropped so
				// one mistake stays one diagnostic (§17).
				p.errorAt(p.cur().Pos, "'in' is non-associative: write (a in b) in c if that is what you meant")
				p.advance()
				p.parseBinary(prec + 1)
			}
		}
	}
}

// parseRangeTail reads the right operand of `..`/`..<` (level 6, non-associative) and
// applies the two range diagnostics: the Ruby `...` spelling (§5.6) and the trailer
// restriction of §4.5.
func (p *parser) parseRangeTail(lo ast.Expr) ast.Expr {
	op := p.advance()
	exclusive := op.Kind == token.DOTLT
	if op.Kind == token.DOTDOT && p.kind() == token.DOT && adjacent(op, p.cur()) {
		p.errorFixAt(op.Pos, replaceFix(op.Pos, "...", "..<"), "'...' is not an mzs operator; use '..<'")
		p.advance()
		exclusive = true
	}
	if p.openEnd && p.kind() == token.RBRACKET {
		// `x[a..]`: from a to the last element (RFC 0006). There is no bound left to
		// exclude, so `x[a..<]` is refused rather than read as `x[a..]`.
		if exclusive {
			p.errorAt(op.Pos, "an open range ends at the last element; write x[a..]")
		}
		rng := &ast.RangeExpr{Lo: lo, Exclusive: exclusive, OpPos: op.Pos}
		if p.openRange == nil {
			p.openRange = rng
		}
		return rng
	}
	if p.openEnd && p.kind() == token.COMMA {
		p.errorAt(op.Pos, "an open range is the whole index: write x[a..] or x[..b], not x[a.., n]")
		return &ast.RangeExpr{Lo: lo, Exclusive: exclusive, OpPos: op.Pos}
	}
	if p.endsOperand() {
		// Outside an index a range needs both bounds: the lazy, endless counter is seq
		// (§12.14), and a second spelling for it would be an alias (RFC 0006).
		p.errorAt(op.Pos, "an endless range is not a value; for a counter write seq { (i) -> i + 1 }")
		return &ast.RangeExpr{Lo: lo, Exclusive: exclusive, OpPos: op.Pos}
	}
	hi := p.parseBinary(token.PrecRange + 1)
	rng := &ast.RangeExpr{Lo: lo, Hi: hi, Exclusive: exclusive, OpPos: op.Pos}
	p.checkRangeTrailer(rng)
	if token.IsNonAssoc(p.kind()) {
		p.errorAt(p.cur().Pos, "range operator is non-associative")
		p.advance()
		p.parseBinary(token.PrecRange + 1) // swallow the third operand; no cascade
	}
	return rng
}

// parseUnary is level 3, right associative, and enforces §4.5 rule 1.
func (p *parser) parseUnary() ast.Expr {
	switch p.kind() {
	case token.BANG, token.MINUS, token.PLUS:
		op := p.advance()
		x := p.parseUnary()
		if op.Kind != token.BANG {
			if b, ok := x.(*ast.BinaryExpr); ok && b.Op == token.POW {
				p.errorAt(op.Pos, "ambiguous: write -(2 ** 2) or (-2) ** 2")
			}
		}
		return &ast.UnaryExpr{Op: op.Kind, X: x, OpPos: op.Pos}
	}
	return p.parsePow()
}

// parsePow is level 2: `**` binds tighter than a unary operator and associates to the
// right. The right operand is a UnaryExpr rather than the grammar's PowExpr, because
// §8.3 gives `2 ** -1` a meaning (a negative exponent promotes to Float) and there is no
// ambiguity in accepting it — `-2 ** 2` on the *left* is the shape §4.5 rejects.
func (p *parser) parsePow() ast.Expr {
	base := p.parsePostfix()
	if p.kind() != token.POW {
		return base
	}
	op := p.advance()
	return &ast.BinaryExpr{Op: token.POW, L: base, R: p.parseUnary(), OpPos: op.Pos}
}

// ---------------------------------------------------------------------------
// Postfix trailers (§5.1 level 1)
// ---------------------------------------------------------------------------

func (p *parser) parsePostfix() ast.Expr {
	x := p.parsePrimary()
	for {
		switch p.kind() {
		case token.DOT, token.SAFEDOT:
			safe := p.kind() == token.SAFEDOT
			p.advance()
			x = p.parseMethodTail(x, safe)
		case token.LPAREN:
			call := &ast.CallExpr{Fn: x, Lparen: p.cur().Pos}
			call.Args, call.Named, call.Stop = p.parseCallArgs()
			x = call
		case token.LBRACKET:
			x = p.parseIndexTail(x)
		case token.LBRACE:
			// §4.2: a trailing closure is the last argument of the nearest preceding
			// call. Only a call-shaped expression takes one, so `if c { … }` is never
			// re-read as a call on the `if`, and §3.11 keeps a header's `{` out of here.
			if p.header != 0 || !callShaped(x) {
				return x
			}
			x = p.attachClosure(x)
		case token.COLON:
			// §5.6: `a::B`. Two adjacent colons are never anything else — a ternary's
			// `:` is consumed by parseTernary and a dict's by the collection parser.
			if p.peekKind(1) != token.COLON || !adjacent(p.cur(), p.peek(1)) {
				return x
			}
			p.errorFixAt(p.cur().Pos, replaceFix(p.cur().Pos, "::", "."), "'::' is not an mzs operator; use '.'")
			p.advance()
			p.advance()
			x = p.parseMethodTail(x, false)
		default:
			return x
		}
	}
}

// callShaped reports whether a trailing closure may attach to x. A bare name is
// call-shaped because `xs.each { … }` and `each(xs) { … }` are the same thing (D18).
func callShaped(x ast.Expr) bool {
	switch x.(type) {
	case *ast.Ident, *ast.CallExpr, *ast.MethodCall, *ast.IndexExpr:
		return true
	}
	return false
}

// attachClosure appends `{ … }` to the argument list of x, wrapping a bare name in a
// call first. There is no Block field anywhere in the AST (§6.1).
func (p *parser) attachClosure(x ast.Expr) ast.Expr {
	fl := p.parseFuncLit()
	switch e := x.(type) {
	case *ast.CallExpr:
		p.checkClosureAfterNamed(e.Named, fl)
		e.Args = append(e.Args, fl)
		e.Stop = fl.End()
		return e
	case *ast.MethodCall:
		p.checkClosureAfterNamed(e.Named, fl)
		e.Args = append(e.Args, fl)
		e.Stop = fl.End()
		return e
	}
	return &ast.CallExpr{Fn: x, Args: []ast.Expr{fl}, Lparen: x.Pos(), Stop: fl.End()}
}

// checkClosureAfterNamed refuses `f(c = 5) { … }`. A trailing closure is an ordinary
// positional argument (§4.2), and a positional argument may not follow a named one
// (§8.7) — but this one is written after the parentheses, so the two rules point at
// different parameters and the call has no single reading. Refusing it is §5.6's rule
// and it is what keeps the ordering statement of §8.7 true with no exception: `f(3) { … }`
// gives the closure the position it is written in, `f(times = 3, body = { … })` gives it
// a name, and nothing in between has to be guessed at.
func (p *parser) checkClosureAfterNamed(named []ast.NamedArg, fl ast.Expr) {
	if len(named) == 0 {
		return
	}
	p.errorAt(fl.Pos(),
		"a trailing closure is a positional argument, so it cannot follow the named argument '%s = …': pass the closure by name too, or give every argument by position",
		named[0].Name)
}

func (p *parser) parseMethodTail(recv ast.Expr, safe bool) ast.Expr {
	nameTok := p.cur()
	name := p.methodName()
	// The `?` of `x.empty?` owns the diagnostic for that spelling, so the rename table
	// stays quiet there and one message comes out instead of two.
	if p.kind() != token.QUESTION {
		p.checkRenamedMethod(name, nameTok.Pos)
	}
	mc := &ast.MethodCall{Recv: recv, Name: name, Safe: safe, NamePos: nameTok.Pos, Stop: nameTok.End}
	if p.kind() == token.LPAREN {
		mc.Args, mc.Named, mc.Stop = p.parseCallArgs()
	}
	return mc
}

func (p *parser) parseIndexTail(x ast.Expr) ast.Expr {
	lb := p.advance().Pos
	saved := p.push()
	p.skipNewlines()
	var idx ast.Expr
	if k := p.kind(); k == token.DOTDOT || k == token.DOTLT {
		// `x[..b]` and `x[..<b]`: a range from the start (RFC 0006). It is legal only
		// here, as the whole index; the bound is an operand of the range level.
		op := p.advance()
		hi := p.parseBinary(token.PrecRange + 1)
		rng := &ast.RangeExpr{Hi: hi, Exclusive: op.Kind == token.DOTLT, OpPos: op.Pos}
		p.checkRangeTrailer(rng)
		idx = rng
		if token.IsNonAssoc(p.kind()) {
			p.errorAt(p.cur().Pos, "range operator is non-associative")
			p.advance()
			p.parseBinary(token.PrecRange + 1)
		}
	} else {
		prev := p.openRange
		p.openEnd, p.openRange = true, nil
		idx = p.parseExpr()
		if r := p.openRange; r != nil && ast.Expr(r) != idx {
			p.errorAt(r.OpPos, "an open range is the whole index: write x[a..] or x[..b], not an operand of another operator")
		}
		p.openEnd, p.openRange = false, prev
	}
	var idx2 ast.Expr
	p.skipNewlines()
	if p.accept(token.COMMA) {
		if r, ok := idx.(*ast.RangeExpr); ok && (r.Lo == nil || r.Hi == nil) {
			p.errorAt(r.OpPos, "an open range is the whole index: write x[a..] or x[..b], not x[a.., n]")
		}
		p.skipNewlines()
		idx2 = p.parseExpr()
		p.skipNewlines()
	}
	p.pop(saved)
	rb := p.expect(token.RBRACKET, "index")
	return &ast.IndexExpr{X: x, Index: idx, Index2: idx2, Lbrack: lb, Rbrack: rb.End}
}

// methodName accepts identifiers and keywords after a '.' (§3.5, §4 MethodName).
func (p *parser) methodName() string {
	t := p.cur()
	switch {
	case t.Kind == token.IDENT:
		p.advance()
		return t.Value
	case token.IsKeywordKind(t.Kind):
		p.advance()
		return t.Kind.String()
	}
	p.errorAt(t.Pos, "expected a method name, found %s", describe(t))
	return ""
}

// parseCallArgs reads `( ArgList )`, collecting keyword arguments into the single
// trailing dict of §8.7.
// parseCallArgs reads `( … )` at a call site. An argument is positional, or `name = expr`
// binding the callee's parameter of that name (§8.7). The two orders that have no reading
// — a positional argument after a named one, and the same name twice — are §5.6
// diagnostics here rather than a run-time surprise, because the call site alone decides
// both.
func (p *parser) parseCallArgs() (args []ast.Expr, named []ast.NamedArg, stop token.Pos) {
	p.expect(token.LPAREN, "argument list")
	saved := p.push()
	for {
		p.skipNewlines()
		if p.kind() == token.RPAREN || p.kind() == token.EOF {
			break
		}
		switch {
		case p.kind() == token.IDENT && p.peekKind(1) == token.COLON:
			// §5.6: `f(a: 1)` used to build a trailing dict, and `a = 1` is now the one
			// spelling for naming an argument (I3). Both replacements are named, because
			// which one was meant depends on what the callee wants.
			key := p.cur()
			p.errorAt(key.Pos, "a named argument is written '%s = …'; for a dict argument write f({%s: …})",
				key.Value, key.Value)
			p.advance()
			p.advance() // ':'
			p.skipNewlines()
			p.parseExpr() // read the value anyway, so one mistake stays one diagnostic
		case p.kind() == token.IDENT && p.peekKind(1) == token.ASSIGN:
			key := p.advance()
			p.advance() // '='
			p.skipNewlines()
			val := p.parseExpr()
			if namedIndex(named, key.Value) >= 0 {
				p.errorAt(key.Pos, "argument '%s' is named twice", key.Value)
			}
			named = append(named, ast.NamedArg{Name: key.Value, Value: val, NamePos: key.Pos})
		case p.kind() == token.POW:
			// `f(**opts)`: the dict's entries are named arguments (RFC 0001). It is the
			// named half of the list, so it may sit among the names in any order.
			star := p.advance()
			named = append(named, ast.NamedArg{Value: p.parseTernary(), NamePos: star.Pos, Spread: true})
		default:
			arg := p.parseElem()
			if len(named) > 0 {
				p.errorAt(arg.Pos(), "a positional argument may not follow a named one; move it before '%s'",
					namedLabel(named[0]))
			}
			args = append(args, arg)
		}
		p.skipNewlines()
		if !p.accept(token.COMMA) {
			break
		}
	}
	p.skipNewlines()
	p.pop(saved)
	rp := p.expect(token.RPAREN, "argument list")
	return args, named, rp.End
}

// namedIndex finds a named argument by name, or -1. Argument lists are short enough that
// a scan beats a map by every measure that matters here.
func namedIndex(as []ast.NamedArg, name string) int {
	for i, a := range as {
		if a.Name == name {
			return i
		}
	}
	return -1
}

func strLit(text string, start, stop token.Pos) *ast.StrLit {
	return &ast.StrLit{Parts: []ast.StrPart{{Text: text}}, Start: start, Stop: stop}
}

// ---------------------------------------------------------------------------
// Primaries
// ---------------------------------------------------------------------------

func (p *parser) parsePrimary() ast.Expr {
	pat := p.patNext
	p.patNext = false
	p.depth++
	if p.depth > maxDepth {
		p.errorAt(p.cur().Pos, "expression nesting is too deep")
		panic(errAbort)
	}
	defer func() { p.depth-- }()

	t := p.cur()
	switch t.Kind {
	case token.INT:
		p.advance()
		v, err := strconv.ParseInt(t.Value, 10, 64)
		if err != nil {
			p.errorAt(t.Pos, "invalid integer literal %q", t.Value)
		}
		return &ast.IntLit{Value: v, Start: t.Pos, Stop: t.End}
	case token.FLOAT:
		p.advance()
		v, err := strconv.ParseFloat(t.Value, 64)
		if err != nil {
			p.errorAt(t.Pos, "invalid float literal %q", t.Value)
		}
		return &ast.FloatLit{Value: v, Start: t.Pos, Stop: t.End}
	case token.KW_TRUE, token.KW_FALSE:
		p.advance()
		return &ast.BoolLit{Value: t.Kind == token.KW_TRUE, Start: t.Pos, Stop: t.End}
	case token.KW_NIL:
		p.advance()
		return &ast.NilLit{Start: t.Pos, Stop: t.End}
	case token.STR_BEGIN:
		return p.parseStrLit()
	case token.REGEX:
		p.advance()
		return &ast.RegexLit{Pattern: t.Value, Flags: t.Flags, Start: t.Pos, Stop: t.End}
	case token.IDENT:
		if pat && p.recordShapeAt(p.pos) && p.isElement(p.pos+1) {
			return p.parseRecordPattern()
		}
		if pat && p.qualifiedShapeAt(p.pos) && p.isElement(p.pos+3) {
			return p.parseQualifiedRecordPattern()
		}
		if t.Value == "async" && p.header == 0 && p.arm == 0 && p.arrowFollows(p.pos+1) {
			// §8.14 puts `async` in front of a `fn` and nowhere else; the arrow form has
			// no keyword to put it in front of, so it has one spelling and this names it.
			p.errorAt(t.Pos, "an async function is written `async fn(a, b) { … }`")
			p.advance()
			return p.parseArrowFn()
		}
		if t.Value == "async" && p.peekKind(1) == token.KW_FN {
			// §8.14 in expression position: `f = async fn(…) { … }`. `async` is
			// positional rather than a keyword (§3.5), and an identifier in front of
			// `fn` can be nothing else, so this needs no lookahead past the two tokens.
			kw := p.advance().Pos
			fd := p.parseFn()
			fd.Async, fd.Kw = true, kw
			return fd
		}
		if e, ok := p.parseRubyWord(); ok {
			return e
		}
		p.advance()
		return &ast.Ident{Name: t.Value, Slot: -1, Start: t.Pos, Stop: t.End}
	case token.GVAR:
		p.advance()
		return &ast.GlobalVar{Name: t.Value, Start: t.Pos, Stop: t.End}
	case token.LPAREN:
		// §4.1: `(params) -> { body }` is the anonymous `fn` without the keyword. The
		// scan is the closure's own parameter-list lookahead with the brace added, and
		// it is off in the two positions where the tokens it reads are already spoken
		// for: a header, where the `{` opens the body (§3.11), and a `match` arm's
		// pattern, where the `->` opens the arm (§5.3).
		if p.header == 0 && p.arm == 0 && p.arrowFollows(p.pos) {
			return p.parseArrowFn()
		}
		return p.parseGroup()
	case token.LBRACKET:
		return p.parseCollection(pat && p.isElement(p.pos))
	case token.LBRACE:
		if pat && p.isElement(p.pos) {
			return p.parseDictPattern()
		}
		// §3.12: the dict lookahead runs before §3.11, because a body can never begin
		// with `name :` — so `if x == {a: 1} { … }` reads the dict and still leaves the
		// body to the caller. Only a non-dict `{` in a header ends the header.
		if d, ok := p.braceDict(); ok {
			return d
		}
		if p.header == 0 {
			return p.parseFuncLit()
		}
	case token.KW_FN:
		return p.parseFn()
	case token.KW_IF:
		return p.parseIf()
	case token.KW_WHILE:
		return p.parseWhile()
	case token.KW_FOR:
		return p.parseFor()
	case token.KW_MATCH:
		return p.parseMatch()
	case token.KW_TRY:
		return p.parseTry()
	case token.COLON:
		// §5.6: `:name` is a Ruby symbol. mzs has none; the string is the fix.
		if p.peekKind(1) == token.IDENT && adjacent(p.cur(), p.peek(1)) {
			name := p.peek(1)
			p.errorAt(t.Pos, "mzs has no symbols; write %q", name.Value)
			p.advance()
			p.advance()
			return strLit(name.Value, t.Pos, name.End)
		}
	case token.PERCENT:
		// §5.6: `%w[a b]` is a Ruby word array. It lexes as PERCENT IDENT LBRACKET.
		if p.peekKind(1) == token.IDENT && p.peekKind(2) == token.LBRACKET &&
			adjacent(p.cur(), p.peek(1)) && adjacent(p.peek(1), p.peek(2)) {
			letter := p.peek(1).Value
			p.errorAt(t.Pos, "'%%%s' is not mzs; write [\"a\", \"b\"]", letter)
			p.advance()
			p.advance()
			end := p.skipBalanced(p.pos, token.LBRACKET, token.RBRACKET)
			stop := p.toks[end-1].End
			p.pos = end
			return &ast.ArrayLit{Lbrack: t.Pos, Rbrack: stop}
		}
	}
	switch t.Kind {
	case token.STAR:
		p.errorAt(t.Pos, "unexpected '*': a spread stands only in a call, an array literal or a destructuring target")
		p.advance()
		return &ast.NilLit{Start: t.Pos, Stop: t.End}
	case token.POW:
		p.errorAt(t.Pos, "unexpected '**': a spread of a dict stands only in a call or a dict literal")
		p.advance()
		return &ast.NilLit{Start: t.Pos, Stop: t.End}
	case token.DOTDOT, token.DOTLT:
		// `..5` outside an index: only `x[..b]` may leave the lower bound out (RFC 0006).
		p.errorAt(t.Pos, "a range needs both bounds outside an index; x[..b] slices from the start")
		p.advance()
		p.parseBinary(token.PrecRange + 1)
		return &ast.NilLit{Start: t.Pos, Stop: t.End}
	}
	p.errorAt(t.Pos, "unexpected %s", describe(t))
	p.advance()
	return &ast.NilLit{Start: t.Pos, Stop: t.End}
}

// parseStrLit assembles the flattened string token stream of §3.7 into one StrLit.
func (p *parser) parseStrLit() ast.Expr {
	begin := p.advance()
	lit := &ast.StrLit{Start: begin.Pos, Stop: begin.End}
	for {
		switch p.kind() {
		case token.STR_TEXT:
			t := p.advance()
			p.checkHashInterp(t)
			lit.Parts = append(lit.Parts, ast.StrPart{Text: t.Value})
		case token.STR_GVAR:
			t := p.advance()
			lit.Parts = append(lit.Parts, ast.StrPart{
				Expr: &ast.GlobalVar{Name: t.Value, Start: t.Pos, Stop: t.End},
			})
		case token.INTERP_BEGIN:
			p.advance()
			saved := p.push()
			p.skipNewlines()
			e := p.parseExpr()
			p.skipNewlines()
			p.pop(saved)
			p.expect(token.INTERP_END, "string interpolation")
			lit.Parts = append(lit.Parts, ast.StrPart{Expr: e})
		case token.STR_END:
			t := p.advance()
			lit.Stop = t.End
			if len(lit.Parts) == 0 {
				lit.Parts = []ast.StrPart{{}}
			}
			return lit
		default:
			p.errorAt(p.cur().Pos, "unterminated string literal")
			if len(lit.Parts) == 0 {
				lit.Parts = []ast.StrPart{{}}
			}
			return lit
		}
	}
}

// parseGroup reads `( StmtList )` (§4 GroupExpr); its value is the last statement.
func (p *parser) parseGroup() ast.Expr {
	lp := p.advance().Pos
	saved := p.push()
	stmts := p.parseStmtList(token.RPAREN)
	p.pop(saved)
	rp := p.expect(token.RPAREN, "parenthesised expression")
	return &ast.GroupExpr{Stmts: stmts, Lparen: lp, Rparen: rp.End}
}

// ---------------------------------------------------------------------------
// Collections (§3.12)
// ---------------------------------------------------------------------------

// parseCollection reads `[ … ]`. `[` is always an array (D3). The two dict shapes it
// used to carry are still recognised by the §3.12 lookahead, but only so that each can
// name its brace replacement instead of failing as a mangled array.
func (p *parser) parseCollection(pat bool) ast.Expr {
	lbIdx := p.pos
	lb := p.advance().Pos
	saved := p.push()
	defer p.pop(saved)

	p.skipNewlines()
	if p.kind() == token.RBRACKET {
		rb := p.advance()
		return &ast.ArrayLit{Lbrack: lb, Rbrack: rb.End}
	}
	if p.kind() == token.COLON && p.peekKind(1) == token.RBRACKET {
		return p.bracketDict(lbIdx, lb, "the empty dict is written {}")
	}
	if p.kind() != token.POW && p.dictFollows() {
		return p.bracketDict(lbIdx, lb, "a dict is written {a: 1}")
	}
	return p.parseArrayBody(lb, pat) // rule 5
}

// bracketDict reports a dict written in brackets — the earlier draft's spelling — and names the
// brace form that replaces it. The literal is skipped whole from its '[' at lbIdx, so
// nothing inside it can cascade, and a DictLit stands in for the rest of the parse.
func (p *parser) bracketDict(lbIdx int, lb token.Pos, msg string) ast.Expr {
	p.errorAt(lb, "%s", msg)
	end := p.skipBalanced(lbIdx, token.LBRACKET, token.RBRACKET)
	stop := p.toks[end-1].End
	p.pos = end
	return &ast.DictLit{Lbrack: lb, Rbrack: stop}
}

// dictFollows is §3.12 rules 2 to 4, read from the token after the '['.
func (p *parser) dictFollows() bool { return p.dictFollowsAt(p.pos) }

// dictFollowsAt is dictFollows read from an arbitrary index, so the same four shapes
// decide a `{ … }` in operand position (§3.11) without duplicating the rule.
//
// `->` ends a key wherever `:` does, which is what gives a dict a key that is not a
// string (§3.12, §7.6) — with one exception, and it is the whole of why the exception
// exists: a `)` in front of a `->` is a parameter list (§4.1), so `{(x) -> x * 2}` stays
// the closure it has always been and a computed key keeps its one spelling, `(k): v`.
func (p *parser) dictFollowsAt(i int) bool {
	switch p.kindAt(i) {
	case token.POW:
		// `{**d, k: v}` (RFC 0001). A block cannot begin with `**`, which is binary
		// everywhere else, so the brace has one reading.
		return true
	case token.IDENT:
		return endsDictKey(p.kindAt(i + 1))
	case token.STR_BEGIN:
		return endsDictKey(p.kindAt(p.skipString(i)))
	case token.LPAREN:
		return p.kindAt(p.skipBalanced(i, token.LPAREN, token.RPAREN)) == token.COLON
	}
	return p.literalKeyAt(i)
}

// DictFollows reports whether toks, the tokens after a `{`, open a dict rather than a
// block or a closure: the rule the parser itself applies (§3.11, §3.12). The stream may
// stop early, as an editor's text does at the cursor; the lookahead needs an EOF
// sentinel to stop at, so one is added when the stream has none (as in ParseTokens).
func DictFollows(toks []token.Token) bool {
	if len(toks) == 0 || toks[len(toks)-1].Kind != token.EOF {
		toks = append(append(make([]token.Token, 0, len(toks)+1), toks...), token.Token{Kind: token.EOF})
	}
	p := &parser{toks: toks}
	return p.dictFollowsAt(0)
}

// endsDictKey reports whether k separates a dict key from its value.
func endsDictKey(k token.Kind) bool { return k == token.COLON || k == token.ARROW }

// literalKeyAt is §3.12 rule 4: a literal — `1`, `-2.5`, `true`, `nil`, a regex — in
// front of a separator is a dict key, because nothing else in mzs puts one there. It
// reads three tokens at most, decides before anything is consumed, and accepts exactly
// what parseLiteralKey consumes; a `:` is admitted so that the JSON habit `{1: "a"}`
// reaches the fix-it of §5.6 instead of failing as a closure body.
func (p *parser) literalKeyAt(i int) bool {
	if k := p.kindAt(i); k == token.MINUS || k == token.PLUS {
		i++
		if k := p.kindAt(i); k != token.INT && k != token.FLOAT {
			return false
		}
	} else if !token.IsLiteralKind(k) {
		return false
	}
	return endsDictKey(p.kindAt(i + 1))
}

func (p *parser) parseArrayBody(lb token.Pos, pat bool) ast.Expr {
	var elems []ast.Expr
	for {
		p.skipNewlines()
		if p.kind() == token.RBRACKET || p.kind() == token.EOF {
			break
		}
		if p.kind() == token.POW {
			p.errorAt(p.cur().Pos, "'**' spreads a dict's entries, into a dict or a call; in an array write '*'")
			p.advance()
		}
		p.patNext = pat && p.startsShape()
		elems = append(elems, p.parseElem())
		p.skipNewlines()
		if !p.accept(token.COMMA) {
			break
		}
	}
	p.skipNewlines()
	rb := p.expect(token.RBRACKET, "array literal")
	return &ast.ArrayLit{Elems: elems, Lbrack: lb, Rbrack: rb.End}
}

// keyForm is the separator one key form takes. A bare word and a string take both, so
// `{a: 1}` and `{a -> 1}` are the same dict; a computed key takes `:` alone, because `)`
// in front of `->` is a parameter list (§4.1); a literal key takes `->` alone, which is
// what keeps one spelling per thing.
type keyForm uint8

const (
	keyEither keyForm = iota
	keyColon
	keyArrow
)

// parseDictBody reads `DictEntry { "," DictEntry } [ "," ]` up to the closing `}`
// (§3.12). A bare-identifier key becomes a string literal, so a dict is
// JSON-serialisable with no symbol type; a literal key written `1 -> v` is how a dict
// gets one of the other key types of §7.6.
func (p *parser) parseDictBody(lb token.Pos) ast.Expr {
	const close = token.RBRACE
	d := &ast.DictLit{Lbrack: lb}
	for {
		p.skipNewlines()
		if p.kind() == close || p.kind() == token.EOF {
			break
		}
		var key ast.Expr
		form := keyEither
		switch {
		case p.kind() == token.POW:
			// `**d` puts d's entries here; it has no value of its own, so Vals gets a
			// nil beside it (RFC 0001).
			star := p.advance()
			x := p.parseTernary()
			d.Keys = append(d.Keys, &ast.Splat{X: x, Double: true, Star: star.Pos, Stop: x.End()})
			d.Vals = append(d.Vals, nil)
			p.skipNewlines()
			if !p.accept(token.COMMA) {
				goto done
			}
			continue
		case p.kind() == token.STAR:
			p.errorAt(p.cur().Pos, "'*' spreads an array's elements; in a dict write '**'")
			p.advance()
			continue
		case p.kind() == token.IDENT && endsDictKey(p.peekKind(1)):
			t := p.advance()
			key = strLit(t.Value, t.Pos, t.End)
		case p.kind() == token.STR_BEGIN:
			key = p.parseStrLit()
		case p.kind() == token.LPAREN:
			p.advance()
			inner := p.push()
			key = p.parseExpr()
			p.pop(inner)
			p.expect(token.RPAREN, "computed dict key")
			form = keyColon
		case p.literalKeyAt(p.pos):
			key = p.parseLiteralKey()
			form = keyArrow
		default:
			p.errorAt(p.cur().Pos, "expected a dict key, found %s", describe(p.cur()))
			before := p.pos
			p.sync([]token.Kind{close})
			p.skipNewlines()
			if p.pos == before {
				// sync stops *at* a boundary without consuming it, and the loop above
				// only breaks on `]` or EOF — so a `;` inside a collection would spin
				// here forever, the more so because §17 reports one diagnostic per
				// position and the error budget would never trip. One bad key costs at
				// least one token.
				p.advance()
			}
			continue
		}
		p.dictSeparator(form)
		p.skipNewlines()
		d.Keys = append(d.Keys, key)
		d.Vals = append(d.Vals, p.parseExpr())
		p.skipNewlines()
		if !p.accept(token.COMMA) {
			break
		}
	}
done:
	p.skipNewlines()
	rb := p.expect(close, "dict literal")
	d.Rbrack = rb.End
	return d
}

// parseLiteralKey consumes the shape literalKeyAt promised: a literal primary, or a sign
// and a number. It reads no trailer and no operator, so the separator is the next token
// however the entry continues.
func (p *parser) parseLiteralKey() ast.Expr {
	if k := p.kind(); k == token.MINUS || k == token.PLUS {
		op := p.advance()
		return &ast.UnaryExpr{Op: op.Kind, X: p.parsePrimary(), OpPos: op.Pos}
	}
	return p.parsePrimary()
}

// dictSeparator consumes the `:` or `->` between a key and its value and reports the two
// spellings §3.12 does not have: `:` after a literal key, which is the JSON habit, and
// `->` after a computed one, which is the closure's parameter list. Each names its
// replacement and each keeps going, so one wrong separator costs one diagnostic and the
// entry still reaches the dict.
func (p *parser) dictSeparator(form keyForm) {
	switch k := p.kind(); {
	case k == token.COLON && form != keyArrow, k == token.ARROW && form != keyColon:
		p.advance()
	case k == token.COLON:
		p.errorAt(p.cur().Pos, "a dict key that is not a string takes '->', not ':'")
		p.advance()
	case k == token.ARROW:
		p.errorAt(p.cur().Pos, "a computed dict key takes ':', not '->': write (k): v")
		p.advance()
	default:
		p.errorAt(p.cur().Pos, "expected ':' or '->' in dict entry, found %s", describe(p.cur()))
	}
}

// ---------------------------------------------------------------------------
// Closures, bodies and functions (§4.1)
// ---------------------------------------------------------------------------

// parseFuncLit reads `{ … }` in expression position: the closure form of a function
// value, the other being an anonymous `fn` (§4.1). With no `(params) ->` list the closure
// implicitly declares `it` (§8.9).
func (p *parser) parseFuncLit() ast.Expr {
	lb := p.advance()
	// Reached from operand position only after braceDict declined, so a dict shape here
	// is the trailing-closure slot of §4.2 — where a dict argument has its own spelling.
	if e, ok := p.braceDictHere(lb, "a dict after a call is written f({a: 1})"); ok {
		return e
	}
	saved := p.push()
	params, implicit := p.closureParams(lb)
	stmts := p.parseStmtList(token.RBRACE)
	p.pop(saved)
	rb := p.expect(token.RBRACE, "closure")
	return &ast.FuncLit{
		Params:     params,
		Body:       &ast.BlockStmt{Stmts: stmts, Start: lb.End, Stop: rb.Pos},
		ImplicitIt: implicit,
		Start:      lb.Pos,
		Stop:       rb.End,
	}
}

// parseBody reads `{ … }` in body position — the body of `if`, `while`, `for` or a
// `match` arm, and the body of a function. §6.2: in body position a `{ … }` is a
// BlockStmt, evaluated immediately in its own scope, so it declares no parameters.
func (p *parser) parseBody(what string) *ast.BlockStmt {
	if p.kind() != token.LBRACE {
		if msg, ok := p.rubyWordHere(); ok {
			// `if c do … end`: report the fix-it once and skip the Ruby body.
			p.errorAt(p.cur().Pos, "%s", msg)
			return p.recoverDoEnd()
		}
		pos := p.cur().Pos
		p.errorAt(pos, "expected '{' in %s, found %s", what, describe(p.cur()))
		return &ast.BlockStmt{Start: pos, Stop: pos}
	}
	lb := p.advance()
	if _, ok := p.braceDictHere(lb, "this '{' opens the %s; write { {a: 1} } for a dict", what); ok {
		return &ast.BlockStmt{Start: lb.Pos, Stop: p.cur().Pos}
	}
	saved := p.push()
	// A `(…) -> {` in body position is an arrow function opening the body's first
	// statement (§4.1), not a parameter list the body may not have — the brace is what
	// tells them apart, so `{ (x) -> x }` still reaches the diagnostic below.
	if !p.arrowFnFollows(p.pos) {
		if params, implicit := p.closureParams(lb); !implicit && len(params) > 0 {
			p.errorAt(params[0].NamePos, "the body of %s cannot declare parameters", what)
		}
	}
	stmts := p.parseStmtList(token.RBRACE)
	p.pop(saved)
	rb := p.expect(token.RBRACE, what)
	return &ast.BlockStmt{Stmts: stmts, Start: lb.Pos, Stop: rb.Pos}
}

// closureParams implements the bounded lookahead of §4.1: after `{`, a `(` opens a
// parameter list only when the token after the matching `)` is `->`; otherwise it is a
// GroupExpr that starts the body. No parse action is undone either way.
func (p *parser) closureParams(lb token.Token) (params []ast.Param, implicit bool) {
	if p.kind() == token.LPAREN && p.toks[p.skipBalanced(p.pos, token.LPAREN, token.RPAREN)].Kind == token.ARROW {
		params = p.parseParams()
		p.expect(token.ARROW, "closure parameters")
		return params, false
	}
	// §8.9: no parameter list means one implicit parameter named `it`.
	return []ast.Param{{Name: "it", NamePos: lb.Pos, Slot: -1}}, true
}

// braceDict reads `{ … }` in operand position when the §3.12 lookahead says dict: `{}`
// is the empty dict and `{a: 1}`, `{"a": 1}`, `{(k): 1}` carry entries. The scan starts
// one token past the `{` and decides over tokens alone — nothing is consumed unless it
// commits.
//
// A closure body can never begin with `name :`, which is what keeps the two readings
// apart, and it is why this may run inside a header where a `{` otherwise opens the
// body (§3.11): `if x == {a: 1} { … }` needs no parentheses.
// A line break right after `{` is never a token — §3.10 suppresses it, `LBRACE` being in
// the continuation set — so the scan reads the first real token at p.pos+1 and needs no
// newline handling of its own. That is what lets braceDictHere use the same three shapes
// from p.pos, and what makes `f {` + newline + `a: 1` reach the §5.6 fix-it.
func (p *parser) braceDict() (ast.Expr, bool) {
	if i := p.pos + 1; p.toks[i].Kind != token.RBRACE && !p.dictFollowsAt(i) {
		return nil, false
	}
	lb := p.advance().Pos
	saved := p.push()
	defer p.pop(saved)
	if p.kind() == token.RBRACE {
		rb := p.advance()
		return &ast.DictLit{Lbrack: lb, Rbrack: rb.End}, true
	}
	return p.parseDictBody(lb), true
}

// braceDictHere reports a `{a: 1}` written where §3.11 has already spoken for the brace
// — after a call, where `{` is the trailing closure, and in body position, where `{`
// opens the body. Operand position is the only place a brace dict is read (braceDict),
// so both of those stay decidable without the parser carrying any state. The braces are
// skipped whole so that nothing inside them can cascade.
func (p *parser) braceDictHere(lb token.Token, msg string, args ...any) (ast.Expr, bool) {
	if !p.dictFollowsAt(p.pos) {
		return nil, false
	}
	p.errorAt(lb.Pos, msg, args...)
	end := p.skipBalanced(p.pos-1, token.LBRACE, token.RBRACE)
	stop := p.toks[end-1].End
	p.pos = end
	return &ast.DictLit{Lbrack: lb.Pos, Rbrack: stop}, true
}

// parseParams reads a parenthesised parameter list (D14). Defaults are expressions and a
// `*rest` parameter may only be last (§4).
func (p *parser) parseParams() []ast.Param {
	p.expect(token.LPAREN, "parameter list")
	saved := p.push()
	var params []ast.Param
	for {
		p.skipNewlines()
		if p.kind() == token.RPAREN || p.kind() == token.EOF {
			break
		}
		rest := p.accept(token.STAR)
		t := p.cur()
		if t.Kind != token.IDENT {
			p.errorAt(t.Pos, "expected a parameter name, found %s", describe(t))
			break
		}
		p.advance()
		prm := ast.Param{Name: t.Value, Rest: rest, NamePos: t.Pos, Slot: -1}
		if p.accept(token.COLON) {
			p.parseContract(&prm)
		}
		if p.accept(token.ASSIGN) {
			prm.Default = p.parseExpr()
		}
		if n := len(params); n > 0 && params[n-1].Rest {
			p.errorAt(params[n-1].NamePos, "a rest parameter must be last")
		}
		params = append(params, prm)
		p.skipNewlines()
		if !p.accept(token.COMMA) {
			break
		}
	}
	p.skipNewlines()
	p.pop(saved)
	p.expect(token.RPAREN, "parameter list")
	return params
}

// parseContract reads the kind after a parameter's `:` (RFC 0010): one name and an
// optional `?` that admits nil. The name is any identifier here — which names are kinds,
// records and enums is the run's to say, because a record may be declared anywhere in
// the program or by a module. A keyword is refused by name, since `fn` (for `function`)
// and `nil` are the two a writer will reach for.
func (p *parser) parseContract(prm *ast.Param) {
	t := p.cur()
	switch {
	case t.Kind == token.IDENT:
		p.advance()
		prm.Contract, prm.ContractPos = t.Value, t.Pos
		prm.Nilable = p.accept(token.QUESTION)
	case t.Kind == token.KW_FN:
		p.errorAt(t.Pos, "a contract names a kind as 'type' spells it: write '%s: function'", prm.Name)
		p.advance()
		p.accept(token.QUESTION)
	case t.Kind == token.KW_NIL:
		p.errorAt(t.Pos, "'nil' is not a contract; a trailing '?' admits nil: '%s: int?'", prm.Name)
		p.advance()
		p.accept(token.QUESTION)
	default:
		p.errorAt(t.Pos, "expected a type name after '%s:', found %s", prm.Name, describe(t))
	}
}

// arrowFollows reports whether the '(' at i is followed by its match and a `->` — the
// arrow form of §4.1, whatever comes after the arrow. It is the closure's own
// parameter-list lookahead (§4.1) read from an index instead of from the cursor.
func (p *parser) arrowFollows(i int) bool {
	if p.kindAt(i) != token.LPAREN {
		return false
	}
	return p.kindAt(p.skipBalanced(i, token.LPAREN, token.RPAREN)) == token.ARROW
}

// arrowFnFollows is arrowFollows plus the brace: the complete form, `(params) -> {`. Body
// position asks for this one, because a `(…) -> ` without a brace there is the parameter
// list a body may not have and keeps its own diagnostic.
func (p *parser) arrowFnFollows(i int) bool {
	return p.arrowFollows(i) && p.kindAt(p.skipBalanced(i, token.LPAREN, token.RPAREN)+1) == token.LBRACE
}

// parseArrowFn reads `(params) -> { body }`. It builds the node an anonymous `fn` builds,
// because it is that same function with the keyword left out: the parameters are outside
// the braces, so the braces are a body and not a value (§4.1).
//
// A body that is not braced is §5.6: the braceless arrow is the closure's spelling, and
// naming both replacements is more use than "unexpected '->'". The expression is read as
// the body anyway, so one mistake stays one diagnostic (§17).
func (p *parser) parseArrowFn() ast.Expr {
	start := p.cur().Pos
	params := p.parseParams()
	arrow := p.expect(token.ARROW, "arrow function")
	if p.kind() != token.LBRACE {
		p.errorAt(arrow.Pos, "an arrow function's body is braced: (x) -> { x * 2 }, or write the closure { (x) -> x * 2 }")
		x := p.parseExpr()
		return &ast.FnDecl{Params: params, Body: exprBlock(x), Kw: start, Stop: x.End()}
	}
	body := p.parseBody("function body")
	return &ast.FnDecl{Params: params, Body: body, Kw: start, Stop: body.Stop}
}

// parseFn reads `fn [name](params) { body }`. Both forms yield the FnDecl node, which is
// both a statement and an expression (§6.1). The anonymous form is that node with an
// empty Name: a value and nothing else, so it is neither hoisted nor bound, and it is a
// function rather than a closure in the two ways that matter (§7.7) — its arity is
// checked, and a `return` inside it returns from it.
func (p *parser) parseFn() *ast.FnDecl {
	kw := p.advance().Pos
	name := ""
	var namePos token.Pos
	switch {
	case p.kind() == token.IDENT:
		t := p.advance()
		name, namePos = t.Value, t.Pos
	case p.kind() != token.LPAREN:
		p.errorAt(p.cur().Pos, "expected a function name or '(' after 'fn', found %s", describe(p.cur()))
	}
	var params []ast.Param
	if p.kind() == token.LPAREN {
		params = p.parseParams()
	} else {
		p.errorAt(p.cur().Pos, "expected '(' in parameter list, found %s", describe(p.cur()))
	}
	body := p.parseBody("function body")
	return &ast.FnDecl{Name: name, NamePos: namePos, Params: params, Body: body, Kw: kw, Stop: body.Stop}
}

// ---------------------------------------------------------------------------
// Control flow (§4) — every construct is an expression
// ---------------------------------------------------------------------------

// parseHeaderExpr parses the condition of a control-flow construct with the header
// counter raised, so that a `{` at bracket depth zero ends the header (§3.11).
func (p *parser) parseHeaderExpr() ast.Expr {
	p.header++
	e := p.parseExpr()
	p.header--
	return e
}

func (p *parser) parseIf() *ast.IfExpr {
	kw := p.advance().Pos
	cond := p.parseHeaderExpr()
	node := &ast.IfExpr{Cond: cond, Kw: kw}
	node.Then = p.parseBody("if body")
	node.Stop = node.Then.Stop
	if p.kind() != token.KW_ELSE {
		p.elseAt = p.pos + 1
		return node
	}
	p.advance()
	if p.kind() == token.KW_IF { // §6.2: `else if` is a nested IfExpr in Else
		nested := p.parseIf()
		node.Else, node.Stop = nested, nested.End()
		return node
	}
	els := p.parseBody("else body")
	node.Else, node.Stop = els, els.Stop
	return node
}

func (p *parser) parseWhile() ast.Expr {
	kw := p.advance().Pos
	label, labelPos := p.parseLabel()
	cond := p.parseHeaderExpr()
	body := p.parseBody("while body")
	return &ast.WhileExpr{Cond: cond, Body: body, Kw: kw, Stop: body.Stop, Label: label, LabelPos: labelPos}
}

// parseLabel reads the `@name` the lexer glued to a `for` or `while` (RFC 0007), and
// gives "" when the loop has none.
func (p *parser) parseLabel() (string, token.Pos) {
	if p.kind() != token.LABEL {
		return "", token.Pos{}
	}
	t := p.advance()
	return t.Value, t.Pos
}

// startsPattern reports whether the token under the cursor can open a pattern: `[` for
// an array pattern, `{` for a dict pattern (RFC 0002).
func (p *parser) startsPattern() bool {
	k := p.kind()
	return k == token.LBRACKET || k == token.LBRACE
}

// startsShape is startsPattern for the positions a record shape may stand in too — a
// `match` arm and an element of a pattern: `Money {amount}` (RFC 0002).
func (p *parser) startsShape() bool {
	return p.startsPattern() || p.recordShapeAt(p.pos) || p.qualifiedShapeAt(p.pos)
}

// qualifiedShapeAt is recordShapeAt for a record another module exports,
// `money.Money {amount}` (RFC 0003): a name, a '.', and a record shape. The '.' must not be
// `?.`, which has no shape to ask about.
func (p *parser) qualifiedShapeAt(i int) bool {
	return p.kindAt(i) == token.IDENT && p.kindAt(i+1) == token.DOT && p.recordShapeAt(i+2)
}

// recordShapeAt reports whether a name at i, followed by a brace, has the shape of a
// record pattern rather than only of a call with a trailing closure: the brace is empty
// or holds a dict pattern — `{}`, `{x}`, `{**…}`, a key followed by ':' or ',', a string
// key followed by ':'. Every other brace there is a closure, `choose { (x) -> x }`, and
// stays one; of these, only `{}` and `{x}` read as a closure too, which the compile pass
// settles by what the name is (DictPattern.Alt).
func (p *parser) recordShapeAt(i int) bool {
	if p.kindAt(i) != token.IDENT || p.kindAt(i+1) != token.LBRACE {
		return false
	}
	j := i + 2
	for p.kindAt(j) == token.NEWLINE {
		j++
	}
	switch p.kindAt(j) {
	case token.RBRACE, token.POW:
		return true
	case token.IDENT:
		j++
		for p.kindAt(j) == token.NEWLINE {
			j++
		}
		k := p.kindAt(j)
		return k == token.RBRACE || k == token.COMMA || k == token.COLON
	case token.STR_BEGIN:
		return p.kindAt(p.skipString(j)) == token.COLON
	}
	return false
}

// closureShaped reports whether the brace at i is one a trailing closure also has: `{}` or
// `{x}`, across line breaks, and nothing else — `{x,}` is not, and stays the error it is
// when the name is not a record.
func (p *parser) closureShaped(i int) bool {
	j := i + 1
	skip := func() {
		for p.kindAt(j) == token.NEWLINE {
			j++
		}
	}
	skip()
	if p.kindAt(j) == token.IDENT {
		j++
		skip()
	}
	return p.kindAt(j) == token.RBRACE
}

// parseRecordPattern reads `Name {…}` in pattern position (RFC 0002). For the two shapes a
// trailing closure also has — `Name {}` and `Name {x}` — it keeps that reading beside the
// pattern, built as attachClosure builds it, so a name that turns out not to be a record
// means exactly what it meant before.
func (p *parser) parseRecordPattern() ast.Expr {
	t := p.advance()
	name := &ast.Ident{Name: t.Value, Slot: -1, Start: t.Pos, Stop: t.End}
	closure := p.closureShaped(p.pos)
	pat := p.parseDictPattern().(*ast.DictPattern)
	pat.Record = name
	if !closure {
		return pat
	}
	body := &ast.BlockStmt{Start: pat.Lbrace, Stop: pat.Rbrace}
	if len(pat.Entries) == 1 {
		en := pat.Entries[0]
		id := &ast.Ident{Name: en.Key, Slot: -1, Start: en.KeyPos, Stop: en.KeyEnd}
		body.Stmts = []ast.Stmt{&ast.ExprStmt{X: id}}
	}
	fn := &ast.Ident{Name: t.Value, Slot: -1, Start: t.Pos, Stop: t.End}
	fl := &ast.FuncLit{
		Params:     []ast.Param{{Name: "it", NamePos: pat.Lbrace, Slot: -1}},
		Body:       body,
		ImplicitIt: true,
		Start:      pat.Lbrace,
		Stop:       pat.Stop,
	}
	pat.Alt = &ast.CallExpr{Fn: fn, Args: []ast.Expr{fl}, Lparen: fn.Pos(), Stop: fl.End()}
	return pat
}

// parseQualifiedRecordPattern reads `mod.Name {…}` in pattern position (RFC 0003). Its
// call reading, for the shapes a trailing closure also has, is the method call the same
// tokens make outside a pattern, `mod.Name { it }`, which is what the compile pass puts
// back when the module exports no record of that name.
func (p *parser) parseQualifiedRecordPattern() ast.Expr {
	m := p.advance()
	p.advance() // '.'
	t := p.cur()
	mod := &ast.Ident{Name: m.Value, Slot: -1, Start: m.Pos, Stop: m.End}
	pat := p.parseRecordPattern().(*ast.DictPattern)
	pat.Module = mod
	if call, ok := pat.Alt.(*ast.CallExpr); ok {
		recv := &ast.Ident{Name: m.Value, Slot: -1, Start: m.Pos, Stop: m.End}
		pat.Alt = &ast.MethodCall{Recv: recv, Name: t.Value, Args: call.Args, NamePos: t.Pos, Stop: call.Stop}
	}
	return pat
}

// closeOf is the index just past the bracket that closes the one opened at i, read over
// tokens alone: a string is skipped whole, so a brace inside `"${…}"` never counts.
func (p *parser) closeOf(i int) int {
	depth := 0
	for ; i < len(p.toks); i++ {
		switch p.toks[i].Kind {
		case token.LPAREN, token.LBRACKET, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			depth--
			if depth == 0 {
				return i + 1
			}
		case token.STR_BEGIN:
			i = p.skipString(i) - 1
		case token.EOF:
			return i
		}
	}
	return i
}

// isElement reports whether the bracket opened at i is a whole element of the pattern
// being read: what follows its close ends the element. That is the line between a
// pattern and an operand that merely starts with a bracket — `{a: 1}.len -> …` and
// `{a: 1} in xs -> …` compare what they always compared, while `{a: 1} -> …` asks for a
// key (RFC 0002). The `in` of a `for` header is parseForTarget's to read.
func (p *parser) isElement(i int) bool {
	switch k := p.kindAt(p.closeOf(i)); k {
	case token.COMMA, token.RBRACKET, token.RBRACE, token.ARROW, token.KW_IF:
		return true
	default:
		return token.IsAssignOp(k)
	}
}

// parseDictPattern reads `{ entry, … }` in pattern position (RFC 0002). Whether a value
// position binds, compares or nests is the owner's to decide — targetDict for the left of
// `=`, matchDict for an arm — so this reads the one grammar both share:
//
//	{name}            the value under "name", into name
//	{name: where}     the value under "name", wherever `where` says
//	{"a-b": where}    a key that is not a word
//	{age: in 18..65}  membership, in an arm
//	{**rest}          the entries no other key names, as a new dict; last
func (p *parser) parseDictPattern() ast.Expr {
	lb := p.advance()
	saved := p.push()
	pat := &ast.DictPattern{Lbrace: lb.Pos}
	seen := map[string]bool{}
	for {
		p.skipNewlines()
		if p.kind() == token.RBRACE || p.kind() == token.EOF {
			break
		}
		if pat.HasRest {
			p.errorAt(p.cur().Pos, "'**' collects the entries no key names, so it comes last in a dict pattern")
		}
		if p.kind() == token.POW {
			star := p.advance()
			if pat.HasRest {
				p.errorAt(star.Pos, "a pattern takes one rest element")
			}
			pat.HasRest = true
			if t := p.cur(); t.Kind == token.IDENT {
				p.advance()
				pat.Rest = &ast.Ident{Name: t.Value, Slot: -1, Start: t.Pos, Stop: t.End}
			}
		} else if en, ok := p.parseDictPatternEntry(); ok {
			if seen[en.Key] {
				p.errorAt(en.KeyPos, "key %q is named twice in this pattern", en.Key)
			}
			seen[en.Key] = true
			pat.Entries = append(pat.Entries, en)
		} else {
			p.sync([]token.Kind{token.COMMA, token.RBRACE})
		}
		p.skipNewlines()
		if !p.accept(token.COMMA) {
			break
		}
	}
	p.skipNewlines()
	p.pop(saved)
	rb := p.expect(token.RBRACE, "dict pattern")
	pat.Rbrace, pat.Stop = rb.Pos, rb.End
	return pat
}

// parseDictPatternEntry reads one `key` or `key: value` of a dict pattern. A key is a
// word or a plain string: a pattern names the keys it takes, so a key computed at run
// time has no place in it.
func (p *parser) parseDictPatternEntry() (ast.DictPatternEntry, bool) {
	t := p.cur()
	en := ast.DictPatternEntry{KeyPos: t.Pos}
	switch t.Kind {
	case token.IDENT:
		p.advance()
		en.Key, en.KeyEnd = t.Value, t.End
		if p.kind() != token.COLON {
			// `{name}` is `{name: name}`.
			en.Short = true
			en.Value = &ast.Ident{Name: t.Value, Slot: -1, Start: t.Pos, Stop: t.End}
			return en, true
		}
	case token.STR_BEGIN:
		lit, ok := p.parseStrLit().(*ast.StrLit)
		if !ok || !lit.IsConst() {
			p.errorAt(t.Pos, "a key in a pattern is a name or a plain string, not an interpolation")
			return en, false
		}
		en.Key, en.KeyEnd = lit.ConstText(), lit.Stop
		if p.kind() != token.COLON {
			p.errorAt(p.cur().Pos, "a string key in a pattern needs ':' and where its value goes: {%q: v}", en.Key)
			return en, false
		}
	default:
		p.errorAt(t.Pos, "expected a key in a dict pattern, found %s: a key is a name or a plain string", describe(t))
		return en, false
	}
	p.advance() // ':'
	p.skipNewlines()
	if p.accept(token.KW_IN) {
		en.In = true
		en.Value = p.parseTernary()
		return en, true
	}
	p.patNext = p.startsShape()
	en.Value = p.parseTernary()
	return en, true
}

// targetDict checks a dict pattern on the left of `=` (RFC 0002). Every value position is
// a target — a name, a $var, an index or a nested pattern — because assignment binds; a
// comparison is what a `match` arm is for.
func (p *parser) targetDict(pat *ast.DictPattern) *ast.DictPattern {
	if pat.Record != nil {
		p.errorAt(pat.Pos(), "a record shape is a match pattern; a destructuring takes a record apart as a dict: {…} = %s", "m")
	}
	if len(pat.Entries) == 0 && !pat.HasRest {
		p.errorAt(pat.Lbrace, "an empty dict pattern binds nothing")
	}
	if pat.HasRest && pat.Rest == nil {
		p.errorAt(pat.Lbrace, "a rest element in a destructuring is '**' and a name: write **rest")
	}
	for i := range pat.Entries {
		en := &pat.Entries[i]
		if en.In {
			p.errorAt(en.Value.Pos(), "'in' tests membership, which belongs in a match arm; a destructuring binds")
			continue
		}
		en.Value = p.fieldTarget(en.Value)
		switch t := en.Value.(type) {
		case *ast.Ident, *ast.GlobalVar, *ast.IndexExpr, *ast.FieldExpr:
		case *ast.ArrayLit:
			en.Value = p.targetPattern(t)
		case *ast.DictPattern:
			en.Value = p.targetDict(t)
		default:
			p.errorAt(en.Value.Pos(), "a destructuring target binds, so the value of '%s' goes to a name, a $var, an index, a record field or a nested pattern; comparing belongs in a match arm", en.Key)
		}
	}
	return pat
}

// matchDict converts the nested patterns of a dict pattern in a `match` arm. A bare name
// binds, `[ … ]` and `{ … }` recurse, and any other value is compared as an arm pattern
// is (§5.3), which is the rule matchPattern applies to an array.
func (p *parser) matchDict(pat *ast.DictPattern) *ast.DictPattern {
	for i := range pat.Entries {
		en := &pat.Entries[i]
		if en.In {
			continue
		}
		switch t := en.Value.(type) {
		case *ast.ArrayLit:
			en.Value = p.matchPattern(t)
		case *ast.DictPattern:
			en.Value = p.matchDict(t)
		}
	}
	return pat
}

func (p *parser) parseFor() ast.Expr {
	kw := p.advance().Pos
	node := &ast.ForExpr{Kw: kw}
	node.Label, node.LabelPos = p.parseLabel()
	node.KeyPos = p.cur().Pos
	node.KeyVar, node.KeyPat = p.parseForTarget("a loop variable")
	if node.KeyVar == "" {
		node.KeyPos = token.Pos{}
	}
	if p.accept(token.COMMA) {
		node.ValPos = p.cur().Pos
		node.ValVar, node.ValPat = p.parseForTarget("a second loop variable")
		if node.ValVar == "" {
			node.ValPos = token.Pos{}
		}
	}
	p.expect(token.KW_IN, "for loop")
	node.Iter = p.parseHeaderExpr()
	node.Body = p.parseBody("for body")
	node.Stop = node.Body.Stop
	return node
}

// parseForTarget reads one loop variable: a name, or a pattern that takes each item
// apart (RFC 0002) — `for [id, row] in pairs`, `for {name} in users`. Exactly one of
// the two results is set when the header is well formed.
func (p *parser) parseForTarget(what string) (string, ast.Expr) {
	t := p.cur()
	switch {
	case t.Kind == token.IDENT:
		p.advance()
		return t.Value, nil
	case p.startsPattern():
		// The header's own `in` or `,` ends the pattern, so it is read here rather than
		// through isElement, which leaves `in` to an operand everywhere else.
		if k := p.kindAt(p.closeOf(p.pos)); k != token.KW_IN && k != token.COMMA {
			break
		}
		if t.Kind == token.LBRACE {
			return "", p.loopPattern(p.parseDictPattern())
		}
		return "", p.loopPattern(p.parseCollection(true))
	}
	p.errorAt(t.Pos, "expected %s, found %s", what, describe(t))
	return "", nil
}

// loopPattern converts the pattern of a `for` header. It is a destructuring target, but
// one that binds fresh names for each iteration, so it holds names, rests and nested
// patterns only: writing an item into `$g` or `xs[0]` on every turn is what the body is
// for.
func (p *parser) loopPattern(x ast.Expr) ast.Expr {
	var pat ast.Expr
	switch t := x.(type) {
	case *ast.ArrayLit:
		pat = p.targetPattern(t)
	case *ast.DictPattern:
		pat = p.targetDict(t)
	default:
		p.errorAt(x.Pos(), "expected a loop variable: a name, [ … ] or { … }")
		return nil
	}
	ast.Walk(pat, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.GlobalVar, *ast.IndexExpr, *ast.FieldExpr:
			p.errorAt(n.Pos(), "a loop pattern binds names: a $var, an index or a field is written in the body")
			return false
		}
		return true
	})
	return pat
}

// parseMatch reads §5.2–§5.5. The subject is optional (§5.4); arms are separated by a
// newline or `;`, which is what lets a whole `match` fit on one line.
func (p *parser) parseMatch() ast.Expr {
	kw := p.advance().Pos
	node := &ast.MatchExpr{Kw: kw}
	if p.kind() != token.LBRACE {
		node.Subject = p.parseHeaderExpr()
	}
	lb := p.expect(token.LBRACE, "match")
	saved := p.push()
	p.skipSeps()
	for p.kind() != token.RBRACE && p.kind() != token.EOF {
		before := p.pos
		node.Arms = append(node.Arms, p.parseMatchArm())
		if p.pos == before {
			p.advance()
		}
		switch p.kind() {
		case token.SEMI, token.NEWLINE:
			p.skipSeps()
		case token.RBRACE, token.EOF:
		case token.KW_ELSE:
			// §3.10 drops the newline in front of `else` so that a hanging `else`
			// works, which leaves the last arm of a multi-line `match` with no
			// separator in front of it. It needs none: `else` can only start an arm.
		default:
			p.errorAt(p.cur().Pos, "expected a newline or ';' between match arms, found %s", describe(p.cur()))
			p.sync([]token.Kind{token.RBRACE})
			p.skipSeps()
		}
	}
	p.pop(saved)
	rb := p.expect(token.RBRACE, "match")
	node.Stop = rb.End
	if lb.Kind == token.LBRACE && len(node.Arms) == 0 {
		p.errorAt(rb.Pos, "a match needs at least one arm")
	}
	for i := range node.Arms {
		if node.Arms[i].Kind == ast.ArmElse && i != len(node.Arms)-1 {
			p.errorAt(node.Arms[i].Pos, "'else' must be the last arm of a match")
		}
		// Without a subject every pattern is a condition (§5.4), and there is nothing
		// for an array pattern to take apart.
		if node.Arms[i].Kind == ast.ArmArray && node.Subject == nil {
			p.errorAt(node.Arms[i].Pos, "an array pattern needs a subject: match xs { [a, b] -> … }")
		}
		if node.Arms[i].Kind == ast.ArmDict && node.Subject == nil {
			p.errorAt(node.Arms[i].Pos, "a dict pattern needs a subject: match d { {kind: k} -> … }")
		}
	}
	return node
}

// parseMatchArm reads one arm (§5.3). Several patterns separated by `,` mean "or"; a
// trailing `if` is an additional "and"; `in` and a leading `if` set the arm's kind.
func (p *parser) parseMatchArm() ast.MatchArm {
	arm := ast.MatchArm{Pos: p.cur().Pos}
	if p.kind() == token.KW_ELSE {
		p.advance()
		arm.Kind = ast.ArmElse
		arm.Body = p.parseArmBody()
		return arm
	}
	for first := true; ; first = false {
		kind := ast.ArmValue
		switch p.kind() {
		case token.KW_IN:
			p.advance()
			kind = ast.ArmIn
		case token.KW_IF:
			p.advance()
			kind = ast.ArmGuard
		}
		if first {
			arm.Kind = kind
		} else if kind != arm.Kind {
			p.errorAt(p.cur().Pos, "every pattern in one arm must use the same form")
		}
		p.patNext = kind == ast.ArmValue && p.startsShape()
		arm.Pats = append(arm.Pats, p.armExpr())
		if !p.accept(token.COMMA) {
			break
		}
		p.skipNewlines()
	}
	p.armArrayPattern(&arm)
	if p.accept(token.KW_IF) {
		arm.Guard = p.armExpr()
	}
	arm.Body = p.parseArmBody()
	return arm
}

// armExpr parses one pattern or guard of a `match` arm with the arm counter raised, so
// that a `->` at bracket depth zero ends it (§5.3). Without this `(1) -> { … }` — a
// parenthesised pattern with a block body — would read as the arrow function of §4.1 and
// swallow the arm.
func (p *parser) armExpr() ast.Expr {
	p.arm++
	e := p.parseExpr()
	p.arm--
	return e
}

// armArrayPattern turns `[x, y] ->` into a destructuring arm (§5.3, §8.15). This is the
// one meaning §20 kept free, and the one incompatibility of the change: an array literal
// in value position used to mean "equal to this array", and a bare name inside it now
// binds instead of being read. Element-wise comparison keeps `[1, 2] ->` meaning what it
// always did, so only patterns written with names change.
func (p *parser) armArrayPattern(arm *ast.MatchArm) {
	if arm.Kind != ast.ArmValue {
		return
	}
	found, what := -1, ""
	for i, pat := range arm.Pats {
		switch t := pat.(type) {
		case *ast.ArrayLit:
			found, what = i, "an array pattern"
		case *ast.DictPattern:
			if t.Record != nil {
				// `Name {…}` is a record shape only if Name is a record, which the
				// compile pass knows and this pass does not. The arm stays a value arm
				// until then; its nested patterns are converted now all the same.
				arm.Pats[i] = p.matchDict(t)
				continue
			}
			found, what = i, "a dict pattern"
		default:
			continue
		}
		break
	}
	if found < 0 {
		return
	}
	if len(arm.Pats) > 1 {
		// "Or" over patterns that bind different names in the same arm has no reading
		// the body could rely on, so it is refused rather than guessed at.
		p.errorAt(arm.Pats[found].Pos(), "%s must be the only pattern in its arm", what)
		return
	}
	switch t := arm.Pats[0].(type) {
	case *ast.ArrayLit:
		arm.Kind = ast.ArmArray
		arm.Pats[0] = p.matchPattern(t)
	case *ast.DictPattern:
		arm.Kind = ast.ArmDict
		arm.Pats[0] = p.matchDict(t)
	}
}

// parseArmBody reads `-> ( Expr | Closure )`. A `{ … }` here is a body, evaluated
// immediately in its own scope (§6.2), not a function value.
func (p *parser) parseArmBody() *ast.BlockStmt {
	p.expect(token.ARROW, "match arm")
	if p.kind() == token.LBRACE {
		// `->` already accepts a bare expression, so the §3.12 lookahead runs here as it
		// does in operand position: `-> {ok: true}` is the dict, and only a brace the
		// lookahead declines opens a body.
		if d, ok := p.braceDict(); ok {
			return exprBlock(d)
		}
		return p.parseBody("match arm body")
	}
	return exprBlock(p.parseExpr())
}

// ---------------------------------------------------------------------------
// §4.5 static restrictions and §5.6 ambiguity diagnostics
// ---------------------------------------------------------------------------

// checkRegexEquality is §5.6 `s == /re/` (and D5). Comparing against a regex literal is
// never what the author meant; `~` is the match operator and always returns Bool.
func (p *parser) checkRegexEquality(op token.Kind, pos token.Pos, l, r ast.Expr) {
	if !isRegexLit(l) && !isRegexLit(r) {
		return
	}
	p.errorAt(pos, "'%s' with a regex operand: use '~' to match", op.String())
}

func isRegexLit(e ast.Expr) bool { _, ok := e.(*ast.RegexLit); return ok }

// endsOperand says the current token cannot begin the right operand of a binary
// operator: a closing bracket, a separator (`,`, `;`, a ternary's `:`), the end of the
// line or file, or the `{` that closes a control-flow header (§3.11).
func (p *parser) endsOperand() bool {
	switch p.kind() {
	case token.RBRACKET, token.RPAREN, token.RBRACE, token.COMMA, token.SEMI, token.COLON, token.NEWLINE, token.EOF:
		return true
	case token.LBRACE:
		// A dict operand (§3.12) is still an operand in a header, as braceDict reads it:
		// `for i in 1..{a: 2}.len { … }` keeps its bound. An empty `{}` is the body only
		// when the statement ends after it, so `for i in 1.. { }` is the endless range
		// while `1..{}.len {` and `1..{} {` keep the dict.
		i := p.pos + 1
		if p.dictFollowsAt(i) {
			return false
		}
		if p.kindAt(i) == token.RBRACE {
			switch p.kindAt(i + 1) {
			case token.NEWLINE, token.EOF, token.SEMI, token.COLON, token.RBRACE, token.RPAREN, token.RBRACKET, token.COMMA, token.KW_ELSE:
			default:
				return false
			}
		}
		return p.header > 0
	}
	return false
}

// checkRangeTrailer is §4.5 rule 2: `0..5.map { … }` formally means `0..(5.map { … })`,
// so a numeric literal carrying a trailer on the right of a range is rejected. The
// restriction is deliberately narrow — `0..xs.len` and `0..n.abs` mean what they say.
func (p *parser) checkRangeTrailer(rng *ast.RangeExpr) {
	x, trailers := rng.Hi, 0
	for {
		switch e := x.(type) {
		case *ast.MethodCall:
			x, trailers = e.Recv, trailers+1
			continue
		case *ast.CallExpr:
			x, trailers = e.Fn, trailers+1
			continue
		case *ast.IndexExpr:
			x, trailers = e.X, trailers+1
			continue
		}
		break
	}
	if trailers == 0 {
		return
	}
	switch x.(type) {
	case *ast.IntLit, *ast.FloatLit:
		p.errorAt(rng.OpPos, "ambiguous range: write (0..5).map")
	}
}

// checkHashInterp is §5.6 `"#{x}"`. §3.2 gives `#` no meaning inside a string, so the
// Ruby spelling arrives as ordinary text and would otherwise be silently wrong.
func (p *parser) checkHashInterp(t token.Token) {
	i := strings.Index(t.Value, "#{")
	if i < 0 {
		return
	}
	pos := t.Pos
	// The text is decoded, so this column is exact unless an escape precedes the `#`;
	// that is still the right line and the closest column the token stream can give.
	n := len([]rune(t.Value[:i]))
	pos.Offset += n
	pos.Col += n
	p.errorAt(pos, `string interpolation is "${x}"`)
}

// renames is the Ruby-to-mzs method table of SPEC §19.2, minus the spellings that are
// also mzs names. The codemod and the did-you-mean diagnostics of §5.6 are driven by the
// same table, so a name the codemod missed fails loudly at publish time instead of
// silently at run time. None of these exists in the standard library — D17 forbids
// aliases — so recognising them here costs nothing.
var renames = map[string]string{
	"downcase": "lower",
	"upcase":   "upper",
	"strip":    "trim",
	"lstrip":   "trim_start",
	"rstrip":   "trim_end",
	"include":  "has",
	"has_key":  "has",
	"cover":    "has",
	"length":   "len",
	"size":     "len",
	"gsub":     "replace",
	"sub":      "replace_first",
	"scan":     "matches",
	"select":   "filter",
	"collect":  "map",
	"detect":   "find",
	"inject":   "reduce",
}

// conversions are the `to_*` spellings of §5.6, which share one message because the
// answer depends on the type the author wanted.
var conversions = map[string]bool{
	"to_s": true, "to_i": true, "to_f": true,
	"to_a": true, "to_h": true, "to_json": true,
}

func (p *parser) checkRenamedMethod(name string, pos token.Pos) {
	if conversions[name] {
		p.errorAt(pos, "undefined method; use 'str' / 'int' / 'float' / 'array' / 'dict' / 'json'")
		return
	}
	if to, ok := renames[name]; ok {
		p.errorFixAt(pos, replaceFix(pos, name, to), "undefined method '%s'; did you mean '%s'?", name, to)
	}
}

// rubyWords are the words §3.5 leaves out of the keyword table on purpose. They lex as
// identifiers and the parser turns each into the one fix-it §5.6 promises.
var rubyWords = map[string]string{
	"and":    "'and'/'or'/'not' are not mzs keywords; use '&&', '||', '!'",
	"or":     "'and'/'or'/'not' are not mzs keywords; use '&&', '||', '!'",
	"not":    "'and'/'or'/'not' are not mzs keywords; use '&&', '||', '!'",
	"do":     "'do'/'end' are not mzs keywords; use braces: if c { … }",
	"end":    "'do'/'end' are not mzs keywords; use braces: if c { … }",
	"then":   "'then' is not an mzs keyword; use braces: if c { … }",
	"elsif":  "'elsif' is not an mzs keyword; use 'else if'",
	"unless": "'unless' is not an mzs keyword; use 'if !(c)'",
	"until":  "'until' is not an mzs keyword; use 'while !(c)'",
	"loop":   "'loop' is not an mzs keyword; use 'while true { … }'",
	"def":    "'def' is not an mzs keyword; use 'fn'",
	"rescue": "'rescue' is not an mzs keyword; use 'try a else b'",
	// The words other languages spell a module dependency with. mzs has exactly one
	// (§12.8), and someone who writes another is one rename away from working code.
	"import":  "'import' is not an mzs keyword; use 'include': include lib from \"./lib.mzs\"",
	"require": "'require' is not an mzs keyword; use 'include': include lib from \"./lib.mzs\"",
	"use":     "'use' is not an mzs keyword; use 'include': include lib from \"./lib.mzs\"",
}

// rubyWordHere reports the fix-it for the current token when it is a Ruby word used
// where mzs expects a keyword. A word used as an ordinary name (`loop = 3`) is left
// alone: only the keyword shape is diagnosed.
func (p *parser) rubyWordHere() (string, bool) {
	t := p.cur()
	if t.Kind != token.IDENT {
		return "", false
	}
	msg, ok := rubyWords[t.Value]
	if !ok {
		return "", false
	}
	switch t.Value {
	case "loop":
		ok = p.peekKind(1) == token.LBRACE
	case "not", "def", "unless", "until", "elsif":
		ok = startsExpr(p.peekKind(1))
	case "import", "require", "use":
		// Only the dependency shape: `use = 3` and `require("x")` are ordinary code.
		ok = p.peekKind(1) == token.IDENT || p.peekKind(1) == token.STR_BEGIN
	}
	return msg, ok
}

// rubyFix is the edit for the §5.6 rows a single replacement corrects. The others need
// a person: `do … end` and `then` become braces around a body, `rescue` and `import`
// change the shape of the line, and `unless`/`until` wrap a condition whose extent only
// the caller knows (reportNegatedKeyword).
func rubyFix(t token.Token) *Fix {
	to, ok := map[string]string{
		"and":   "&&",
		"or":    "||",
		"not":   "!",
		"elsif": "else if",
		"def":   "fn",
		"loop":  "while true",
	}[t.Value]
	if !ok {
		return nil
	}
	return replaceFix(t.Pos, t.Value, to)
}

// rubyFixHere is rubyFix for the Ruby word under the cursor, offered only where the
// edit makes code that parses. dangling says the word follows a complete statement on
// its line; otherwise it starts an expression.
//   - `and`/`or` are infix: after a statement they join it (`a && b`), but nothing can
//     start with `&&`.
//   - `not`, `def` and `loop` start something: `!x`, `fn f`, `while true {`. After a
//     statement, `a ! b` or a trailing `fn` would still not parse.
//   - `elsif` continues an `if` that ended without an `else`, on its line or the next
//     (`} else if c {`), and nothing else.
//
// endsInValue reports whether a statement ends in an expression an infix operator could
// continue: `x = 1 and y` becomes `x = 1 && y`, but `include m and y`, `fn f() {} and y`,
// `record P(x) and y`, a bare `return`, `break` or `next` take no operand after them, and
// `&&` there would still not parse.
func endsInValue(s ast.Stmt) bool {
	switch s := s.(type) {
	case nil, *ast.IncludeDecl, *ast.FnDecl, *ast.RecordDecl, *ast.EnumDecl:
		return false
	case *ast.ExportDecl:
		return s.Decl != nil && endsInValue(s.Decl)
	case *ast.ConstDecl:
		return true
	case *ast.ReturnStmt:
		return s.X != nil
	case *ast.BreakStmt:
		return s.X != nil
	case *ast.NextStmt:
		return s.X != nil
	}
	return true
}

func (p *parser) rubyFixHere(dangling bool) *Fix {
	t := p.cur()
	switch t.Value {
	case "and", "or":
		if !dangling {
			return nil
		}
	case "not", "def", "loop":
		if dangling {
			return nil
		}
	case "elsif":
		if !p.continuesIf() {
			return nil
		}
	}
	return rubyFix(t)
}

// continuesIf reports whether the cursor stands where an `else` of the last `if` could:
// right after it, or after nothing but line breaks.
func (p *parser) continuesIf() bool {
	if p.elseAt == 0 || p.elseAt-1 > p.pos {
		return false
	}
	for _, t := range p.toks[p.elseAt-1 : p.pos] {
		if t.Kind != token.NEWLINE {
			return false
		}
	}
	return true
}

// reportNegatedKeyword reports `unless c` or `until c` with the fix-it that wraps the
// condition: `if !(c)`, `while !(c)`. errsBefore is how many errors there were before
// the condition was parsed. A condition that itself failed to parse has no extent worth
// wrapping, so its message comes without the edits; it is still placed ahead of the
// condition's own errors, where the keyword is.
func (p *parser) reportNegatedKeyword(kw token.Token, to string, cond ast.Expr, errsBefore int, msg string) {
	var fix *Fix
	// The condition ends where its last token does. A node's End is not that for every
	// expression: a braced one (`if … { } else { }`, a closure) ends at its `}`, not after
	// it, and the `)` must go after.
	var end token.Pos
	if p.pos > 0 {
		end = p.toks[p.pos-1].End
	}
	if len(p.errs) == errsBefore && cond != nil && cond.Pos().IsValid() && end.IsValid() && cond.Pos().Offset < end.Offset {
		fix = &Fix{
			Title: "Replace with '" + to + " !(…)'",
			Edits: []Edit{
				{At: kw.Pos, Old: kw.Value, New: to},
				{At: cond.Pos(), New: "!("},
				{At: end, New: ")"},
			},
		}
	}
	e := &Error{File: p.file, Msg: msg, Pos: kw.Pos, Fix: fix}
	p.errs = append(p.errs[:errsBefore], append([]*Error{e}, p.errs[errsBefore:]...)...)
	if len(p.errs) >= MaxErrors {
		panic(errAbort)
	}
}

// parseRubyWord handles a Ruby keyword in expression position: it reports the §5.6
// fix-it and then parses the construct the author meant, so one paste of Ruby costs one
// diagnostic rather than a cascade.
func (p *parser) parseRubyWord() (ast.Expr, bool) {
	msg, ok := p.rubyWordHere()
	if !ok {
		return nil, false
	}
	t := p.cur()
	switch t.Value {
	case "unless", "until":
		// Reported below, once the condition's extent is known: the fix wraps it.
	default:
		p.errorFixAt(t.Pos, p.rubyFixHere(false), "%s", msg)
	}
	switch t.Value {
	case "not":
		p.advance()
		return &ast.UnaryExpr{Op: token.BANG, X: p.parseUnary(), OpPos: t.Pos}, true
	case "unless", "elsif":
		p.advance()
		n := len(p.errs)
		cond := p.parseHeaderExpr()
		if t.Value == "unless" {
			p.reportNegatedKeyword(t, "if", cond, n, msg)
		}
		body := p.parseBody("if body")
		return &ast.IfExpr{Cond: cond, Then: body, Kw: t.Pos, Stop: body.Stop}, true
	case "until":
		p.advance()
		n := len(p.errs)
		cond := p.parseHeaderExpr()
		p.reportNegatedKeyword(t, "while", cond, n, msg)
		body := p.parseBody("while body")
		return &ast.WhileExpr{Cond: cond, Body: body, Kw: t.Pos, Stop: body.Stop}, true
	case "loop":
		p.advance()
		body := p.parseBody("while body")
		return &ast.WhileExpr{
			Cond: &ast.BoolLit{Value: true, Start: t.Pos, Stop: t.End},
			Body: body, Kw: t.Pos, Stop: body.Stop,
		}, true
	case "def":
		p.advance()
		name := ""
		var namePos token.Pos
		if p.kind() == token.IDENT {
			nt := p.advance()
			name, namePos = nt.Value, nt.Pos
		}
		var params []ast.Param
		if p.kind() == token.LPAREN {
			params = p.parseParams()
		}
		body := p.parseBody("function body")
		return &ast.FnDecl{Name: name, NamePos: namePos, Params: params, Body: body, Kw: t.Pos, Stop: body.Stop}, true
	}
	p.advance()
	return &ast.NilLit{Start: t.Pos, Stop: t.End}, true
}

// recoverDoEnd swallows a Ruby `do … end` body after its fix-it has been reported, so
// the tokens inside it produce no further diagnostics.
func (p *parser) recoverDoEnd() *ast.BlockStmt {
	start := p.cur().Pos
	for {
		t := p.cur()
		if t.Kind == token.EOF {
			return &ast.BlockStmt{Start: start, Stop: t.Pos}
		}
		p.advance()
		if t.Kind == token.IDENT && t.Value == "end" {
			return &ast.BlockStmt{Start: start, Stop: t.End}
		}
	}
}

// namedLabel is how a diagnostic points at a named argument: `name = …`, or `**…` for a
// spread, which has no name of its own.
func namedLabel(a ast.NamedArg) string {
	if a.Spread {
		return "**…"
	}
	return a.Name + " = …"
}
