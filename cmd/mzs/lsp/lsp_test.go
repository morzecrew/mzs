package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// session drives a server the way an editor does: a list of messages in, the frames it
// wrote out.
type session struct {
	t   *testing.T
	out []map[string]json.RawMessage
}

func run(t *testing.T, msgs ...any) *session {
	t.Helper()
	var in bytes.Buffer
	for _, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshalling %v: %v", m, err)
		}
		fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	var out bytes.Buffer
	if err := Serve(&in, &out, "test"); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return &session{t: t, out: frames(t, out.Bytes())}
}

// frames splits the output stream, which is what proves the framing is right: a wrong
// Content-Length shows up here as a body that does not parse.
func frames(t *testing.T, b []byte) []map[string]json.RawMessage {
	t.Helper()
	var out []map[string]json.RawMessage
	for len(b) > 0 {
		i := bytes.Index(b, []byte("Content-Length: "))
		if i < 0 {
			break
		}
		j := bytes.Index(b[i:], []byte("\r\n\r\n"))
		if j < 0 {
			t.Fatalf("a header with no blank line after it: %q", b[i:])
		}
		var n int
		if _, err := fmt.Sscanf(string(b[i+len("Content-Length: "):i+j]), "%d", &n); err != nil {
			t.Fatalf("bad Content-Length: %v", err)
		}
		start := i + j + 4
		if start+n > len(b) {
			t.Fatalf("Content-Length %d runs past the end of the stream", n)
		}
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(b[start:start+n], &msg); err != nil {
			t.Fatalf("frame does not parse: %v in %q", err, b[start:start+n])
		}
		out = append(out, msg)
		b = b[start+n:]
	}
	return out
}

// reply finds the answer to one request id.
func (s *session) reply(id float64) map[string]json.RawMessage {
	s.t.Helper()
	for _, m := range s.out {
		var got float64
		if raw, ok := m["id"]; ok && json.Unmarshal(raw, &got) == nil && got == id {
			return m
		}
	}
	s.t.Fatalf("no reply with id %v in %d frames", id, len(s.out))
	return nil
}

// notice finds the first notification with the given method.
func (s *session) notice(method string) map[string]json.RawMessage {
	s.t.Helper()
	for _, m := range s.out {
		var got string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &got) == nil && got == method {
			return m
		}
	}
	s.t.Fatalf("no %s notification in %d frames", method, len(s.out))
	return nil
}

func into(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshalling %s: %v", raw, err)
	}
}

func open(uri, text string) any {
	return msg("textDocument/didOpen", nil, map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": text},
	})
}

func at(method, uri string, id, line, char int) any {
	return msg(method, id, map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     map[string]any{"line": line, "character": char},
	})
}

func msg(method string, id any, params any) any {
	m := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		m["id"] = id
	}
	return m
}

const uri = "file:///tmp/mzs-lsp-test/a.mzs"

func TestInitializeAdvertisesWhatIsImplemented(t *testing.T) {
	s := run(t, msg("initialize", 1, map[string]any{}), msg("exit", nil, nil))
	var res struct {
		Capabilities serverCapabilities `json:"capabilities"`
		ServerInfo   serverInfo         `json:"serverInfo"`
	}
	into(t, s.reply(1)["result"], &res)
	c := res.Capabilities
	if !c.HoverProvider || !c.DefinitionProvider || !c.DocumentFormattingProvider || !c.DocumentSymbolProvider {
		t.Errorf("a capability is missing: %+v", c)
	}
	if c.TextDocumentSync.Change != 2 {
		t.Errorf("sync kind = %d, want 2 (incremental)", c.TextDocumentSync.Change)
	}
	// The text on save is how an editor that only ever sends edits can bring back a
	// document whose changes the server lost.
	if !c.TextDocumentSync.Save.IncludeText {
		t.Errorf("save = %+v, want the text included", c.TextDocumentSync.Save)
	}
	if !reflect.DeepEqual(c.CodeActionProvider.CodeActionKinds, []string{"quickfix"}) {
		t.Errorf("code actions = %+v", c.CodeActionProvider)
	}
	if !reflect.DeepEqual(c.SignatureHelpProvider.TriggerCharacters, []string{"(", ","}) {
		t.Errorf("signature help = %+v", c.SignatureHelpProvider)
	}
	if res.ServerInfo.Name != "mzs" {
		t.Errorf("server name = %q", res.ServerInfo.Name)
	}
}

func TestDiagnosticsCarryTheCompilersMessage(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 1\ny = undefinedthing\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) != 1 {
		t.Fatalf("diagnostics = %+v, want exactly one", p.Diagnostics)
	}
	d := p.Diagnostics[0]
	if !strings.Contains(d.Message, "undefined variable") {
		t.Errorf("message = %q", d.Message)
	}
	if d.Severity != severityError || d.Source != "mzs" || d.Code != "name" {
		t.Errorf("severity/source/code = %d/%q/%q", d.Severity, d.Source, d.Code)
	}
	// Zero-based line 1, and the range covers the whole name rather than its first rune.
	want := rng{Start: position{Line: 1, Character: 4}, End: position{Line: 1, Character: 18}}
	if d.Range != want {
		t.Errorf("range = %+v, want %+v", d.Range, want)
	}
}

// A gated module is not an error in an editor: which flags the program will be run with
// is not something a buffer knows (§12.8).
func TestGatedModulesAreNotErrors(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "include time\ninclude io\ninclude test\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) != 0 {
		t.Errorf("diagnostics = %+v, want none", p.Diagnostics)
	}
}

// A script module is read for its exports when the program runs, and the server never
// runs a program — but the include still has to reach a loader or it is a compile error
// naming the host (§12.8). The one installed here reads nothing.
func TestAnIncludedFileIsNotAnError(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "include lib from \"./lib.mzs\"\nx = 1\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) != 0 {
		t.Errorf("diagnostics = %+v, want none", p.Diagnostics)
	}
}

// The columns the protocol counts are UTF-16 code units and the columns mzs counts are
// runes. A line of Cyrillic is where the two disagree, and where a caret lands in the
// wrong place if nobody converts.
func TestPositionsAreUTF16(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "привет = \"да\"\nx = приветик\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) != 1 {
		t.Fatalf("diagnostics = %+v, want exactly one", p.Diagnostics)
	}
	want := rng{Start: position{Line: 1, Character: 4}, End: position{Line: 1, Character: 12}}
	if p.Diagnostics[0].Range != want {
		t.Errorf("range = %+v, want %+v", p.Diagnostics[0].Range, want)
	}
}

