package lsp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"mzs/internal/printer"
)

// Serve runs the language server over r and w until the client closes the stream or
// asks it to exit. It returns nil for a clean shutdown.
//
// Version is what the client shows in its server list; the CLI passes the binary's.
func Serve(r io.Reader, w io.Writer, version string) error {
	s := &server{conn: newConn(r, w), docs: map[string]*document{}, version: version}
	return s.loop()
}

type server struct {
	conn    *conn
	version string

	mu   sync.Mutex
	docs map[string]*document
	// roots are the workspace folders the client named in `initialize`, as paths. They
	// bound a `../` include the way the CLI's script root does (resolveInclude).
	roots []string
	// versionedEdits says the client applies a workspace edit that names a document
	// version, and refuses one whose version is stale.
	versionedEdits bool
	// prepareRename says the client asks whether a rename is possible before asking
	// for the new name.
	prepareRename bool

	// shutdown records the client's `shutdown` request. The protocol says a server must
	// refuse work after it and wait for `exit`, which is the difference between "we are
	// finishing" and "we are gone".
	shutdown bool
}

// errExit ends the loop on the client's `exit` notification.
var errExit = errors.New("exit")

func (s *server) loop() error {
	for {
		req, err := s.conn.read()
		if errors.Is(err, errBadPayload) {
			// One message did not parse. The frame was whole, so the stream is still
			// aligned: answer the way JSON-RPC says to — a parse error with a null id —
			// and go back for the next one. Exiting here would cost the editor every
			// feature until it restarted the server, over one bad message.
			// The message may have been a document change, and nothing will repeat it.
			// Nothing in a payload that did not parse can rule that out — a member after
			// the break could name the method — so every open document is taken as
			// behind the editor until it sends the whole text.
			s.lose(nil)
			if werr := s.conn.replyError(nil, codeParseError, "mzs lsp: "+err.Error()); werr != nil {
				return werr
			}
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// The client went away without saying goodbye, which is what happens
				// when an editor is killed. There is nothing left to answer to.
				return nil
			}
			return err
		}
		if err := s.handle(req); err != nil {
			if errors.Is(err, errExit) {
				return nil
			}
			return err
		}
	}
}

