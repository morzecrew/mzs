package lsp

import (
	"strings"

	"mzs/internal/apidoc"
	"mzs/internal/doccomment"
	"mzs/internal/lexer"
	"mzs/internal/parser"
	"mzs/internal/token"
)

// signatureAt answers `textDocument/signatureHelp`: the parameters of the call the
// cursor is inside, with the one being typed marked (RFC 0019 §5). It works on the text
// before the cursor, which is all a call being typed has, and it answers false where
// there is no call, or no signature the server knows for it.
func signatureAt(d *document, p position) (signatureHelp, bool) {
	c, ok := enclosingCall(d.text[:d.offset(p)])
	if !ok {
		return signatureHelp{}, false
	}
	sig, ok := signatureFor(d, c, d.offset(p))
	if !ok {
		return signatureHelp{}, false
	}
	active := c.arg
	if c.method && sig.ufcs {
		// `xs.f(1)` is `f(xs, 1)` (§4.3): the receiver takes the first parameter.
		active++
	}
	if c.named != "" {
		for i, param := range sig.info.Parameters {
			if paramName(param.Label) == c.named {
				active = i
				break
			}
		}
	}
	if n := len(sig.info.Parameters); n > 0 && active >= n && strings.HasPrefix(sig.info.Parameters[n-1].Label, "*") {
		// Everything past a `*rest` lands in it.
		active = n - 1
	}
	return signatureHelp{Signatures: []signatureInformation{sig.info}, ActiveParameter: active}, true
}

// call is the call the cursor is inside: its name, the receiver it is a method of, and
// which argument the cursor is in — by position, or by name for `f(x = …)`.
type call struct {
	name   string
	recv   string // the bare name in front of the `.`, or ""
	method bool   // written with a `.`
	arg    int
	named  string
}

// enclosingCall finds the innermost unclosed `name(` in src, which is the text up to the
// cursor. It walks the tokens backwards, skipping everything bracketed and closed, and
// counting the commas of the argument list it is in.
//
// A `[` it is inside is an array argument: its commas are not the call's, so the count
// starts over at it. A `(` with no name in front groups an expression and does the same.
// A `{` ends the search: the cursor is in a block or a closure body, and a call around
// the block is not what is being typed. A `{` whose first entry is `key:` is a dict
// literal, and the search goes on past it.
// inEnumBody reports whether the name at toks[at] stands directly in the braces of an
// `enum Name {`, where `Name(` declares a variant instead of calling anything. A name
// inside an open `(` or `[` — a call in a field's default — is not.
func inEnumBody(toks []token.Token, at int) bool {
	depth := 0
	for j := at - 1; j >= 0; j-- {
		switch toks[j].Kind {
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			depth++
		case token.LPAREN, token.LBRACKET:
			if depth == 0 {
				return false
			}
			depth--
		case token.LBRACE:
			if depth == 0 {
				return j >= 2 && toks[j-1].Kind == token.IDENT && toks[j-2].Kind == token.IDENT && toks[j-2].Value == "enum"
			}
			depth--
		}
	}
	return false
}