func TestHoverKnowsMethodsBuiltinsAndModules(t *testing.T) {
	src := "include json\nx = \"да\".upper\ny = println(x)\nz = json.parse(\"{}\")\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		at("textDocument/hover", uri, 2, 1, 11), // .upper
		at("textDocument/hover", uri, 3, 2, 6),  // println
		at("textDocument/hover", uri, 4, 3, 10), // json.parse
		at("textDocument/hover", uri, 5, 0, 9),  // the module name itself
		msg("exit", nil, nil),
	)
	for _, tc := range []struct {
		id   int
		want string
	}{
		{2, "**.upper**"},
		{3, "**println**"},
		{4, "**json.parse**"},
		{5, "**module json**"},
	} {
		var h hover
		into(t, s.reply(float64(tc.id))["result"], &h)
		if !strings.HasPrefix(h.Contents.Value, tc.want) {
			t.Errorf("hover %d = %q, want it to start with %q", tc.id, h.Contents.Value, tc.want)
		}
		if h.Contents.Kind != "markdown" {
			t.Errorf("hover %d kind = %q", tc.id, h.Contents.Kind)
		}
	}
}

func TestDefinitionFindsTheDeclaration(t *testing.T) {
	src := "fn greet(name) { \"hi ${name}\" }\nx = greet(\"ann\")\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		at("textDocument/definition", uri, 2, 1, 6),
		msg("exit", nil, nil),
	)
	var loc location
	into(t, s.reply(2)["result"], &loc)
	if loc.URI != uri || loc.Range.Start.Line != 0 {
		t.Errorf("definition = %+v, want the fn on line 0 of the same file", loc)
	}
}

// What a function body binds is a local of that body (§8.2). A walk of the tree would
// report it as something the file declares, which is how a loop variable ends up in the
// outline and in top-level completion.
func TestOnlyTheTopLevelDeclares(t *testing.T) {
	src := "fn helper(x) {\n    inner = x + 1\n    inner\n}\ntop = 1\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		at("textDocument/completion", uri, 3, 4, 3),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var names []string
	for _, sym := range syms {
		names = append(names, sym.Name)
	}
	if strings.Join(names, ",") != "helper,top" {
		t.Errorf("symbols = %v, want helper,top: a body's locals are not the file's", names)
	}
	var items []completionItem
	into(t, s.reply(3)["result"], &items)
	if hasLabel(items, "inner") {
		t.Errorf("a function-local binding is offered at the top level")
	}
}

// `export` wraps the declaration it exports (§12.8), so the outline has to look through
// it or a module's whole surface goes missing from its own file.
func TestExportedDeclarationsAreDeclarations(t *testing.T) {
	src := "export fn total(xs) { xs.sum }\nexport rate = 0.2\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var names []string
	for _, sym := range syms {
		names = append(names, sym.Name)
	}
	if strings.Join(names, ",") != "total,rate" {
		t.Errorf("symbols = %v, want total,rate", names)
	}
}

// A destructuring declares every name it binds (RFC 0001, RFC 0002); an index it writes
// through declares nothing.
func TestDestructuringDeclaresItsNames(t *testing.T) {
	src := "head, *tail = [1, 2, 3]\n{name, age: a, **rest} = {name: 1, age: 2}\n[x, {y}] = [1, {y: 2}]\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var names []string
	for _, sym := range syms {
		names = append(names, sym.Name)
	}
	if strings.Join(names, ",") != "head,tail,name,a,rest,x,y" {
		t.Errorf("symbols = %v, want head,tail,name,a,rest,x,y", names)
	}
}

func TestDefinitionOpensAnIncludedFile(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib.mzs")
	if err := os.WriteFile(lib, []byte("export x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main.mzs")
	mainURI := pathToURI(main)
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(mainURI, "include lib from \"./lib.mzs\"\ny = lib\n"),
		at("textDocument/definition", mainURI, 2, 0, 9), // on the include itself
		at("textDocument/definition", mainURI, 3, 1, 5), // on a reference to it
		msg("exit", nil, nil),
	)
	for _, id := range []int{2, 3} {
		var loc location
		into(t, s.reply(float64(id))["result"], &loc)
		if loc.URI != pathToURI(lib) {
			t.Errorf("definition %d uri = %q, want %q", id, loc.URI, pathToURI(lib))
		}
	}
}

func TestCompletionAfterADotOffersMembers(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "include json\nx = json.pa\n"),
		at("textDocument/completion", uri, 2, 1, 11),
		msg("exit", nil, nil),
	)
	var items []completionItem
	into(t, s.reply(2)["result"], &items)
	if len(items) == 0 {
		t.Fatal("no completions after json.pa")
	}
	for _, it := range items {
		if !strings.HasPrefix(it.Label, "pa") {
			t.Fatalf("completion %q does not match the prefix", it.Label)
		}
	}
	if !hasLabel(items, "parse") {
		t.Errorf("json.parse is not offered: %+v", items)
	}
}

func TestCompletionAtTheTopOffersWhatIsInScope(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "fn helper(x) { x }\nhel\n"),
		at("textDocument/completion", uri, 2, 1, 3),
		msg("exit", nil, nil),
	)
	var items []completionItem
	into(t, s.reply(2)["result"], &items)
	if !hasLabel(items, "helper") {
		t.Errorf("the file's own fn is not offered: %+v", items)
	}
}

func hasLabel(items []completionItem, label string) bool {
	for _, it := range items {
		if it.Label == label {
			return true
		}
	}
	return false
}

func TestFormattingReplacesTheWholeDocument(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x=1+2\n"),
		msg("textDocument/formatting", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}),
		msg("exit", nil, nil),
	)
	var edits []textEdit
	into(t, s.reply(2)["result"], &edits)
	if len(edits) != 1 || edits[0].NewText != "x = 1 + 2\n" {
		t.Fatalf("edits = %+v", edits)
	}
	if edits[0].Range.Start != (position{}) {
		t.Errorf("the edit does not start at the top of the file: %+v", edits[0].Range)
	}
}