func (s *server) handle(req *request) error {
	if s.shutdown && req.Method != "exit" {
		// Between `shutdown` and `exit` the server does no more work (LSP lifecycle).
		if len(req.ID) == 0 {
			return nil
		}
		return s.conn.replyError(req.ID, codeInvalid, "mzs lsp: shutdown has been requested")
	}
	switch req.Method {
	case "initialize":
		var p initializeParams
		// A client that sends no workspace, or one this server cannot read, gets a
		// server that bounds includes by each document's own directory.
		if unmarshal(req.Params, &p) == nil {
			s.setRoots(p)
			s.versionedEdits = p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges
			s.prepareRename = p.Capabilities.TextDocument.Rename.PrepareSupport
		}
		var renameProvider any = true
		if s.prepareRename {
			renameProvider = renameOptions{PrepareProvider: true}
		}
		return s.conn.reply(req.ID, initializeResult{
			Capabilities: serverCapabilities{
				TextDocumentSync: textDocumentSyncOptions{
					OpenClose: true,
					Change:    2, // only the edited spans
					Save:      saveOptions{IncludeText: true},
				},
				HoverProvider:              true,
				DefinitionProvider:         true,
				DocumentFormattingProvider: true,
				DocumentSymbolProvider:     true,
				CompletionProvider:         completionOptions{TriggerCharacters: []string{"."}},
				CodeActionProvider:         codeActionOptions{CodeActionKinds: []string{"quickfix"}},
				SignatureHelpProvider: signatureHelpOptions{
					TriggerCharacters:   []string{"(", ","},
					RetriggerCharacters: []string{")"},
				},
				ReferencesProvider: true,
				RenameProvider:     renameProvider,
			},
			ServerInfo: serverInfo{Name: "mzs", Version: s.version},
		})
	case "initialized":
		return nil
	case "shutdown":
		s.shutdown = true
		return s.conn.reply(req.ID, nil)
	case "exit":
		return errExit

	case "textDocument/didOpen":
		var p didOpenParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := newDocument(p.TextDocument.URI, p.TextDocument.Text, p.TextDocument.Version)
		s.put(d)
		return s.publish(d)

	case "textDocument/didChange":
		uri, version, changes, err := readChange(req.Params)
		if err != nil {
			s.lose(req.Params)
			return s.badParams(req, err)
		}
		d := s.get(uri)
		if d == nil {
			// Never opened: the server has no text for ranged changes to apply to, only
			// for one that carries the whole text.
			d = newDocument(uri, "", version)
			d.lost = true
			s.put(d)
		}
		// Incremental sync: each change is a span of the text as the changes before it
		// left it, so they apply in order (RFC 0019 §5). readChange starts them at the
		// last one that sends the whole text, which replaces whatever came before.
		for _, c := range changes {
			d.applyChange(c)
		}
		d.version, d.unversioned = version, false
		return s.publish(d)

	case "textDocument/didSave":
		var p didSaveParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.get(p.TextDocument.URI)
		if d == nil {
			return nil
		}
		if p.Text != nil {
			wasLost := d.lost
			d.setText(*p.Text)
			// The text is the editor's again, but a save carries no version: the one the
			// server holds is from before the change it lost. Until a change names the
			// version, nothing is published or offered as an edit under the stale one.
			d.unversioned = d.unversioned || wasLost
		}
		return s.publish(d)

	case "textDocument/didClose":
		var p didCloseParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		s.drop(p.TextDocument.URI)
		// An empty list is how the protocol says "no diagnostics here any more"; without
		// it the editor keeps showing the last ones for a file nobody has open.
		return s.conn.notify("textDocument/publishDiagnostics",
			publishDiagnosticsParams{URI: p.TextDocument.URI, Diagnostics: []diagnostic{}})

	case "textDocument/hover":
		var p textDocumentPositionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, nil)
		}
		w, ok := d.wordAt(p.Position)
		if !ok {
			return s.conn.reply(req.ID, nil)
		}
		text, ok := hoverFor(d, w)
		if !ok {
			return s.conn.reply(req.ID, nil)
		}
		span := w.span
		return s.conn.reply(req.ID, hover{
			Contents: markupContent{Kind: "markdown", Value: text},
			Range:    &span,
		})

	case "textDocument/definition":
		var p textDocumentPositionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, nil)
		}
		w, ok := d.wordAt(p.Position)
		if !ok {
			return s.conn.reply(req.ID, nil)
		}
		loc, ok := definitionFor(d, w)
		if !ok {
			return s.conn.reply(req.ID, nil)
		}
		return s.conn.reply(req.ID, loc)

	case "textDocument/completion":
		var p textDocumentPositionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, []completionItem{})
		}
		return s.conn.reply(req.ID, complete(d, p.Position))

	case "textDocument/documentSymbol":
		var p textDocumentParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, []documentSymbol{})
		}
		return s.conn.reply(req.ID, symbolsOf(d))

	case "textDocument/references":
		var p referenceParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, nil)
		}
		if locs := references(d, p.Position, p.Context.IncludeDeclaration); locs != nil {
			return s.conn.reply(req.ID, locs)
		}
		return s.conn.reply(req.ID, nil)

	case "textDocument/prepareRename":
		var p textDocumentPositionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, nil)
		}
		r, rerr := prepareRename(d, p.Position)
		if rerr != nil {
			return s.conn.replyError(req.ID, codeRequestFailed, rerr.msg)
		}
		return s.conn.reply(req.ID, r)

	case "textDocument/rename":
		var p renameParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.replyError(req.ID, codeRequestFailed, "the server does not have this file's text: save it or make an edit, then try again")
		}
		if d.unversioned && s.versionedEdits {
			// The edits would name a version, and the one the server holds is not the
			// editor's: a save brought the text back without one.
			return s.conn.replyError(req.ID, codeRequestFailed, "the server does not know which version of the file it holds: make an edit, then try again")
		}
		edits, rerr := rename(d, p.Position, p.NewName)
		if rerr != nil {
			return s.conn.replyError(req.ID, codeRequestFailed, rerr.msg)
		}
		return s.conn.reply(req.ID, d.workspaceEdit(edits, s.versionedEdits))

	case "textDocument/codeAction":
		var p codeActionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil || d.unversioned {
			// A quick fix names the version it was made for, and this one is not known.
			return s.conn.reply(req.ID, []codeAction{})
		}
		return s.conn.reply(req.ID, codeActions(d, p, s.versionedEdits))

	case "textDocument/signatureHelp":
		var p textDocumentPositionParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, nil)
		}
		h, ok := signatureAt(d, p.Position)
		if !ok {
			return s.conn.reply(req.ID, nil)
		}
		return s.conn.reply(req.ID, h)

	case "textDocument/formatting":
		var p textDocumentParams
		if err := unmarshal(req.Params, &p); err != nil {
			return s.badParams(req, err)
		}
		d := s.current(p.TextDocument.URI)
		if d == nil {
			return s.conn.reply(req.ID, []textEdit{})
		}
		out, err := printer.Format(d.name(), d.text)
		if err != nil {
			// A file that does not parse has no formatted form, and the diagnostics
			// already say why. Answering with no edits beats an error dialog on every
			// save of a file being written.
			return s.conn.reply(req.ID, []textEdit{})
		}
		if out == d.text {
			return s.conn.reply(req.ID, []textEdit{})
		}
		return s.conn.reply(req.ID, []textEdit{{
			Range:   rng{Start: position{}, End: d.endPosition()},
			NewText: out,
		}})
	}

	if len(req.ID) == 0 {
		if req.Method == "" {
			// No method and no id is no message at all: neither a request, a
			// notification nor a reply. What it was meant to be cannot be told, so
			// it is taken, like a payload that does not parse, as a change that
			// might have been to any open document.
			s.lose(nil)
			return nil
		}
		// An unknown *notification* is ignored: the protocol is full of them and a
		// server is not obliged to know one it did not ask for.
		return nil
	}
	return s.conn.replyError(req.ID, codeMethodMissing, "mzs lsp: no method "+req.Method)
}