func enclosingCall(src string) (call, bool) {
	// The lexer's EOF stays at the end: the scan below ignores it, and every suffix
	// handed to dictLiteral already carries the sentinel the parser's lookahead stops
	// at, so none is copied to add one.
	toks, _, _, _ := lexer.Scan("", src)
	// lastComma is the separator nearest the cursor, where the argument being typed
	// starts; -1 until one is seen.
	depth, commas, lastComma := 0, 0, -1
	for i := len(toks) - 1; i >= 0; i-- {
		switch toks[i].Kind {
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			depth++
		case token.LBRACKET, token.LPAREN:
			if depth > 0 {
				depth--
				continue
			}
			if toks[i].Kind == token.LPAREN && i > 0 && toks[i-1].Kind == token.IDENT {
				if i > 1 && (toks[i-2].Kind == token.KW_FN || toks[i-2].Kind == token.IDENT && toks[i-2].Value == "record") {
					return call{}, false // a parameter list being written, not a call
				}
				if inEnumBody(toks, i-1) {
					return call{}, false // a variant's field list being written (RFC 0005)
				}
				start := i + 1
				if lastComma >= 0 {
					start = lastComma + 1
				}
				c := call{name: toks[i-1].Value, arg: commas, named: namedArg(toks[start:])}
				if i > 1 && (toks[i-2].Kind == token.DOT || toks[i-2].Kind == token.SAFEDOT) {
					c.method = true
					if i > 2 && toks[i-3].Kind == token.IDENT {
						c.recv = toks[i-3].Value
					}
				}
				return c, true
			}
			commas, lastComma = 0, -1
		case token.LBRACE:
			if depth > 0 {
				depth--
				continue
			}
			if dictLiteral(toks[i+1:]) {
				// An argument being typed inside a dict, like inside `[`: the call is around it.
				commas, lastComma = 0, -1
				continue
			}
			return call{}, false
		case token.COMMA:
			if depth == 0 {
				if lastComma < 0 {
					lastComma = i
				}
				commas++
			}
		}
	}
	return call{}, false
}

// dictLiteral reports whether the tokens after an unclosed `{` start a dict, which the
// parser decides: `{k: `, `{"k": `, `{-1: `, `{1 -> `, `{(k): `, `{**d, `. A block or a
// closure — `{ x`, `{ (x) -> ` — is not one.
func dictLiteral(toks []token.Token) bool {
	for len(toks) > 0 && toks[0].Kind == token.NEWLINE {
		toks = toks[1:]
	}
	return parser.DictFollows(toks)
}

// namedArg reads `name =` at the start of the argument the cursor is in.
func namedArg(toks []token.Token) string {
	for len(toks) > 0 && toks[0].Kind == token.NEWLINE {
		toks = toks[1:]
	}
	if len(toks) >= 2 && toks[0].Kind == token.IDENT && toks[1].Kind == token.ASSIGN {
		return toks[0].Value
	}
	return ""
}

// signature is one answer: the signature to show, and whether a `.` call passes its
// receiver as the first parameter — true for a script function or a builtin reached by
// UFCS, false for a method, whose signature already leaves the receiver out.
type signature struct {
	info signatureInformation
	ufcs bool
}

// signatureFor looks the call up the way the program resolves it (§4.3, §8.7):
//   - `m.f(` where m is a module: the module's member. A stdlib module name counts as
//     one when nothing in the file is called f — the include may simply not be written
//     yet — or when the file includes it and the name is not bound as a value where the
//     cursor is. With a `fn sqrt` in the file, `math = 9` before the call, or a
//     parameter called math of the function the call is in, make `math.sqrt(` the
//     script's (UFCS). A call being typed has no tree, so the scopes are read from the
//     braces up to the cursor (boundAsValue).
//   - `x.f(`: a function the file declares under that name, then the method, then a
//     builtin, the last two reached by UFCS (D18).
//   - `f(`: a function the file declares, then a builtin, then a method called with its
//     receiver first (`join(xs, ",")`).
func signatureFor(d *document, c call, at int) (signature, bool) {
	a := apidoc.Load()
	var script *doccomment.Item
	enum := false
	for _, it := range fileSignatures(d) {
		if it.Name == c.name && it.Kind == doccomment.KindEnum {
			// `range(` where the file declares `enum range`: the call reaches the enum and
			// is refused (RFC 0005), so no builtin of that name answers it.
			enum = true
			continue
		}
		// A documented value (`replace = 1`) is no candidate: it has no parameters to show,
		// and a method call ignores a binding that is not a function.
		if it.Name == c.name && it.Kind != doccomment.KindValue {
			script = &it
			break
		}
	}
	if c.recv != "" {
		if items, _, ok := includedItems(d, c.recv); ok {
			for _, it := range items {
				// An enum is no candidate here either: calling one is refused (RFC 0005).
				if it.Name == c.name && it.Sig != "" && it.Kind != doccomment.KindEnum {
					return signature{info: scriptSignature(it.Sig, it.Doc)}, true
				}
			}
			return signature{}, false
		}
		if a.IsModule(c.recv) && (script == nil || includesModule(d, c.recv) && !boundAsValue(d.text[:at], c.recv)) {
			if e, ok := a.Member(c.recv, c.name); ok {
				return signature{info: stdlibSignature(c.recv+"."+c.name, e)}, true
			}
			return signature{}, false
		}
	}
	method, kinds := a.Method(c.name)
	if enum && script == nil && (!c.method || len(kinds) == 0) {
		// `range(` or `n.range(` where the file declares `enum range`: the call reaches
		// the enum and is refused (RFC 0005), so no builtin of that name answers it. A
		// real method of the name still answers `x.name(`.
		return signature{}, false
	}
	if !c.method && boundLocally(d.text[:at], c.name, script != nil) {
		// `f(` where f is a parameter, a loop variable or a local: the call runs that
		// value, whose parameters are not known here.
		return signature{}, false
	}
	if script != nil {
		return signature{info: scriptSignature(script.Sig, script.Doc), ufcs: true}, true
	}
	if c.method && len(kinds) > 0 {
		return signature{info: dotMethodSignature(c.name, method)}, true
	}
	if b, ok := a.Builtin(c.name); ok {
		return signature{info: stdlibSignature(c.name, b), ufcs: true}, true
	}
	if !c.method && len(kinds) > 0 {
		// Name the receiver after the kind whose entry is shown: Method picks the first
		// documented one, which need not be the first kind.
		kind := kinds[0]
		for _, k := range kinds {
			if !a.Methods[k][c.name].Empty() {
				kind = k
				break
			}
		}
		return signature{info: prefixMethodSignature(c.name, kind, method)}, true
	}
	return signature{}, false
}