// A file being typed does not parse, and the answer is no edits rather than an error
// dialog on every keystroke.
func TestFormattingAnUnparsableFileChangesNothing(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = (1 +\n"),
		msg("textDocument/formatting", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}),
		msg("exit", nil, nil),
	)
	var edits []textEdit
	into(t, s.reply(2)["result"], &edits)
	if len(edits) != 0 {
		t.Errorf("edits = %+v, want none", edits)
	}
}

func TestSymbolsAreTheOutline(t *testing.T) {
	src := "include json\nrecord Money(amount, currency)\nfn total(xs) { xs.sum }\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		msg("textDocument/documentSymbol", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var names []string
	for _, s := range syms {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "json,Money,total" {
		t.Errorf("symbols = %v, want json,Money,total in source order", names)
	}
}

// What a jump selects is the name, not the body: `fn` is where the declaration starts and
// is not what anybody was looking for.
func TestDefinitionSelectsTheName(t *testing.T) {
	src := "fn greet(name) {\n    \"hi ${name}\"\n}\nx = greet(\"ann\")\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		at("textDocument/definition", uri, 2, 3, 6),
		msg("textDocument/documentSymbol", 3, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var loc location
	into(t, s.reply(2)["result"], &loc)
	want := rng{Start: position{Line: 0, Character: 3}, End: position{Line: 0, Character: 8}}
	if loc.Range != want {
		t.Errorf("definition range = %+v, want %+v (the name, not the body)", loc.Range, want)
	}
	var syms []documentSymbol
	into(t, s.reply(3)["result"], &syms)
	if len(syms) == 0 || syms[0].SelectionRange != want {
		t.Errorf("outline selection = %+v, want %+v", syms, want)
	}
}

// One malformed message is one bad message, not a dead server: the frame was read whole,
// so the stream is still aligned and the next request must still be answered.
func TestAMalformedPayloadDoesNotEndTheServer(t *testing.T) {
	var in bytes.Buffer
	writeFrame := func(body string) {
		fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(body), body)
	}
	writeFrame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	writeFrame(`{"jsonrpc":"2.0",,,`) // whole frame, broken JSON
	writeFrame(`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`)
	writeFrame(`{"jsonrpc":"2.0","method":"exit"}`)

	var out bytes.Buffer
	if err := Serve(&in, &out, "test"); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	s := &session{t: t, out: frames(t, out.Bytes())}
	// The parse error is answered with a null id, and the request after it still works.
	var sawParseError bool
	for _, m := range s.out {
		if raw, ok := m["error"]; ok && string(m["id"]) == "null" {
			sawParseError = true
			if !bytes.Contains(raw, []byte("-32700")) {
				t.Errorf("error code = %s, want -32700", raw)
			}
		}
	}
	if !sawParseError {
		t.Errorf("no parse error with a null id in %d frames", len(s.out))
	}
	if _, ok := s.reply(2)["result"]; !ok {
		t.Errorf("the request after the bad frame was not answered")
	}
}

func TestDidChangeRepublishes(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = nope\n"),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": 2},
			"contentChanges": []any{map[string]any{"text": "x = 1\n"}},
		}),
		msg("exit", nil, nil),
	)
	var last publishDiagnosticsParams
	for _, m := range s.out {
		var method string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &method) == nil && method == "textDocument/publishDiagnostics" {
			into(t, m["params"], &last)
		}
	}
	if len(last.Diagnostics) != 0 {
		t.Errorf("the fixed document still has diagnostics: %+v", last.Diagnostics)
	}
	if last.Version != 2 {
		t.Errorf("version = %d, want 2", last.Version)
	}
}

func TestDidCloseClearsTheDiagnostics(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = nope\n"),
		msg("textDocument/didClose", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}),
		msg("exit", nil, nil),
	)
	var last publishDiagnosticsParams
	for _, m := range s.out {
		var method string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &method) == nil && method == "textDocument/publishDiagnostics" {
			into(t, m["params"], &last)
		}
	}
	if len(last.Diagnostics) != 0 {
		t.Errorf("closing left %d diagnostics behind", len(last.Diagnostics))
	}
}

// A JSON-RPC response carries exactly one of `result` and `error`, and a success with
// nothing to say still carries `result: null`. `shutdown` is that reply.
func TestAResponseCarriesExactlyOneOfResultAndError(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		msg("shutdown", 2, nil),
		msg("exit", nil, nil),
	)
	reply := s.reply(2)
	raw, ok := reply["result"]
	if !ok || string(raw) != "null" {
		t.Errorf("shutdown result = %s (present=%v), want null", raw, ok)
	}
	if _, bad := reply["error"]; bad {
		t.Errorf("a success reply also carries an error: %v", reply)
	}

	s2 := run(t,
		msg("initialize", 1, map[string]any{}),
		msg("textDocument/nothing", 2, map[string]any{}),
		msg("exit", nil, nil),
	)
	if _, has := s2.reply(2)["result"]; has {
		t.Errorf("an error reply carries a result member: %v", s2.reply(2))
	}
}

func TestUnknownRequestIsAnErrorAndUnknownNotificationIsNot(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		msg("textDocument/somethingElse", nil, map[string]any{}),
		msg("textDocument/somethingElse", 2, map[string]any{}),
		msg("exit", nil, nil),
	)
	reply := s.reply(2)
	if _, ok := reply["error"]; !ok {
		t.Errorf("an unknown request was not answered with an error: %v", reply)
	}
	if len(s.out) != 2 {
		t.Errorf("frames = %d, want 2: the notification must be ignored silently", len(s.out))
	}
}

// Between `shutdown` and `exit` a server does no more work: that is the difference
// between "we are finishing" and "we are gone".
func TestShutdownRefusesFurtherWork(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		msg("shutdown", 2, nil),
		at("textDocument/hover", uri, 3, 0, 0),
		msg("exit", nil, nil),
	)
	if _, ok := s.reply(2)["error"]; ok {
		t.Errorf("shutdown itself was refused")
	}
	if _, ok := s.reply(3)["error"]; !ok {
		t.Errorf("a request after shutdown was answered: %v", s.reply(3))
	}
}

