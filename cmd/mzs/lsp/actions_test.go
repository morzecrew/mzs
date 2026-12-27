package lsp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"mzs/mzs"
)

func actionsAt(id int, uri string, sl, sc, el, ec int, only ...string) any {
	ctx := map[string]any{"diagnostics": []any{}}
	if len(only) > 0 {
		ctx["only"] = only
	}
	return msg("textDocument/codeAction", id, map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range": map[string]any{
			"start": map[string]any{"line": sl, "character": sc},
			"end":   map[string]any{"line": el, "character": ec},
		},
		"context": ctx,
	})
}

func actionsFor(t *testing.T, text string, sl, sc, el, ec int, only ...string) []codeAction {
	t.Helper()
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		actionsAt(2, uri, sl, sc, el, ec, only...),
		msg("exit", nil, nil),
	)
	var got []codeAction
	into(t, s.reply(2)["result"], &got)
	return got
}

// apply runs one action's edits over the text the way an editor does, last first, so
// the test checks the program a user ends up with rather than the shape of the edits.
func apply(t *testing.T, text string, a codeAction) string {
	t.Helper()
	d := newDocument(uri, text, 1)
	edits := a.Edit.Changes[uri]
	for i := len(edits) - 1; i >= 0; i-- {
		e := edits[i]
		d.applyChange(contentChange{Range: &e.Range, Text: e.NewText})
	}
	return d.text
}

func TestCodeActionsApplyTheFixIts(t *testing.T) {
	cases := []struct {
		name, text string
		line, char int
		title      string
		want       string
	}{
		{"keyword", "def f(x) { x }\n", 0, 1, "Replace with 'fn'", "fn f(x) { x }\n"},
		{"ruby operator", "x = [1, 2]\ny = 1 and 2\n", 1, 7, "Replace with '&&'", "x = [1, 2]\ny = 1 && 2\n"},
		{"range", "xs = 1...3\n", 0, 7, "Replace with '..<'", "xs = 1..<3\n"},
		{"unless wraps its condition", "x = 3\nunless x > 1 { 2 }\n", 1, 0, "Replace with 'if !(…)'",
			"x = 3\nif !(x > 1) { 2 }\n"},
		{"until wraps its condition", "a = 1\nuntil a == 3 { a += 1 }\n", 1, 2, "Replace with 'while !(…)'",
			"a = 1\nwhile !(a == 3) { a += 1 }\n"},
		{"renamed method", "s = \"A\"\nt = s.downcase\n", 1, 8, "Replace with 'lower'", "s = \"A\"\nt = s.lower\n"},
		{"misspelt method", "n = \"abc\".lenght\n", 0, 12, "Replace with 'len'", "n = \"abc\".len\n"},
		{"misspelt function", "printn(1)\n", 0, 0, "Replace with 'print'", "print(1)\n"},
		{"predicate question mark", "xs = [1]\nb = xs.empty?\n", 1, 12, "Remove the '?'", "xs = [1]\nb = xs.empty\n"},
		{"warning", "a = 0\nif a = 1 { 2 }\n", 1, 5, "Replace with '=='", "a = 0\nif a == 1 { 2 }\n"},
		{"include above a doc comment", "## A tool.\nx = json.parse(\"1\")\n", 1, 4, "Add 'include json'",
			"include json\n## A tool.\nx = json.parse(\"1\")\n"},
		{"after a byte-order mark", "\ufeffdef f(x) { x }\n", 0, 2, "Replace with 'fn'", "\ufefffn f(x) { x }\n"},
		// The underline covers the whole word after a BOM, so the cursor on its last letter
		// still finds the fix.
		{"last letter after a byte-order mark", "\ufeffdef f(x) { x }\n", 0, 3, "Replace with 'fn'", "\ufefffn f(x) { x }\n"},
		{"include after the includes", "include math\nx = json.parse(\"1\")\n", 1, 4, "Add 'include json'",
			"include math\ninclude json\nx = json.parse(\"1\")\n"},
		{"after an emoji", "s = \"😀\"; t = s.downcase\n", 0, 16, "Replace with 'lower'", "s = \"😀\"; t = s.lower\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := actionsFor(t, c.text, c.line, c.char, c.line, c.char)
			if len(got) != 1 {
				t.Fatalf("actions = %+v, want one", got)
			}
			a := got[0]
			if a.Title != c.title || a.Kind != "quickfix" || !a.IsPreferred || len(a.Diagnostics) != 1 {
				t.Errorf("action = %+v", a)
			}
			if out := apply(t, c.text, a); out != c.want {
				t.Errorf("applied:\n%q\nwant\n%q", out, c.want)
			}
		})
	}
}