// includesModule reports whether the file has `include name` for a built-in module.
func includesModule(d *document, name string) bool {
	toks, _, _, _ := lexer.Scan(d.name(), d.text)
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].Kind == token.KW_INCLUDE && toks[i+1].Kind == token.IDENT && toks[i+1].Value == name &&
			(i+2 >= len(toks) || toks[i+2].Kind != token.IDENT || toks[i+2].Value != "from") {
			return true
		}
	}
	return false
}

// boundAsValue reports whether name is bound as a value where src, the text up to the
// cursor, ends: by an assignment, as a parameter of a `fn` or a closure, or as a `for`
// variable, in a scope still open there. Scopes are the braces: a fn's parameters live in
// its body, a closure's in its braces, a loop variable in the loop's body, and an
// assignment in the braces it is written in (the file, at the top). A parameter of an
// unrelated function does not make `math.sqrt(` at the top level the script's.
func boundAsValue(src, name string) bool {
	file, local := bindings(src, name, false)
	return file || local
}

// boundLocally is boundAsValue less the file's own scope: a parameter, a loop variable
// or an assignment inside braces. A bare `f(` inside `fn g(f) { … }` calls the
// parameter, not the top-level `fn f`.
func boundLocally(src, name string, hoisted bool) bool {
	_, local := bindings(src, name, hoisted)
	return local
}

