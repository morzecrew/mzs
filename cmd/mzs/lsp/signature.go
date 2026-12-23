package lsp

import (
	"strings"

	"mzs/internal/apidoc"
	"mzs/internal/doccomment"
	"mzs/internal/lexer"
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
	sig, ok := signatureFor(d, c)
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
// the block is not what is being typed.
func enclosingCall(src string) (call, bool) {
	toks, _, _, _ := lexer.Scan("", src)
	if n := len(toks); n > 0 && toks[n-1].Kind == token.EOF {
		toks = toks[:n-1]
	}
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
// receiver as the first parameter — true for a script function reached by UFCS, false
// for a method, whose signature already leaves the receiver out.
type signature struct {
	info signatureInformation
	ufcs bool
}

// signatureFor looks the call up where a reader would mean it: a member of the module
// the receiver names, then a method, then what this file declares, then a builtin.
func signatureFor(d *document, c call) (signature, bool) {
	a := apidoc.Load()
	if c.recv != "" {
		if items, _, ok := includedItems(d, c.recv); ok {
			for _, it := range items {
				if it.Name == c.name && it.Sig != "" {
					return signature{info: scriptSignature(it.Sig, it.Doc)}, true
				}
			}
			return signature{}, false
		}
		if a.IsModule(c.recv) {
			if e, ok := a.Member(c.recv, c.name); ok {
				return signature{info: stdlibSignature(c.recv+"."+c.name, e)}, true
			}
			return signature{}, false
		}
	}
	if c.method {
		if e, kinds := a.Method(c.name); len(kinds) > 0 {
			return signature{info: stdlibSignature("."+c.name, e)}, true
		}
	}
	for _, it := range fileSignatures(d) {
		if it.Name == c.name {
			return signature{info: scriptSignature(it.Sig, it.Doc), ufcs: true}, true
		}
	}
	if !c.method {
		if e, ok := a.Builtin(c.name); ok {
			return signature{info: stdlibSignature(c.name, e)}, true
		}
	}
	return signature{}, false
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
// labels. Commas inside a default — `sep = ", "`, `xs = [1, 2]` — are not separators.
func params(label string, open int) []parameterInformation {
	out := []parameterInformation{}
	if open < 0 || open >= len(label) || label[open] != '(' {
		return out
	}
	depth, start := 0, open+1
	var quote byte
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
// `fn name(` and `record Name(` outside any braces, signature as written, with the `##`
// comment directly above it.
func fileSignatures(d *document) []doccomment.Item {
	if items, err := doccomment.Parse(d.name(), d.text); err == nil {
		return items
	}
	toks, comments, _, _ := lexer.Scan(d.name(), d.text)
	docs := doccomment.Index(comments)
	rs := []rune(d.text)
	var out []doccomment.Item
	depth := 0
	for i := 0; i+2 < len(toks); i++ {
		t := toks[i]
		switch t.Kind {
		case token.LBRACE:
			depth++
			continue
		case token.RBRACE:
			depth--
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