func (s *server) badParams(req *request, err error) error {
	if len(req.ID) == 0 {
		return nil
	}
	return s.conn.replyError(req.ID, codeParseError, fmt.Sprintf("mzs lsp: bad params for %s: %v", req.Method, err))
}

func (s *server) publish(d *document) error {
	diags := []diagnostic{}
	if !d.lost {
		diags = diagnose(d)
	}
	version := d.version
	if d.unversioned || d.lost {
		// Omitted: the server does not know which version this text is. A lost
		// document's clear is for whatever the editor has now, which is newer than
		// the last version the server applied; naming that one could get it ignored.
		version = 0
	}
	return s.conn.notify("textDocument/publishDiagnostics", publishDiagnosticsParams{
		URI:         d.uri,
		Version:     version,
		Diagnostics: diags,
	})
}

// lose marks the document an unreadable didChange was for as out of step with the
// editor, and clears its diagnostics, which describe text the editor no longer has.
// When not even the URI can be read, every open document is marked: any of them may
// have missed the change.
func (s *server) lose(params json.RawMessage) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	var lost []*document
	if json.Unmarshal(params, &p) == nil && p.TextDocument.URI != "" {
		if d := s.get(p.TextDocument.URI); d != nil {
			lost = append(lost, d)
		}
	} else {
		s.mu.Lock()
		for _, d := range s.docs {
			lost = append(lost, d)
		}
		s.mu.Unlock()
	}
	for _, d := range lost {
		d.lost = true
		_ = s.publish(d)
	}
}

// current is the document a request is about, or nil when the server has none or has
// lost track of its text: an answer computed from the wrong text would be wrong. A
// document whose version is unknown still answers; only a quick fix, which names the
// version it was made for, also needs that.
func (s *server) current(uri string) *document {
	if d := s.get(uri); d != nil && !d.lost {
		return d
	}
	return nil
}