// bindings reads the value bindings of name open where src ends, in the file's scope
// and in the brace scopes inside it. hoisted says a top-level `fn name` exists, so an
// assignment to name anywhere writes that binding instead of making a new one.
func bindings(src, name string, hoisted bool) (file, local bool) {
	toks, _, _, _ := lexer.Scan("", src)
	is := func(i int) bool {
		return i >= 0 && i < len(toks) && toks[i].Kind == token.IDENT && toks[i].Value == name
	}
	// closeOf is the index of the bracket closing the one at i, or len(toks).
	closeOf := func(i int) int {
		depth := 0
		for j := i; j < len(toks); j++ {
			switch toks[j].Kind {
			case token.LPAREN, token.LBRACKET, token.LBRACE:
				depth++
			case token.RPAREN, token.RBRACKET, token.RBRACE:
				depth--
				if depth == 0 {
					return j
				}
			}
		}
		return len(toks)
	}
	// params reports whether name is one of the parameters in the list opening at
	// toks[open]: a name right after `(`, a `,` or a `*`, at the list's own depth.
	params := func(open, end int) bool {
		depth := 0
		for j := open; j <= end && j < len(toks); j++ {
			switch toks[j].Kind {
			case token.LPAREN, token.LBRACKET, token.LBRACE:
				depth++
			case token.RPAREN, token.RBRACKET, token.RBRACE:
				depth--
			}
			if depth != 1 || !is(j) {
				continue
			}
			// A parameter starts right after `(` or `,`, or after a `*` that does; a `*`
			// anywhere else is a multiplication inside a default: `(x = 2 * math)`.
			prev := j - 1
			if toks[prev].Kind == token.STAR {
				prev--
			}
			if prev >= open && (toks[prev].Kind == token.LPAREN || toks[prev].Kind == token.COMMA) {
				return true
			}
		}
		return false
	}
	type scope struct {
		bound bool
		paren int // the bracket depth the scope opened at: `f(math = 1)` is an argument
	}
	stack := []scope{{}}
	boundOutside := func() bool {
		for _, sc := range stack {
			if sc.bound {
				return true
			}
		}
		return false
	}
	paren := 0
	// bodies maps the `{` that opens a fn's or a loop's body to whether it binds name.
	// A fn inside a loop's iterable records its own body without losing the loop's.
	bodies := map[int]bool{}
	for i := 0; i < len(toks); i++ {
		switch toks[i].Kind {
		case token.LPAREN, token.LBRACKET:
			paren++
		case token.RPAREN, token.RBRACKET:
			paren--
		case token.LBRACE:
			bound := false
			if b, ok := bodies[i]; ok {
				bound = b
			} else if j := i + 1; j < len(toks) && toks[j].Kind == token.LPAREN {
				// A closure's parameter list: `{ (a, *math, b = 1) -> … }`.
				if k := closeOf(j); k+1 < len(toks) && toks[k+1].Kind == token.ARROW {
					bound = params(j, k)
				}
			} else {
				// Bare closure parameters run up to its `->`: `{ math -> … }`, `{ a, math -> … }`.
				for j < len(toks) && (toks[j].Kind == token.COMMA || toks[j].Kind == token.IDENT) {
					if is(j) {
						bound = true
					}
					j++
				}
				if j >= len(toks) || toks[j].Kind != token.ARROW {
					bound = false
				}
			}
			stack = append(stack, scope{bound: bound, paren: paren})
		case token.RBRACE:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case token.IDENT:
			// `name = …` binds name, but `r.name = …` writes a field, and an assignment to a
			// name already bound outside — a hoisted top-level fn included — writes that one.
			top := &stack[len(stack)-1]
			if is(i) && i+1 < len(toks) && toks[i+1].Kind == token.ASSIGN && paren == top.paren &&
				(i == 0 || toks[i-1].Kind != token.DOT) && !hoisted && !boundOutside() {
				top.bound = true
			}
		case token.KW_FN:
			// The body is the first `{` after the parameter list.
			j := i + 1
			if j < len(toks) && toks[j].Kind == token.IDENT {
				j++
			}
			if j >= len(toks) || toks[j].Kind != token.LPAREN {
				continue
			}
			k := closeOf(j)
			bound := params(j, k)
			for b := k + 1; b < len(toks); b++ {
				if toks[b].Kind == token.LBRACE {
					bodies[b] = bound
					break
				}
			}
		case token.KW_FOR:
			// The variables run up to `in`; the iterable comes after it, evaluated outside
			// the loop's scope, and the body is the first `{` at its own depth — unless
			// the iterable starts with one, a dict literal.
			// A dict pattern binds its values, not its keys: `{math}` binds math, `{math: m}`
			// binds m.
			bound, j := false, i+1
			for ; j < len(toks) && toks[j].Kind != token.KW_IN; j++ {
				if is(j) && !(j+1 < len(toks) && toks[j+1].Kind == token.COLON) {
					bound = true
				}
			}
			if j >= len(toks) || toks[j].Kind != token.KW_IN {
				continue
			}
			j++
			if j < len(toks) && toks[j].Kind == token.LBRACE {
				j = closeOf(j) + 1
			}
			for depth := 0; j < len(toks); j++ {
				switch toks[j].Kind {
				case token.LPAREN, token.LBRACKET:
					depth++
				case token.RPAREN, token.RBRACKET:
					depth--
				case token.LBRACE:
					if depth == 0 {
						bodies[j] = bound
						j = len(toks)
					}
				}
			}
		}
	}
	for n, sc := range stack {
		if sc.bound {
			if n == 0 {
				file = true
			} else {
				local = true
			}
		}
	}
	return file, local
}