// A client that checks versions gets the edit with the version it was computed for, so
// it can refuse to apply it after the text has moved on. Any other client gets the
// plain form.
func TestCodeActionsNameTheVersion(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{"capabilities": map[string]any{
			"workspace": map[string]any{"workspaceEdit": map[string]any{"documentChanges": true}},
		}}),
		msg("textDocument/didOpen", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 7, "text": "def f(x) { x }\n"},
		}),
		actionsAt(2, uri, 0, 1, 0, 1),
		msg("exit", nil, nil),
	)
	var got []codeAction
	into(t, s.reply(2)["result"], &got)
	if len(got) != 1 || got[0].Edit.Changes != nil || len(got[0].Edit.DocumentChanges) != 1 {
		t.Fatalf("actions = %+v", got)
	}
	dc := got[0].Edit.DocumentChanges[0]
	if dc.TextDocument.URI != uri || dc.TextDocument.Version != 7 || len(dc.Edits) != 1 || dc.Edits[0].NewText != "fn" {
		t.Errorf("document change = %+v", dc)
	}

	plain := actionsFor(t, "def f(x) { x }\n", 0, 1, 0, 1)
	if len(plain) != 1 || plain[0].Edit.DocumentChanges != nil || len(plain[0].Edit.Changes[uri]) != 1 {
		t.Errorf("without the capability: %+v", plain)
	}
}

func TestCodeActionsOnlyWhereAsked(t *testing.T) {
	text := "x = 1\ndef f(a) { a }\n"
	if got := actionsFor(t, text, 0, 0, 0, 5); len(got) != 0 {
		t.Errorf("a range off the diagnostic got %+v", got)
	}
	if got := actionsFor(t, text, 0, 0, 1, 1); len(got) != 1 {
		t.Errorf("a range across the diagnostic got %+v", got)
	}
	if got := actionsFor(t, text, 1, 0, 1, 0, "refactor"); len(got) != 0 {
		t.Errorf("a refactor-only request got quick fixes: %+v", got)
	}
	if got := actionsFor(t, text, 1, 0, 1, 0, "quickfix"); len(got) != 1 {
		t.Errorf("a quickfix request got %+v", got)
	}
	// A message that asks a person to restructure offers nothing.
	if got := actionsFor(t, "if true do\n  1\nend\n", 0, 8, 0, 8); len(got) != 0 {
		t.Errorf("do/end offered %+v", got)
	}
}

func TestAStaleFixIsDropped(t *testing.T) {
	d := newDocument(uri, "x = 1\n", 1)
	fix := &mzs.Fix{Title: "t", Edits: []mzs.Edit{{Line: 1, Col: 1, Old: "def", New: "fn"}}}
	if _, ok := d.textEdits(fix); ok {
		t.Error("an edit whose old text is not there was converted")
	}
	fix.Edits[0] = mzs.Edit{Line: 9, Col: 1, Old: "", New: "x"}
	if _, ok := d.textEdits(fix); ok {
		t.Error("an edit past the end was converted")
	}
	fix.Edits[0] = mzs.Edit{Line: 1, Col: 6, Old: "", New: "!"}
	if got, ok := d.textEdits(fix); !ok || got[0].Range.Start.Character != 5 {
		t.Errorf("an insertion at the end of a line = %+v, %v", got, ok)
	}
}