// readChange reads a didChange: the document, its version, and the changes to apply,
// from the last that sends the whole text. It rejects one that lacks what the protocol
// requires: the document's URI and version, the list of changes, and, from that last
// whole-text change on, the text of each change and for any range both ends, line and
// character, unsigned and in order. Read with Go's zero values, such a message would apply no edit, or an empty one, to
// the wrong document or under a made-up version, leaving the server's text behind the
// editor's without a sign. Without a URI, lose cannot tell which document it was, so
// every open one is marked.
func readChange(raw json.RawMessage) (uri string, version int, changes []contentChange, err error) {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version *int   `json:"version"`
		} `json:"textDocument"`
		Changes *[]json.RawMessage `json:"contentChanges"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", 0, nil, err
	}
	if p.TextDocument.URI == "" {
		return "", 0, nil, errors.New("didChange without a document URI")
	}
	if p.TextDocument.Version == nil {
		return "", 0, nil, errors.New("didChange without a document version")
	}
	if p.Changes == nil {
		return "", 0, nil, errors.New("didChange without contentChanges")
	}
	all := *p.Changes
	// A whole-text change makes the ones before it moot, so only it and those after it
	// must be sound: a batch that ends by sending the whole text brings the document
	// back whatever came before, even entries that do not decode at all.
	from := 0
	for i, c := range all {
		if wholeText(c) {
			from = i
		}
	}
	for i := from; i < len(all); i++ {
		var w struct {
			Range *struct {
				Start *wirePosition `json:"start"`
				End   *wirePosition `json:"end"`
			} `json:"range"`
			Text *string `json:"text"`
		}
		if err := json.Unmarshal(all[i], &w); err != nil {
			return "", 0, nil, fmt.Errorf("didChange: change %d: %v", i, err)
		}
		if w.Text == nil {
			return "", 0, nil, fmt.Errorf("didChange: change %d has no text", i)
		}
		// No range is the whole text; a range must say where it starts and ends, in
		// unsigned numbers, and must not end before it starts.
		c := contentChange{Text: *w.Text}
		if r := w.Range; r != nil {
			if !r.Start.valid() || !r.End.valid() || r.End.before(r.Start) {
				return "", 0, nil, fmt.Errorf("didChange: change %d has an invalid range", i)
			}
			c.Range = &rng{
				Start: position{Line: *r.Start.Line, Character: *r.Start.Character},
				End:   position{Line: *r.End.Line, Character: *r.End.Character},
			}
		}
		changes = append(changes, c)
	}
	return p.TextDocument.URI, *p.TextDocument.Version, changes, nil
}

// wholeText reports whether a change sends the whole text: it has text, as a string,
// and no range.
func wholeText(raw json.RawMessage) bool {
	var w struct {
		Range json.RawMessage `json:"range"`
		Text  *string         `json:"text"`
	}
	if json.Unmarshal(raw, &w) != nil || w.Text == nil {
		return false
	}
	return len(w.Range) == 0 || string(w.Range) == "null"
}

// wirePosition is a position as sent, so that a missing line or character is told
// apart from a zero one.
type wirePosition struct {
	Line      *int `json:"line"`
	Character *int `json:"character"`
}

// valid reports whether both numbers are there and, as the protocol's uinteger
// requires, not negative.
func (p *wirePosition) valid() bool {
	return p != nil && p.Line != nil && p.Character != nil && *p.Line >= 0 && *p.Character >= 0
}

// before reports whether p comes before q; both must be valid.
func (p *wirePosition) before(q *wirePosition) bool {
	return *p.Line < *q.Line || *p.Line == *q.Line && *p.Character < *q.Character
}

func (s *server) get(uri string) *document {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docs[uri]
}

func (s *server) put(d *document) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.roots = s.roots
	s.docs[d.uri] = d
}

// setRoots records the workspace folders, or the root URI when there are none.
func (s *server) setRoots(p initializeParams) {
	uris := make([]string, 0, len(p.WorkspaceFolders)+1)
	for _, f := range p.WorkspaceFolders {
		uris = append(uris, f.URI)
	}
	if len(uris) == 0 && p.RootURI != "" {
		uris = append(uris, p.RootURI)
	}
	var roots []string
	for _, u := range uris {
		if path := uriToPath(u); path != "" {
			if abs, err := filepath.Abs(path); err == nil {
				roots = append(roots, abs)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roots = roots
}

func (s *server) drop(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.docs, uri)
}

func unmarshal(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}