// spelled splits a table signature that spells its own name — `timeout(t, d: number)
// -> any`, `json(x) -> string`, `call(*args)` — into the receiver it names first (empty
// when the list starts with a `*rest`, which is the arguments), the parameters after
// it, and what follows the list.
func spelled(name, sig string) (recv, rest, tail string, ok bool) {
	if !strings.HasPrefix(sig, name+"(") {
		return "", "", "", false
	}
	open := len(name)
	j := closing(sig, open)
	if j < 0 {
		return "", "", "", false
	}
	list, tail := sig[open+1:j], strings.TrimSpace(sig[j+1:])
	first, after, _ := strings.Cut(list, ",")
	if strings.HasPrefix(strings.TrimSpace(first), "*") {
		return "", strings.TrimSpace(list), tail, true
	}
	return strings.TrimSpace(first), strings.TrimSpace(after), tail, true
}

// dotMethodSignature is the signature of `x.name(`: the table's parameter list, less a
// receiver the entry spells out, since `x` is that argument.
func dotMethodSignature(name string, e apidoc.Entry) signatureInformation {
	sig := strings.Trim(e.Sig, "`")
	_, rest, tail, ok := spelled(name, sig)
	if !ok {
		return stdlibSignature("."+name, e)
	}
	label := "." + name + "(" + rest + ")"
	if tail != "" {
		label += " " + tail
	}
	info := signatureInformation{Label: label, Parameters: params(label, len(name)+1)}
	if e.Sem != "" {
		info.Documentation = &markupContent{Kind: "markdown", Value: e.Sem}
	}
	return info
}

// prefixMethodSignature is a method's signature for the call that spells it as a
// function, `join(xs, ",")`: the receiver is the first argument, so it is shown as the
// first parameter, named by the kind it belongs to.
func prefixMethodSignature(name, kind string, e apidoc.Entry) signatureInformation {
	sig := strings.Trim(e.Sig, "`")
	if recv, rest, tail, ok := spelled(name, sig); ok {
		// The entry spells the call already: `timeout(t, d: number)` names its receiver
		// first, `call(*args)` leaves it out, and it goes in front.
		if recv == "" {
			recv = kind
		}
		list := recv
		if rest != "" {
			list += ", " + rest
		}
		sig = "(" + list + ")"
		if tail != "" {
			sig += " " + tail
		}
		return signatureWith(name+sig, len(name), e)
	}
	// The table writes a method as `(params) {block} -> result`, where the block is the
	// trailing closure of `xs.map { … }`. Called as a function the closure is one more
	// argument, `map(xs, { (x) -> … })`, so it becomes a parameter, optional when the
	// table brackets it: `sum(array, block: { (x) -> … } = nil)`.
	list, rest := "", sig
	if strings.HasPrefix(sig, "(") {
		if j := closing(sig, 0); j > 0 {
			list, rest = sig[1:j], strings.TrimSpace(sig[j+1:])
		}
	}
	optional := strings.HasPrefix(rest, "[{")
	if optional {
		rest = rest[1:]
	}
	if strings.HasPrefix(rest, "{") {
		if j := closing(rest, 0); j > 0 {
			block := "block: " + rest[:j+1]
			rest = strings.TrimSpace(rest[j+1:])
			if optional {
				block += " = nil"
				rest = strings.TrimSpace(strings.TrimPrefix(rest, "]"))
			}
			if list != "" {
				list += ", "
			}
			list += block
		}
	}
	label := name + "(" + kind
	if list != "" {
		label += ", " + list
	}
	label += ")"
	if rest != "" {
		label += " " + rest
	}
	info := signatureInformation{Label: label, Parameters: params(label, len(name))}
	if e.Sem != "" {
		info.Documentation = &markupContent{Kind: "markdown", Value: e.Sem}
	}
	return info
}