func TestIncrementalChanges(t *testing.T) {
	change := func(version int, changes ...any) any {
		return msg("textDocument/didChange", nil, map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": version},
			"contentChanges": changes,
		})
	}
	span := func(sl, sc, el, ec int, text string) any {
		return map[string]any{
			"range": map[string]any{
				"start": map[string]any{"line": sl, "character": sc},
				"end":   map[string]any{"line": el, "character": ec},
			},
			"text": text,
		}
	}
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "s = \"😀\"; x = nope\ny = 2\n"),
		// The emoji is two UTF-16 units: `nope` starts at character 14.
		change(2, span(0, 14, 0, 18, "1")),
		// Changes apply in order, each to the text the last one left.
		change(3, span(1, 4, 1, 5, "3"), span(1, 0, 1, 0, "# c\n")),
		at("textDocument/hover", uri, 2, 2, 0),
		msg("exit", nil, nil),
	)
	var last publishDiagnosticsParams
	for _, m := range s.out {
		var method string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &method) == nil && method == "textDocument/publishDiagnostics" {
			into(t, m["params"], &last)
		}
	}
	if len(last.Diagnostics) != 0 || last.Version != 3 {
		t.Errorf("after the edits: %+v", last)
	}
	var h hover
	into(t, s.reply(2)["result"], &h)
	if !strings.Contains(h.Contents.Value, "y") {
		t.Errorf("hover on the moved line = %q", h.Contents.Value)
	}

	d := newDocument(uri, "a\r\nbc\r\n", 1)
	d.applyChange(contentChange{Range: &rng{Start: position{1, 1}, End: position{1, 9}}, Text: "X"})
	if d.text != "a\r\nbX\r\n" {
		t.Errorf("CRLF edit = %q", d.text)
	}
	// A lone CR ends a line too (§3.1).
	d = newDocument(uri, "x = 1\ry = 2", 1)
	d.applyChange(contentChange{Range: &rng{Start: position{1, 4}, End: position{1, 5}}, Text: "3"})
	if d.text != "x = 1\ry = 3" {
		t.Errorf("CR edit = %q", d.text)
	}
	// A position inside a surrogate pair rounds down to the character's start.
	d = newDocument(uri, "😀x", 1)
	d.applyChange(contentChange{Range: &rng{Start: position{0, 1}, End: position{0, 1}}, Text: "Z"})
	if d.text != "Z😀x" {
		t.Errorf("mid-surrogate insert = %q", d.text)
	}
	d.applyChange(contentChange{Text: "whole"})
	if d.text != "whole" {
		t.Errorf("a change without a range = %q", d.text)
	}
	d.applyChange(contentChange{Range: &rng{Start: position{7, 0}, End: position{9, 0}}, Text: "!"})
	if d.text != "whole!" {
		t.Errorf("a change past the end = %q", d.text)
	}
}

func sigAt(t *testing.T, text string, line, char int) *signatureHelp {
	t.Helper()
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		at("textDocument/signatureHelp", uri, 2, line, char),
		msg("exit", nil, nil),
	)
	raw := s.reply(2)["result"]
	if string(raw) == "null" {
		return nil
	}
	var h signatureHelp
	into(t, raw, &h)
	return &h
}

func labels(ps []parameterInformation) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Label
	}
	return out
}