// The server compiles; it never runs a program. The filesystem it installs exists to make
// `include io` compile (§12.8) and answers every call with a refusal, which is the promise
// "an editor does not read your files on your behalf" stated where it can be checked.
func TestTheServersFilesystemReadsNothing(t *testing.T) {
	fs := checkFS{}
	if _, err := fs.Open("x"); err == nil {
		t.Error("Open succeeded")
	}
	if _, err := fs.Create("x"); err == nil {
		t.Error("Create succeeded")
	}
	if _, err := fs.Append("x"); err == nil {
		t.Error("Append succeeded")
	}
	if _, _, _, err := fs.Stat("x"); err == nil {
		t.Error("Stat succeeded")
	}
	if _, err := fs.List("."); err == nil {
		t.Error("List succeeded")
	}
}

// A request whose params are not what the method takes is answered, not ignored: a client
// waiting on an id it never gets back is a client that has stopped working.
func TestBadParamsAreAnswered(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		msg("textDocument/hover", 2, "not an object"),
		msg("textDocument/didOpen", nil, "not an object either"),
		msg("exit", nil, nil),
	)
	reply := s.reply(2)
	if _, ok := reply["error"]; !ok {
		t.Errorf("bad params were not answered with an error: %v", reply)
	}
	// The malformed *notification* is dropped in silence — there is no id to answer to —
	// and the server is still alive to say so.
	if len(s.out) != 2 {
		t.Errorf("frames = %d, want 2", len(s.out))
	}
}

// Recovery finds more than one error in a file (§17), and an editor shows all of them.
func TestEveryCompileErrorBecomesADiagnostic(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = nope\ny = alsonope\nz = stillnope\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) != 3 {
		t.Fatalf("diagnostics = %+v, want three", p.Diagnostics)
	}
	for i, want := range []string{"nope", "alsonope", "stillnope"} {
		if !strings.Contains(p.Diagnostics[i].Message, want) {
			t.Errorf("diagnostic %d = %q, want it to name %q", i, p.Diagnostics[i].Message, want)
		}
	}
}

// A warning is a warning, not an error: §11.5's regex note and the §17 shadowing warnings
// have to reach the editor at their own severity or they read as breakage.
func TestWarningsArriveAsWarnings(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "include json\ninclude json\nx = 1\n"),
		msg("exit", nil, nil),
	)
	var p publishDiagnosticsParams
	into(t, s.notice("textDocument/publishDiagnostics")["params"], &p)
	if len(p.Diagnostics) == 0 {
		t.Fatal("the second include of one module produced no diagnostic")
	}
	for _, d := range p.Diagnostics {
		if d.Severity != severityWarning {
			t.Errorf("severity = %d, want %d (a warning): %q", d.Severity, severityWarning, d.Message)
		}
	}
}

// Hover on nothing is nothing: a cursor in whitespace, on a number, past the end of a
// line. Each of these is a null answer rather than a made-up one.
func TestHoverOnNothing(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 42\n"),
		at("textDocument/hover", uri, 2, 0, 2),   // the '='
		at("textDocument/hover", uri, 3, 0, 5),   // inside the number
		at("textDocument/hover", uri, 4, 9, 0),   // past the end of the document
		at("textDocument/hover", uri, 5, 0, 200), // past the end of the line
		msg("exit", nil, nil),
	)
	for _, id := range []int{2, 3, 4, 5} {
		if raw := s.reply(float64(id))["result"]; string(raw) != "null" {
			t.Errorf("hover %d = %s, want null", id, raw)
		}
	}
}