func signatureWith(label string, open int, e apidoc.Entry) signatureInformation {
	info := signatureInformation{Label: label, Parameters: params(label, open)}
	if e.Sem != "" {
		info.Documentation = &markupContent{Kind: "markdown", Value: e.Sem}
	}
	return info
}

// closing is the index of the bracket that closes the one at s[open], or -1.
func closing(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// scriptSignature is the signature of a `fn` or a `record` written in mzs, with the
// first line of its doc comment, which is its summary (RFC 0019 §2).
func scriptSignature(sig, doc string) signatureInformation {
	info := signatureInformation{Label: sig, Parameters: params(sig, strings.IndexByte(sig, '('))}
	if first, _, _ := strings.Cut(doc, "\n"); strings.TrimSpace(first) != "" {
		info.Documentation = &markupContent{Kind: "markdown", Value: first}
	}
	return info
}

// stdlibSignature is the signature of a builtin, a method or a module member, from the
// table the hover reads (internal/apidoc). A builtin's entry spells its own name; a
// method's and a member's start at the parameter list, and take head in front of it.
func stdlibSignature(head string, e apidoc.Entry) signatureInformation {
	sig := strings.Trim(e.Sig, "`")
	label := sig
	open := -1
	switch {
	case strings.HasPrefix(sig, head+"("):
		open = len(head)
	case strings.HasPrefix(sig, "("):
		label, open = head+sig, len(head)
	case sig == "":
		label = head
	default:
		label = head + " " + sig
	}
	info := signatureInformation{Label: label, Parameters: params(label, open)}
	if e.Sem != "" {
		info.Documentation = &markupContent{Kind: "markdown", Value: e.Sem}
	}
	return info
}

// params splits the parameter list that opens at label[open] into the parameters'
// labels. Commas inside a default — `sep = ", "`, `xs = [1, 2]`, `pat = /,/` — are not
// separators. A `/` opens a regex where an operand is expected (after `=`, `(`, `,`, `[`,
// `{` or `:`) and is division anywhere else.
func params(label string, open int) []parameterInformation {
	out := []parameterInformation{}
	if open < 0 || open >= len(label) || label[open] != '(' {
		return out
	}
	depth, start := 0, open+1
	var quote, prev byte
	for i := open; i < len(label); i++ {
		ch := label[i]
		switch {
		case quote != 0:
			if ch == '\\' {
				i++
			} else if ch == quote {
				quote = 0
			}
		case ch == '"' || ch == '\'':
			quote = ch
		case ch == '/' && strings.IndexByte("=(,[{:", prev) >= 0:
			quote = ch
		case ch == '(' || ch == '[' || ch == '{':
			depth++
		case ch == ')' || ch == ']' || ch == '}':
			depth--
			if depth == 0 {
				if p := strings.TrimSpace(label[start:i]); p != "" && p != "…" {
					out = append(out, parameterInformation{Label: p})
				}
				return out
			}
		case ch == ',' && depth == 1:
			if p := strings.TrimSpace(label[start:i]); p != "" {
				out = append(out, parameterInformation{Label: p})
			}
			start = i + 1
		}
		if ch != ' ' && ch != '\t' {
			prev = ch
		}
	}
	return out
}

// paramName is the name a parameter's label binds: `cur = "USD"` → cur, `*rest` → rest,
// `init: any = nil` → init.
func paramName(label string) string {
	label = strings.TrimLeft(label, "*")
	end := len(label)
	for i, r := range label {
		if !token.IsIdentPart(r) {
			end = i
			break
		}
	}
	return label[:end]
}

// fileSignatures is every `fn` and `record` the file declares at its top level, with
// its doc comment. A file that parses is read through internal/doccomment, as `mzs doc`
// reads it. A file being typed — and a file with a call half written in it is one —
// does not parse, so then the declarations are read off the tokens instead: every
// `fn name(` and `record Name(` outside any braces, and every `Variant(` directly inside
// a top-level `enum Name {` (RFC 0005), signature as written, with the `##` comment
// directly above it.
func fileSignatures(d *document) []doccomment.Item {
	if items, err := doccomment.Parse(d.name(), d.text); err == nil {
		return items
	}
	toks, comments, _, _ := lexer.Scan(d.name(), d.text)
	docs := doccomment.Index(comments)
	// The lexer drops a leading byte-order mark before it counts offsets, so the text
	// they index has to drop it too.
	rs := []rune(strings.TrimPrefix(d.text, "\ufeff"))
	var out []doccomment.Item
	depth, inEnum, prevLine := 0, false, 0
	for i := 0; i+2 < len(toks); i++ {
		t := toks[i]
		switch t.Kind {
		case token.LBRACE:
			depth++
			continue
		case token.RBRACE:
			depth--
			if depth == 0 {
				inEnum = false
			}
			continue
		}
		if depth == 0 && t.Kind == token.IDENT && t.Value == "enum" && toks[i+1].Kind == token.IDENT && toks[i+2].Kind == token.LBRACE {
			inEnum, prevLine = true, t.Pos.Line
			out = append(out, doccomment.Item{Name: toks[i+1].Value, Kind: doccomment.KindEnum, Doc: docs.Above(t.Pos.Line)})
			continue
		}
		if depth == 1 && inEnum && t.Kind == token.IDENT {
			// A variant on the enum's own line, or on the line of the variant before it,
			// has no line above it of its own: the comment there documents the enum, or
			// that first variant, as doccomment.Parse has it.
			doc := ""
			if t.Pos.Line != prevLine {
				doc = docs.Above(t.Pos.Line)
			}
			prevLine = t.Pos.Line
			if toks[i+1].Kind != token.LPAREN {
				// A bare variant is a record with no fields: `Empty()` builds it.
				out = append(out, doccomment.Item{Name: t.Value, Kind: doccomment.KindVariant, Sig: t.Value + "()", Doc: doc})
				continue
			}
			end := closingParen(toks, i+1)
			if end < 0 {
				// A field list still being typed holds the rest of the file: nothing in it
				// is a variant, a call in a default least of all.
				inEnum = false
				continue
			}
			if from, to := toks[i+1].Pos.Offset, toks[end].End.Offset; from >= 0 && to <= len(rs) && from <= to {
				out = append(out, doccomment.Item{
					Name: t.Value,
					Kind: doccomment.KindVariant,
					Sig:  t.Value + string(rs[from:to]),
					Doc:  doc,
				})
			}
			i = end
			continue
		}
		if depth != 0 || toks[i+1].Kind != token.IDENT || toks[i+2].Kind != token.LPAREN {
			continue
		}
		head := ""
		switch {
		case t.Kind == token.KW_FN:
			head = "fn"
		case t.Kind == token.IDENT && t.Value == "record":
			head = "record"
		default:
			continue
		}
		end := closingParen(toks, i+2)
		if end < 0 {
			continue
		}
		from, to := toks[i+2].Pos.Offset, toks[end].End.Offset
		if from < 0 || to > len(rs) || from > to {
			continue
		}
		out = append(out, doccomment.Item{
			Name: toks[i+1].Value,
			Sig:  head + " " + toks[i+1].Value + string(rs[from:to]),
			Doc:  docs.Above(t.Pos.Line),
		})
	}
	return out
}

// closingParen is the index of the `)` that closes the `(` at open, or -1.
func closingParen(toks []token.Token, open int) int {
	depth := 0
	for i := open; i < len(toks); i++ {
		switch toks[i].Kind {
		case token.LPAREN, token.LBRACKET, token.LBRACE:
			depth++
		case token.RPAREN, token.RBRACKET, token.RBRACE:
			depth--
			if depth == 0 {
				if toks[i].Kind != token.RPAREN {
					return -1
				}
				return i
			}
		}
	}
	return -1
}