func TestSignatureHelp(t *testing.T) {
	cases := []struct {
		name, text string
		line, char int
		label      string
		params     []string
		active     int
		doc        string
	}{
		{"own fn, second argument", "## Sums a cart.\nfn total(items, cur = \"USD\") { items }\ntotal(1, ", 2, 9,
			"fn total(items, cur = \"USD\")", []string{"items", "cur = \"USD\""}, 1, "Sums a cart."},
		{"named argument", "fn f(a, b = 2, c = 3) { a }\nf(1, c = ", 1, 9,
			"fn f(a, b = 2, c = 3)", []string{"a", "b = 2", "c = 3"}, 2, ""},
		{"closed calls are skipped", "fn f(a, b) { a }\nfn g(x, y) { x }\nf(g(1, 2), ", 2, 11,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		{"commas inside an array are not the call's", "fn f(a, b) { a }\nf([1, 2, ", 1, 9,
			"fn f(a, b)", []string{"a", "b"}, 0, ""},
		{"UFCS passes the receiver first", "fn add(a, b) { a + b }\nx = 1\nx.add(", 2, 6,
			"fn add(a, b)", []string{"a", "b"}, 1, ""},
		{"declared below the call", "f(1, \nfn f(a, b) { a }\n", 0, 5,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		{"record", "record P(x, y)\np = P(1, ", 1, 9, "record P(x, y)", []string{"x", "y"}, 1, ""},
		// A half-written call does not parse; a variant is still read off the tokens.
		{"variant in a call being typed", "## Kinds.\nenum Shape {\n  ## Round.\n  Circle(r, s = f(1))\n  Empty\n}\nCircle(1, ", 6, 10,
			"Circle(r, s = f(1))", []string{"r", "s = f(1)"}, 1, "Round."},
		{"variant in a file that parses", "enum Shape { Circle(r), Empty }\nx = Circle(", 1, 11, "Circle(r)", []string{"r"}, 0, ""},
		// A call in the default of a field list still being typed is no variant.
		{"a call in an unfinished variant's default", "enum Shape {\n  Circle(r = range(0, 10)\n}\n", 1, 21,
			"range(a: int, b: int = nil, step: int = 1) -> array", []string{"a: int", "b: int = nil", "step: int = 1"}, 1, ""},
		// The lexer drops a byte-order mark before counting offsets; the slice must too.
		{"a variant in a file with a byte-order mark", "\ufeffenum Shape { Circle(r) }\nCircle(", 1, 7, "Circle(r)", []string{"r"}, 0, ""},
		{"bare variant in a call being typed", "enum Shape {\n  Circle(r)\n  Empty\n}\nEmpty(", 4, 6, "Empty()", []string{}, 0, ""},
		{"builtin", "range(0, ", 0, 9, "range(a: int, b: int = nil, step: int = 1) -> array",
			[]string{"a: int", "b: int = nil", "step: int = 1"}, 1, ""},
		{"rest parameter", "println(1, 2, 3, ", 0, 17, "println(*args) -> nil", []string{"*args"}, 0, ""},
		{"method", "s = \"a\"\ns.replace(\"a\", ", 1, 15, ".replace(pat: string | regex, repl: string | fn) -> string",
			[]string{"pat: string | regex", "repl: string | fn"}, 1, ""},
		{"module member", "include math\nmath.sqrt(", 1, 10, "math.sqrt(…) -> float", []string{}, 0, ""},
		{"module member before its include", "math.sqrt(", 0, 10, "math.sqrt(…) -> float", []string{}, 0, ""},
		// A name that is not an included module is a value, and `.sqrt` is UFCS.
		{"a rebound module name", "fn sqrt(x, scale) { x * scale }\nmath = 9\nmath.sqrt(", 2, 10,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		// A parameter shadows the included module inside its function.
		{"a parameter named like the module", "include math\nfn sqrt(x, scale) { x * scale }\nfn calc(math) { math.sqrt(", 2, 26,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		// …and only there: an unrelated function's parameter leaves the top level alone.
		{"a parameter in another function", "include math\nfn sqrt(x, scale) { x * scale }\nfn calc(math) { math }\nmath.sqrt(", 3, 10,
			"math.sqrt(…) -> float", []string{}, 0, ""},
		{"a closure parameter that has closed", "include math\nfn sqrt(x, scale) { x * scale }\nf = { (math) -> math }\nmath.sqrt(", 3, 10,
			"math.sqrt(…) -> float", []string{}, 0, ""},
		// A loop variable lives in the body, past an iterable that has braces of its own.
		{"a loop variable after a dict in the iterable", "include math\nfn sqrt(x, scale) { scale }\nfor math in [{a: 9}] { math.sqrt(", 2, 34,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		{"a loop variable after a closure in the iterable", "include math\nfn sqrt(x, scale) { scale }\nfor math in xs.map({ it }) { math.sqrt(", 2, 40,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		{"a loop variable after an anonymous fn in the iterable", "include math\nfn sqrt(x, scale) { scale }\nfor math in xs.map(fn (x) { x }) { math.sqrt(", 2, 46,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		{"a loop variable after a nested loop in the iterable", "include math\nfn sqrt(x, scale) { scale }\nfor math in xs.map({ for i in [1] { i } }) { math.sqrt(", 2, 55,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		// A field write binds nothing; an assignment to a top-level fn's name writes it.
		{"a field write named like a fn", "record R(f)\nfn f(a, b) { a }\nfn g(r) { r.f = 1; f(1, ", 2, 24,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		{"an assignment's initializer calling a top-level fn", "fn f(a, b) { a }\nfn g() { f = f(1, ", 1, 18,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		{"a call after assigning a top-level fn's name", "fn f(a, b) { a }\nfn g() { f = 1\nf(2, ", 2, 5,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		// A dict pattern in a loop binds its values, not its keys.
		{"a dict-pattern loop variable", "include math\nfn sqrt(x, scale) { scale }\nfor {math} in [{math: 9}] { math.sqrt(", 2, 38,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		{"a dict-pattern key", "include math\nfn sqrt(x, scale) { scale }\nfor {math: m} in [{math: 9}] { math.sqrt(", 2, 41,
			"math.sqrt(…) -> float", []string{}, 0, ""},
		// Inside a dict literal argument the call around it is still the one being typed.
		{"inside a dict argument", "fn f(a, b) { a }\nf({a: ", 1, 6,
			"fn f(a, b)", []string{"a", "b"}, 0, ""},
		{"inside a dict argument with a string key", "fn f(a, b) { a }\nf(1, {\"k\": 2, \"j\": ", 1, 19,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		// With no top-level fn of the name, only the field-write rule keeps the builtin.
		{"a field write named like a builtin", "record R(range)\nfn g(r) { r.range = 1; range(", 1, 29,
			"range(a: int, b: int = nil, step: int = 1) -> array", []string{"a: int", "b: int = nil", "step: int = 1"}, 0, ""},
		{"inside a dict argument with an arrow key", "fn f(a, b) { a }\nf({1 -> ", 1, 8,
			"fn f(a, b)", []string{"a", "b"}, 0, ""},
		{"inside a dict argument with a computed key", "fn f(a, b) { a }\nf({(k): ", 1, 8,
			"fn f(a, b)", []string{"a", "b"}, 0, ""},
		{"inside a dict argument with a spread", "fn f(a, b) { a }\nf(1, {**defaults, k: ", 1, 21,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		{"inside a dict argument with a negative key", "fn f(a, b) { a }\nf({-1: ", 1, 7,
			"fn f(a, b)", []string{"a", "b"}, 0, ""},
		// Closure parameters written with `*` or a default bind too.
		{"a rest closure parameter", "include math\nfn sqrt(x, scale) { scale }\nf = { (*math) -> math.sqrt(", 2, 27,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		// A `*` inside a default is a multiplication, not a rest parameter.
		{"a multiplication in a closure default", "include math\nfn sqrt(x, scale) { scale }\nf = { (x = 2 * math.sqrt(4)) -> math.sqrt(", 2, 42,
			"math.sqrt(…) -> float", []string{}, 0, ""},
		{"a defaulted closure parameter", "include math\nfn sqrt(x, scale) { scale }\nf = { (math = 9) -> math.sqrt(", 2, 30,
			"fn sqrt(x, scale)", []string{"x", "scale"}, 1, ""},
		// A parameter named like a top-level fn is what a bare call inside runs.
		{"a top-level fn after the shadowing function", "fn f(a, b) { a }\nfn g(f) { f }\nf(1, ", 2, 5,
			"fn f(a, b)", []string{"a", "b"}, 1, ""},
		// An entry that spells its own call names its receiver first.
		{"a task method spelt as a function", "timeout(t, ", 0, 11, "timeout(t, d: number) -> any",
			[]string{"t", "d: number"}, 1, ""},
		{"a task method after a dot", "t.timeout(", 0, 10, ".timeout(d: number) -> any",
			[]string{"d: number"}, 0, ""},
		{"a fn's call after a dot", "f.call(", 0, 7, ".call(*args)", []string{"*args"}, 0, ""},
		{"an included module beside a same-named fn", "include math\nfn sqrt(x, scale) { x * scale }\nmath.sqrt(", 2, 10,
			"math.sqrt(…) -> float", []string{}, 0, ""},
		// The program's own function answers `x.f(` before the stdlib method does (§8.7).
		{"own fn shadows a method", "fn replace(s, replacement) { replacement }\ns = \"a\"\ns.replace(", 2, 10,
			"fn replace(s, replacement)", []string{"s", "replacement"}, 1, ""},
		{"builtin by UFCS", "n = 0\nn.range(", 1, 8, "range(a: int, b: int = nil, step: int = 1) -> array",
			[]string{"a: int", "b: int = nil", "step: int = 1"}, 1, ""},
		{"method spelt as a function", "join([\"a\"], ", 0, 12, "join(array, sep: string = \"\") -> string",
			[]string{"array", "sep: string = \"\""}, 1, ""},
		// Called as a function, a method's trailing closure is one more argument.
		{"a method's closure spelt as an argument", "map([1], ", 0, 9, "map(array, block: { (x) -> … }) -> array",
			[]string{"array", "block: { (x) -> … }"}, 1, ""},
		{"an optional closure after a parameter", "reduce([1], 0, ", 0, 15,
			"reduce(array, init: any = nil, block: { (acc, x) -> … }) -> any",
			[]string{"array", "init: any = nil", "block: { (acc, x) -> … }"}, 2, ""},
		// A documented value of the method's name is not callable: the method answers.
		{"a documented value named like a method", "## Counter.\nreplace = 1\ns = \"a\"\ns.replace(\"a\", \"b\")", 3, 10,
			".replace(pat: string | regex, repl: string | fn) -> string",
			[]string{"pat: string | regex", "repl: string | fn"}, 0, ""},
		{"a regex default", "fn f(pat = /,/, limit = 1) { limit }\nf(/x/, ", 1, 7,
			"fn f(pat = /,/, limit = 1)", []string{"pat = /,/", "limit = 1"}, 1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := sigAt(t, c.text, c.line, c.char)
			if h == nil || len(h.Signatures) != 1 {
				t.Fatalf("signature help = %+v", h)
			}
			sig := h.Signatures[0]
			if sig.Label != c.label {
				t.Errorf("label = %q, want %q", sig.Label, c.label)
			}
			if got := labels(sig.Parameters); !reflect.DeepEqual(got, c.params) {
				t.Errorf("parameters = %q, want %q", got, c.params)
			}
			for _, p := range sig.Parameters {
				if !strings.Contains(sig.Label, p.Label) {
					t.Errorf("parameter %q is not in the label", p.Label)
				}
			}
			if h.ActiveParameter != c.active {
				t.Errorf("active parameter = %d, want %d", h.ActiveParameter, c.active)
			}
			if c.doc != "" && (sig.Documentation == nil || sig.Documentation.Value != c.doc) {
				t.Errorf("documentation = %+v, want %q", sig.Documentation, c.doc)
			}
		})
	}
}

// The comment above `enum` documents the enum, not a variant on its line, in a file
// being typed as in one that parses (doccomment.Parse).
func TestSignatureHelpLeavesTheEnumsDocToTheEnum(t *testing.T) {
	for _, text := range []string{"## Shapes.\nenum Shape { Circle(r) }\nCircle(", "## Shapes.\nenum Shape { Circle(r) }\nx = Circle(1)\n"} {
		h := sigAt(t, text, 2, strings.Index(strings.Split(text, "\n")[2], "(")+1)
		if h == nil || len(h.Signatures) != 1 || h.Signatures[0].Label != "Circle(r)" {
			t.Fatalf("%q: signature help = %+v, want Circle(r)", text, h)
		}
		if d := h.Signatures[0].Documentation; d != nil && d.Value != "" {
			t.Errorf("%q: documentation = %q, want none", text, d.Value)
		}
	}
	// A variant on a line of its own keeps the comment above it.
	h := sigAt(t, "## Shapes.\nenum Shape {\n  ## Round.\n  Circle(r) }\nCircle(", 4, 7)
	if h == nil || len(h.Signatures) != 1 || h.Signatures[0].Documentation == nil || h.Signatures[0].Documentation.Value != "Round." {
		t.Errorf("a variant on its own line: signature help = %+v, want its doc", h)
	}
	// A second variant on that line has no line of its own above it, in the token reading
	// of a file that does not parse as in doccomment.Parse.
	h = sigAt(t, "enum Shape {\n  ## Round.\n  Circle(r), Rect(w) }\nRect(", 3, 5)
	if h == nil || len(h.Signatures) != 1 || h.Signatures[0].Label != "Rect(w)" {
		t.Fatalf("a variant sharing a line: signature help = %+v, want Rect(w)", h)
	}
	if d := h.Signatures[0].Documentation; d != nil && d.Value != "" {
		t.Errorf("a variant sharing a line: documentation = %q, want none", d.Value)
	}
}

func TestNoSignatureHelpOutsideACall(t *testing.T) {
	for _, c := range []struct {
		name, text string
		line, char int
	}{
		{"top level", "x = 1\n", 0, 5},
		{"closed call", "print(1)\n", 0, 8},
		{"closure body", "xs = [1]\nprint(xs.map { (x) -> ", 1, 22},
		// A closure or a block argument is not a dict: the call around it is not the one
		// being typed.
		{"closure argument", "fn f(a, b) { a }\nf({ (x) -> ", 1, 11},
		{"block argument", "fn f(a, b) { a }\nf({ x", 1, 5},
		// The `(` of the parameter list is still open: a dict in its default is not a key.
		{"closure with a dict default", "fn f(a, b) { a }\nf({ (x = {k: ", 1, 13},
		{"parameter list", "fn f(a, ", 0, 8},
		{"record fields", "record P(x, y)\n", 0, 12},
		{"unknown function", "nothing(1, ", 0, 11},
		// The call runs the parameter, whose parameters are unknown, not the top-level fn f.
		{"a parameter named like a top-level fn", "fn f(a, b) { a }\nfn g(f) { f(1, ", 1, 15},
		// The call reaches the enum, which is refused (RFC 0005), not the builtin range.
		{"an enum named like a builtin", "enum range { A }\nx = range(0, 1)\n", 1, 10},
		{"an enum named like a builtin in a call being typed", "enum range { A }\nrange(", 1, 6},
		{"a variant's field list being written", "enum Shape { Circle(r) }\nenum T {\n  Circle(", 2, 9},
		{"a variant's field list after another variant", "enum Shape {\n  A(x),\n  Circle(", 2, 9},
		{"an enum named like a builtin, called as a method", "enum range { A }\nn = 0\nn.range(", 2, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			if h := sigAt(t, c.text, c.line, c.char); h != nil {
				t.Errorf("signature help = %+v", h)
			}
		})
	}
}

func TestSignatureHelpForAnIncludedModule(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.mzs"),
		[]byte("## Total of a cart.\n## Raises.\nexport fn total(items, cur = \"USD\") { items.len }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := pathToURI(filepath.Join(dir, "main.mzs"))
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(main, "include lib from \"./lib.mzs\"\nlib.total([], "),
		at("textDocument/signatureHelp", main, 2, 1, 14),
		msg("exit", nil, nil),
	)
	var h signatureHelp
	into(t, s.reply(2)["result"], &h)
	if len(h.Signatures) != 1 || h.Signatures[0].Label != "fn total(items, cur = \"USD\")" || h.ActiveParameter != 1 {
		t.Fatalf("signature help = %+v", h)
	}
	if doc := h.Signatures[0].Documentation; doc == nil || doc.Value != "Total of a cart." {
		t.Errorf("documentation = %+v, want the summary line", doc)
	}
}

// An included enum's variants have signature help; the enum, which cannot be called, has
// none (RFC 0005).
func TestSignatureHelpForAnIncludedEnum(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shapes.mzs"), []byte("export enum Shape { Circle(r), Empty }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := pathToURI(filepath.Join(dir, "main.mzs"))
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(main, "include shapes from \"./shapes.mzs\"\na = shapes.Circle(\nb = shapes.Shape(\n"),
		at("textDocument/signatureHelp", main, 2, 1, 18),
		at("textDocument/signatureHelp", main, 3, 2, 17),
		msg("exit", nil, nil),
	)
	var h signatureHelp
	into(t, s.reply(2)["result"], &h)
	if len(h.Signatures) != 1 || h.Signatures[0].Label != "Circle(r)" {
		t.Errorf("signature help for a variant = %+v, want Circle(r)", h)
	}
	if r := s.reply(3)["result"]; r != nil {
		var e signatureHelp
		into(t, r, &e)
		if len(e.Signatures) != 0 {
			t.Errorf("signature help for the enum = %+v, want none", e)
		}
	}
}

// Ends are exclusive: ranges with text must share a character, while a collapsed range
// (a cursor, or a zero-width diagnostic) touches at either end.
func TestOverlaps(t *testing.T) {
	r := func(l1, c1, l2, c2 int) rng {
		return rng{Start: position{Line: l1, Character: c1}, End: position{Line: l2, Character: c2}}
	}
	diag := r(0, 4, 0, 8)
	for _, c := range []struct {
		name string
		sel  rng
		want bool
	}{
		{"selection ending where the diagnostic starts", r(0, 0, 0, 4), false},
		{"selection starting where the diagnostic ends", r(0, 8, 0, 10), false},
		{"selection sharing one character", r(0, 0, 0, 5), true},
		{"selection inside", r(0, 5, 0, 6), true},
		{"cursor at the start", r(0, 4, 0, 4), true},
		{"cursor at the end", r(0, 8, 0, 8), true},
		{"cursor before", r(0, 3, 0, 3), false},
	} {
		if got := overlaps(c.sel, diag); got != c.want {
			t.Errorf("%s: overlaps = %v, want %v", c.name, got, c.want)
		}
	}
	if !overlaps(r(0, 0, 0, 9), r(0, 4, 0, 4)) {
		t.Error("a selection around a zero-width diagnostic does not reach it")
	}
}

// An unreadable didChange leaves the server's text behind the editor's. Ranged changes
// after it would land in the wrong place, so they are dropped, requests get no answer and
// diagnostics are cleared, until a change carrying the whole text brings the two back in
// step. A document never opened is in the same state from the start.
func TestLostChangeWaitsForTheWholeText(t *testing.T) {
	const other = "file:///tmp/mzs-lsp-test/b.mzs"
	change := func(doc string, version int, changes any) any {
		return msg("textDocument/didChange", nil, map[string]any{
			"textDocument":   map[string]any{"uri": doc, "version": version},
			"contentChanges": changes,
		})
	}
	edit := map[string]any{
		"range": map[string]any{
			"start": map[string]any{"line": 0, "character": 0},
			"end":   map[string]any{"line": 0, "character": 0},
		},
		"text": "# ",
	}
	whole := []any{map[string]any{"text": "y = 1\nz = nope\n"}}
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = nope\n"),
		change(uri, 2, "not a list"),
		change(uri, 3, []any{edit}),
		at("textDocument/hover", uri, 2, 0, 0),
		change(uri, 4, whole),
		at("textDocument/hover", uri, 3, 0, 0),
		change(other, 1, []any{edit}),
		at("textDocument/hover", other, 4, 0, 0),
		change(other, 2, whole),
		at("textDocument/hover", other, 5, 0, 0),
		msg("exit", nil, nil),
	)
	var counts []int
	for _, m := range s.out {
		var method string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &method) == nil && method == "textDocument/publishDiagnostics" {
			var p publishDiagnosticsParams
			into(t, m["params"], &p)
			if p.URI == uri {
				counts = append(counts, len(p.Diagnostics))
			}
		}
	}
	// open: 1; the unreadable change clears; the dropped edit publishes nothing new;
	// the whole text brings `nope` back.
	if want := []int{1, 0, 0, 1}; fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Errorf("diagnostic counts = %v, want %v", counts, want)
	}
	for _, id := range []float64{2, 4} {
		if raw := s.reply(id)["result"]; string(raw) != "null" {
			t.Errorf("hover %v while out of step = %s", id, raw)
		}
	}
	for _, id := range []float64{3, 5} {
		if raw := s.reply(id)["result"]; string(raw) == "null" {
			t.Errorf("hover %v after the whole text = null", id)
		}
	}
}

// Each open `{` is checked once for being a dict. The check must not copy the tokens
// after it, or a cursor deep in unfinished dicts costs memory quadratic in the depth.
func TestNestedDictsCostLinearMemory(t *testing.T) {
	alloc := func(n int) uint64 {
		src := "f(" + strings.Repeat("{k: ", n)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, ok := enclosingCall(src); !ok {
			t.Fatalf("depth %d: no call", n)
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	small, large := alloc(1000), alloc(4000)
	// Four times the depth: about four times the memory when linear, sixteen when not.
	if large > 8*small {
		t.Errorf("depth 1000: %d bytes, depth 4000: %d bytes", small, large)
	}
}