// Every request against a document the server has never been told about answers emptily
// rather than failing: a client may ask about a buffer it has just closed.
func TestRequestsAboutAnUnknownDocument(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		at("textDocument/hover", uri, 2, 0, 0),
		at("textDocument/definition", uri, 3, 0, 0),
		at("textDocument/completion", uri, 4, 0, 0),
		msg("textDocument/documentSymbol", 5, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("textDocument/formatting", 6, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	for _, id := range []int{2, 3, 4, 5, 6} {
		if _, bad := s.reply(float64(id))["error"]; bad {
			t.Errorf("request %d failed instead of answering emptily", id)
		}
	}
}

func TestURIRoundTrip(t *testing.T) {
	for _, path := range []string{"/tmp/a b/файл.mzs", "/tmp/plain.mzs"} {
		if got := uriToPath(pathToURI(path)); got != path {
			t.Errorf("uriToPath(pathToURI(%q)) = %q", path, got)
		}
	}
	if got := uriToPath("untitled:Untitled-1"); got != "" {
		t.Errorf("a non-file URI has no path, got %q", got)
	}
}

// RFC 0019 §2: a `##` run above a declaration is what hover and completion say about it,
// in the file that declares it and in a file that includes it.
func TestDocCommentsReachHoverAndCompletion(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib.mzs")
	libSrc := "## Total of a cart.\n## Raises \"billing\".\nexport fn total(items, cur = \"USD\") { items.len }\n\n## Not exported.\nfn hidden() { 0 }\n"
	if err := os.WriteFile(lib, []byte(libSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	mainURI := pathToURI(filepath.Join(dir, "main.mzs"))
	// typing is a document mid-edit: it does not parse, and completion after `lib.` is
	// asked for exactly then.
	typingURI := pathToURI(filepath.Join(dir, "typing.mzs"))
	src := "include lib from \"./lib.mzs\"\n## Twice x.\nfn double(x) { x * 2 }\ny = double(lib.total([]))\nw = dou\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(mainURI, src),
		open(typingURI, "include lib from \"./lib.mzs\"\nz = lib.\n"),
		at("textDocument/hover", mainURI, 2, 3, 5),        // double
		at("textDocument/hover", mainURI, 3, 3, 17),       // lib.total
		at("textDocument/completion", typingURI, 4, 1, 8), // lib.
		at("textDocument/completion", mainURI, 5, 4, 7),   // dou
		msg("exit", nil, nil),
	)
	var h hover
	into(t, s.reply(2)["result"], &h)
	if want := "**fn double(x)**  \nin this file\n\nTwice x."; h.Contents.Value != want {
		t.Errorf("hover on a local fn = %q, want %q", h.Contents.Value, want)
	}
	into(t, s.reply(3)["result"], &h)
	if want := "**fn total(items, cur = \"USD\")**  \nfrom \"./lib.mzs\"\n\nTotal of a cart.\nRaises \"billing\"."; h.Contents.Value != want {
		t.Errorf("hover on an included member = %q, want %q", h.Contents.Value, want)
	}

	var items []completionItem
	into(t, s.reply(4)["result"], &items)
	if len(items) != 1 || items[0].Label != "total" {
		t.Fatalf("completion after lib. = %+v, want only the export total", items)
	}
	if items[0].Detail != "fn total(items, cur = \"USD\")" || items[0].Documentation == nil ||
		items[0].Documentation.Value != "Total of a cart.\nRaises \"billing\"." {
		t.Errorf("lib.total completion = %+v", items[0])
	}

	into(t, s.reply(5)["result"], &items)
	found := false
	for _, it := range items {
		if it.Label == "double" {
			found = true
			if it.Documentation == nil || it.Documentation.Value != "Twice x." {
				t.Errorf("double completion = %+v, want its doc comment", it)
			}
		}
	}
	if !found {
		t.Errorf("double is not offered: %+v", items)
	}
}

// An include path is resolved by the CLI loader's rules: `./` is a neighbour confined to
// the document's directory, and a bare name is a library on $MZSPATH, never the
// neighbour that happens to share its name.
func TestIncludeDocsFollowTheLoaderRules(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	libs := filepath.Join(base, "libs")
	for _, d := range []string{proj, libs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, src string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(libs, "money.mzs"), "## From the library.\nexport fn add(a, b) { a }\n")
	write(filepath.Join(proj, "money.mzs"), "## The neighbour, not the library.\nexport fn add(a, b) { a }\n")
	write(filepath.Join(base, "outside.mzs"), "## Outside the tree.\nexport fn add(a, b) { a }\n")
	if err := os.Symlink(filepath.Join(base, "outside.mzs"), filepath.Join(proj, "link.mzs")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	t.Setenv("MZSPATH", libs)

	mainURI := pathToURI(filepath.Join(proj, "main.mzs"))
	src := "include lib from \"money\"\n" +
		"include near from \"./money.mzs\"\n" +
		"include up from \"../outside.mzs\"\n" +
		"include link from \"./link.mzs\"\n" +
		"a = lib.add(1, 2)\nb = near.add(1, 2)\nc = up.add(1, 2)\nd = link.add(1, 2)\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(mainURI, src),
		at("textDocument/hover", mainURI, 2, 4, 9),
		at("textDocument/hover", mainURI, 3, 5, 10),
		at("textDocument/hover", mainURI, 4, 6, 8),
		at("textDocument/hover", mainURI, 5, 7, 10),
		at("textDocument/definition", mainURI, 6, 0, 9),
		msg("exit", nil, nil),
	)
	hoverOf := func(id int) string {
		var h hover
		into(t, s.reply(float64(id))["result"], &h)
		return h.Contents.Value
	}
	if got := hoverOf(2); !strings.Contains(got, "From the library.") {
		t.Errorf("a library name = %q, want the $MZSPATH file's doc", got)
	}
	if got := hoverOf(3); !strings.Contains(got, "The neighbour, not the library.") {
		t.Errorf("a ./ path = %q, want the neighbour's doc", got)
	}
	for _, id := range []int{4, 5} {
		if got := hoverOf(id); strings.Contains(got, "Outside the tree.") {
			t.Errorf("hover %d read a file outside the document's directory: %q", id, got)
		}
	}
	var loc location
	into(t, s.reply(6)["result"], &loc)
	if want := pathToURI(filepath.Join(libs, "money.mzs")); loc.URI != want {
		t.Errorf("definition of a library include = %q, want %q", loc.URI, want)
	}
}

// A module one directory down may include `../common.mzs` when the script the CLI starts
// is above it; the workspace folder is the root that allows that, and nothing outside it
// is read. On $MZSPATH the first directory with something under the name answers, even
// when that something cannot be read; `name/main.mzs` is the second layout; a name with
// `.mzs` or `..` in it is not a library name.
func TestIncludeRootsAndLibraryLayouts(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	sub := filepath.Join(proj, "sub")
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	for _, d := range []string{sub, a, b, filepath.Join(b, "pkg")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, src string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	doc := func(text string) string { return "## " + text + "\nexport fn f() { 1 }\n" }
	write(filepath.Join(proj, "common.mzs"), doc("Common."))
	write(filepath.Join(base, "outside.mzs"), doc("Outside."))
	write(filepath.Join(base, "secret.mzs"), doc("Secret."))
	write(filepath.Join(b, "money.mzs"), doc("Later money."))
	write(filepath.Join(b, "pkg", "main.mzs"), doc("Package entry."))
	if err := os.Symlink(filepath.Join(base, "secret.mzs"), filepath.Join(a, "money.mzs")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	t.Setenv("MZSPATH", a+string(os.PathListSeparator)+b)

	src := "include common from \"../common.mzs\"\n" +
		"include outside from \"../../outside.mzs\"\n" +
		"include money from \"money\"\n" +
		"include pkg from \"pkg\"\n" +
		"include ext from \"pkg.mzs\"\n" +
		"include climb from \"pkg/../money\"\n" +
		"x = [common.f, outside.f, money.f, pkg.f, ext.f, climb.f]\n"
	workerURI := pathToURI(filepath.Join(sub, "worker.mzs"))
	hovers := func(init map[string]any) []string {
		s := run(t,
			msg("initialize", 1, init),
			open(workerURI, src),
			at("textDocument/hover", workerURI, 2, 6, 12), // common.f
			at("textDocument/hover", workerURI, 3, 6, 23), // outside.f
			at("textDocument/hover", workerURI, 4, 6, 32), // money.f
			at("textDocument/hover", workerURI, 5, 6, 39), // pkg.f
			at("textDocument/hover", workerURI, 6, 6, 46), // ext.f
			at("textDocument/hover", workerURI, 7, 6, 55), // climb.f
			msg("exit", nil, nil),
		)
		var out []string
		for id := 2; id <= 7; id++ {
			var h hover
			into(t, s.reply(float64(id))["result"], &h)
			out = append(out, h.Contents.Value)
		}
		return out
	}

	got := hovers(map[string]any{"rootUri": pathToURI(proj)})
	if !strings.Contains(got[0], "Common.") {
		t.Errorf("../common.mzs inside the workspace = %q, want its doc", got[0])
	}
	if strings.Contains(got[1], "Outside.") {
		t.Errorf("a path out of the workspace was read: %q", got[1])
	}
	if strings.Contains(got[2], "Secret.") || strings.Contains(got[2], "Later money.") {
		t.Errorf("money resolved past the first directory that claims it: %q", got[2])
	}
	if !strings.Contains(got[3], "Package entry.") {
		t.Errorf("pkg = %q, want pkg/main.mzs", got[3])
	}
	for i, name := range map[int]string{4: "pkg.mzs", 5: "pkg/../money"} {
		if strings.Contains(got[i], "##") || strings.Contains(got[i], "entry") || strings.Contains(got[i], "money.") {
			t.Errorf("%s is not a library name, got %q", name, got[i])
		}
	}

	// With no workspace, the document's own directory is the root.
	if got := hovers(map[string]any{}); strings.Contains(got[0], "Common.") {
		t.Errorf("../ with no workspace = %q, want it refused", got[0])
	}

	// With proj/sub a workspace folder of its own inside proj, the outer folder is the
	// root: the script that includes sub/worker.mzs may be proj/main.mzs.
	folders := []map[string]any{{"uri": pathToURI(sub), "name": "sub"}, {"uri": pathToURI(proj), "name": "proj"}}
	got = hovers(map[string]any{"workspaceFolders": folders})
	if !strings.Contains(got[0], "Common.") {
		t.Errorf("../common.mzs under nested workspace folders = %q, want its doc", got[0])
	}
	if strings.Contains(got[1], "Outside.") {
		t.Errorf("nested folders let a path out of the workspace: %q", got[1])
	}
}

// A frame whose JSON cannot be read may have been a document change, and nothing will
// repeat it. No part of it can rule that out — a member after the break could name
// didChange, or an escape could spell it — so every open document is taken as behind
// the editor until it sends the whole text.
func TestAMalformedChangeLosesTheDocuments(t *testing.T) {
	var in bytes.Buffer
	send := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	raw := func(body string) { fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(body), body) }
	change := func(version int, changes ...any) any {
		return msg("textDocument/didChange", nil, map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": version},
			"contentChanges": changes,
		})
	}
	send(msg("initialize", 1, map[string]any{}))
	send(open(uri, "x = 1\n"))
	// It names hover first, but a later member names didChange: the document is lost.
	raw(`{"method":"textDocument/hover","params":{,},"method":"textDocument/didChange"}`)
	send(at("textDocument/hover", uri, 2, 0, 0))
	send(change(2, map[string]any{"text": "x = 1\n"}))
	send(at("textDocument/hover", uri, 5, 0, 0))
	raw(`{"jsonrpc":"2.0","method":"textDocument/did\u0043hange","params":{,,}`)
	// An edit away from `x`, so hover would still find it if the edit were applied.
	send(change(3, map[string]any{
		"range": map[string]any{"start": map[string]any{"line": 1, "character": 0}, "end": map[string]any{"line": 1, "character": 0}},
		"text":  "y = 2\n",
	}))
	send(at("textDocument/hover", uri, 3, 0, 0))
	send(change(4, map[string]any{"text": "x = 1\n"}))
	send(at("textDocument/hover", uri, 4, 0, 0))
	// It parses, but with no method and no id it is no message: lost again.
	raw(`{"jsonrpc":"2.0","params":{"textDocument":{"uri":"` + uri + `","version":5},"contentChanges":[]}}`)
	send(change(6, map[string]any{
		"range": map[string]any{"start": map[string]any{"line": 1, "character": 0}, "end": map[string]any{"line": 1, "character": 0}},
		"text":  "y = 2\n",
	}))
	send(at("textDocument/hover", uri, 6, 0, 0))
	// A save with text brings it back, as the server asks for text on every save.
	send(msg("textDocument/didSave", nil, map[string]any{"textDocument": map[string]any{"uri": uri}, "text": "zz = 1\n"}))
	send(at("textDocument/hover", uri, 7, 0, 0))
	send(at("textDocument/hover", uri, 9, 1, 0)) // where the ranged edit would have put `y`
	// An unknown notification that names a method is ignored, not taken as a change.
	send(msg("$/unknownNotification", nil, map[string]any{}))
	send(at("textDocument/hover", uri, 8, 0, 0))
	send(msg("exit", nil, nil))

	var out bytes.Buffer
	if err := Serve(&in, &out, "test"); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	s := &session{t: t, out: frames(t, out.Bytes())}
	for id, wantNull := range map[float64]bool{2: true, 5: false, 3: true, 4: false, 6: true, 7: false, 8: false, 9: true} {
		if got := string(s.reply(id)["result"]) == "null"; got != wantNull {
			t.Errorf("hover %v: null = %v, want %v", id, got, wantNull)
		}
	}
	// The save's text, not the one from before the loss or with the lost edit replayed.
	for _, id := range []float64{7, 8} {
		if r := hoverRange(t, s, id); r == nil || r.End.Character != 2 {
			t.Errorf("hover %v = %+v, want the span of `zz`", id, r)
		}
	}
}

// A didSave that carries text brings a lost document's text back, but not its version,
// which the change the server missed would have set. Requests are answered from the
// text again, but until the next change names a version no quick fix is offered and
// diagnostics are published with no version.
func TestASaveAfterALostChangeLeavesTheVersionUnknown(t *testing.T) {
	text := "def f(x) { x }\n" // a fixable diagnostic: `def` is `fn`
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 1\n"),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": "not a list",
		}),
		msg("textDocument/didSave", nil, map[string]any{"textDocument": map[string]any{"uri": uri}, "text": text}),
		at("textDocument/completion", uri, 2, 0, 0),
		actionsAt(3, uri, 0, 1, 0, 1),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 5},
			"contentChanges": []any{map[string]any{
				"range": map[string]any{"start": map[string]any{"line": 1, "character": 0}, "end": map[string]any{"line": 1, "character": 0}},
				"text":  "y = 2\n",
			}},
		}),
		actionsAt(4, uri, 0, 1, 0, 1),
		msg("exit", nil, nil),
	)
	pubs := wirePublishes(t, s)
	// open (v1), lost (cleared), save (unversioned, the `def` diagnostic), change (v5).
	if len(pubs) != 4 {
		t.Fatalf("%d publishes: %+v", len(pubs), pubs)
	}
	if p := pubs[1]; p.Version != nil || len(p.Diagnostics) != 0 {
		t.Errorf("the lost document's clear = %+v, want no version and no diagnostics", p)
	}
	if p := pubs[2]; p.Version != nil || len(p.Diagnostics) == 0 {
		t.Errorf("after the save = %+v, want no version and the diagnostic", p)
	}
	if p := pubs[3]; p.Version == nil || *p.Version != 5 || len(p.Diagnostics) == 0 {
		t.Errorf("after the change = %+v, want version 5", p)
	}
	if raw := string(s.reply(2)["result"]); raw == "null" || raw == "[]" {
		t.Errorf("completion after the save = %s, want an answer from the saved text", raw)
	}
	var before, after []codeAction
	into(t, s.reply(3)["result"], &before)
	into(t, s.reply(4)["result"], &after)
	if len(before) != 0 {
		t.Errorf("quick fixes with the version unknown = %+v, want none", before)
	}
	if len(after) == 0 {
		t.Errorf("no quick fix after the versioned change")
	}
}

// hoverRange is the range of the hover answering id, or nil when there is none.
func hoverRange(t *testing.T, s *session, id float64) *rng {
	t.Helper()
	var h *hover
	into(t, s.reply(id)["result"], &h)
	if h == nil {
		return nil
	}
	return h.Range
}

// wirePublish is a publishDiagnostics as sent, with Version a pointer so that an
// omitted version is told apart from 0.
type wirePublish struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version"`
	Diagnostics []diagnostic `json:"diagnostics"`
}

func wirePublishes(t *testing.T, s *session) []wirePublish {
	t.Helper()
	var pubs []wirePublish
	for _, m := range s.out {
		var method string
		if raw, ok := m["method"]; ok && json.Unmarshal(raw, &method) == nil && method == "textDocument/publishDiagnostics" {
			var p wirePublish
			into(t, m["params"], &p)
			pubs = append(pubs, p)
		}
	}
	return pubs
}

// A didChange that decodes but leaves out what the protocol requires — the URI, the
// version, the list of changes, or a change's text — is not taken as "no edit": the
// document is lost until the editor sends the whole text, as for one that does not
// decode. With no URI, every open document is.
func TestAnIncompleteChangeLosesTheDocument(t *testing.T) {
	edit := map[string]any{
		"range": map[string]any{"start": map[string]any{"line": 1, "character": 0}, "end": map[string]any{"line": 1, "character": 0}},
		"text":  "y = 2\n",
	}
	for name, params := range map[string]map[string]any{
		"no version":        {"textDocument": map[string]any{"uri": uri}, "contentChanges": []any{edit}},
		"no uri":            {"textDocument": map[string]any{"version": 2}, "contentChanges": []any{edit}},
		"no contentChanges": {"textDocument": map[string]any{"uri": uri, "version": 2}},
		"null changes":      {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": nil},
		"a change with no text": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": edit["range"]},
		}},
		"a range with no start": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{"end": map[string]any{"line": 0, "character": 1}}, "text": "y"},
		}},
		"a negative line": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{
				"start": map[string]any{"line": -1, "character": 0},
				"end":   map[string]any{"line": 0, "character": 1},
			}, "text": "y"},
		}},
		"a negative character": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{
				"start": map[string]any{"line": 0, "character": -1},
				"end":   map[string]any{"line": 0, "character": 1},
			}, "text": "y"},
		}},
		"a range that ends before it starts": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{
				"start": map[string]any{"line": 0, "character": 1},
				"end":   map[string]any{"line": 0, "character": 0},
			}, "text": "y"},
		}},
		"a character that is not a number": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{
				"start": map[string]any{"line": 0, "character": "0"},
				"end":   map[string]any{"line": 0, "character": 1},
			}, "text": "y"},
		}},
		"a whole text that is not a string": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"text": 7},
		}},
		"a position with no character": {"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
			map[string]any{"range": map[string]any{
				"start": map[string]any{"line": 0},
				"end":   map[string]any{"line": 0, "character": 1},
			}, "text": "y"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := run(t,
				msg("initialize", 1, map[string]any{}),
				open(uri, "x = 1\n"),
				msg("textDocument/didChange", nil, params),
				at("textDocument/hover", uri, 2, 0, 0),
				msg("textDocument/didChange", nil, map[string]any{
					"textDocument":   map[string]any{"uri": uri, "version": 3},
					"contentChanges": []any{map[string]any{"text": "zz = 1\n"}},
				}),
				at("textDocument/hover", uri, 3, 0, 0),
				msg("exit", nil, nil),
			)
			if raw := string(s.reply(2)["result"]); raw != "null" {
				t.Errorf("hover after the incomplete change = %s, want null", raw)
			}
			// The span is the new text's `zz`, not the old `x`.
			if r := hoverRange(t, s, 3); r == nil || r.End.Character != 2 {
				t.Errorf("hover after the whole text = %+v, want the span of `zz`", r)
			}
		})
	}
	// A whole-text change later in the same batch makes an invalid range before it moot.
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 1\n"),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
				map[string]any{"range": map[string]any{
					"start": map[string]any{"line": -1, "character": 0},
					"end":   map[string]any{"line": 0, "character": 1},
				}, "text": "y"},
				map[string]any{"text": "zz = 1\n"},
				map[string]any{"range": map[string]any{
					"start": map[string]any{"line": 1, "character": 0},
					"end":   map[string]any{"line": 1, "character": 0},
				}, "text": "w = 2\n"},
			},
		}),
		at("textDocument/hover", uri, 2, 0, 0),
		at("textDocument/hover", uri, 3, 1, 0),
		msg("exit", nil, nil),
	)
	if r := hoverRange(t, s, 2); r == nil || r.End.Character != 2 {
		t.Errorf("hover after a batch ending in the whole text = %+v, want the span of `zz`", r)
	}
	if r := hoverRange(t, s, 3); r == nil || r.End.Character != 1 {
		t.Errorf("hover on the edit after the whole text = %+v, want the span of `w`", r)
	}
	// So does an earlier entry that does not even decode: a character sent as a string,
	// or a change that is not an object.
	s = run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 1\n"),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{
				map[string]any{"range": map[string]any{
					"start": map[string]any{"line": 0, "character": "0"},
					"end":   map[string]any{"line": 0, "character": 1},
				}, "text": "y"},
				42,
				map[string]any{"text": "zz = 1\n"},
			},
		}),
		at("textDocument/hover", uri, 2, 0, 0),
		msg("exit", nil, nil),
	)
	if r := hoverRange(t, s, 2); r == nil || r.End.Character != 2 {
		t.Errorf("hover after undecodable entries then the whole text = %+v, want the span of `zz`", r)
	}
	// An empty list is a change with no edits, which the protocol allows.
	s = run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "x = 1\n"),
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{},
		}),
		at("textDocument/hover", uri, 2, 0, 0),
		msg("exit", nil, nil),
	)
	if raw := string(s.reply(2)["result"]); raw == "null" {
		t.Errorf("hover after an empty change list = null")
	}
}

// A const shows as one (RFC 0004): `const name` on hover, a constant in the outline, and
// every name a destructuring const binds, including from behind `export`.
func TestConstInHoverAndOutline(t *testing.T) {
	src := "## The rate.\nconst rate = 0.2\nexport const lo, hi = [1, 9]\nx = rate * lo\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		at("textDocument/hover", uri, 2, 3, 5),
		msg("textDocument/documentSymbol", 3, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var h hover
	into(t, s.reply(2)["result"], &h)
	if !strings.Contains(h.Contents.Value, "const rate") || !strings.Contains(h.Contents.Value, "The rate.") {
		t.Errorf("hover = %q, want it to say const rate with its doc comment", h.Contents.Value)
	}
	var syms []documentSymbol
	into(t, s.reply(3)["result"], &syms)
	var got []string
	for _, sym := range syms {
		got = append(got, fmt.Sprintf("%s:%d", sym.Name, sym.Kind))
	}
	if want := "rate:14,lo:14,hi:14,x:13"; strings.Join(got, ",") != want {
		t.Errorf("symbols = %v, want %s", got, want)
	}
}

// The lexer drops a byte-order mark before it counts offsets, so the outline's details
// read the defaults they quote from the text without it.
func TestEnumOutlineAfterAByteOrderMark(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "\ufeffenum E { V(x=42) }\n"),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var got []string
	for _, sym := range syms {
		got = append(got, sym.Detail)
	}
	if want := "enum E { V(x = 42) },E.V(x = 42)"; strings.Join(got, ",") != want {
		t.Errorf("details = %v, want %s", got, want)
	}
}

// An enum is in the outline with each of its variants after it, under the editor's enum
// and enum-member kinds, and completion offers them the same way (RFC 0005).
func TestEnumIsInTheOutline(t *testing.T) {
	src := "## Shapes.\nenum Shape {\n  Circle(r)\n  Empty\n}\nx = 1\n\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, src),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		at("textDocument/completion", uri, 3, 6, 0),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var got []string
	for _, sym := range syms {
		got = append(got, fmt.Sprintf("%s/%d/%s", sym.Name, sym.Kind, sym.Detail))
	}
	want := "Shape/10/enum Shape { Circle(r), Empty },Circle/22/Shape.Circle(r),Empty/22/Shape.Empty(),x/13/x"
	if strings.Join(got, ",") != want {
		t.Errorf("symbols = %v, want %s", got, want)
	}
	if len(syms) > 1 && syms[1].SelectionRange.Start != (position{Line: 2, Character: 2}) {
		t.Errorf("Circle selects %+v, want its name at 2:2", syms[1].SelectionRange)
	}
	var items []completionItem
	into(t, s.reply(3)["result"], &items)
	kinds := map[string]int{}
	for _, it := range items {
		kinds[it.Label] = it.Kind
	}
	if kinds["Shape"] != kindEnum || kinds["Circle"] != kindEnumMember || kinds["Empty"] != kindEnumMember {
		t.Errorf("completion kinds = Shape:%d Circle:%d Empty:%d, want %d, %d, %d",
			kinds["Shape"], kinds["Circle"], kinds["Empty"], kindEnum, kindEnumMember, kindEnumMember)
	}
}

// Completion after an included module's name offers its enum and variants under the
// editor's enum kinds, as completion in the module's own file does (RFC 0005).
func TestCompletionOfAnIncludedEnum(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shapes.mzs"), []byte("export enum Shape { Circle(r), Empty }\nexport record Box(w)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainURI := pathToURI(filepath.Join(dir, "main.mzs"))
	src := "include shapes from \"./shapes.mzs\"\nx = shapes.\n"
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(mainURI, src),
		at("textDocument/completion", mainURI, 2, 1, 11),
		msg("exit", nil, nil),
	)
	var items []completionItem
	into(t, s.reply(2)["result"], &items)
	kinds := map[string]int{}
	for _, it := range items {
		kinds[it.Label] = it.Kind
	}
	if kinds["Shape"] != kindEnum || kinds["Circle"] != kindEnumMember || kinds["Empty"] != kindEnumMember || kinds["Box"] != kindStruct {
		t.Errorf("completion kinds = Shape:%d Circle:%d Empty:%d Box:%d, want %d, %d, %d, %d",
			kinds["Shape"], kinds["Circle"], kinds["Empty"], kinds["Box"], kindEnum, kindEnumMember, kindEnumMember, kindStruct)
	}
}

// The outline shows a parameter's contract (RFC 0010), the way the signature does.
func TestOutlineShowsContracts(t *testing.T) {
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, "fn pay(amount: int, to: string? = nil) { amount }\nrecord Money(a: number)\n"),
		msg("textDocument/documentSymbol", 2, map[string]any{"textDocument": map[string]any{"uri": uri}}),
		msg("exit", nil, nil),
	)
	var syms []documentSymbol
	into(t, s.reply(2)["result"], &syms)
	var got []string
	for _, sym := range syms {
		got = append(got, sym.Detail)
	}
	if want := "fn pay(amount: int, to: string? = …)|record Money(a: number)"; strings.Join(got, "|") != want {
		t.Errorf("details = %v, want %s", got, want)
	}
}
