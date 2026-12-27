package lsp

// The slice of the Language Server Protocol this server speaks. Only the fields that are
// read or written appear: an unknown field on the way in is dropped by encoding/json, and
// an absent field on the way out is the protocol's own default.

type position struct {
	Line      int `json:"line"`      // zero-based
	Character int `json:"character"` // zero-based, in UTF-16 code units
}

type rng struct {
	Start position `json:"start"`
	End   position `json:"end"`
}

type location struct {
	URI   string `json:"uri"`
	Range rng    `json:"range"`
}

type textDocumentIdentifier struct {
	URI string `json:"uri"`
}

type textDocumentItem struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
	Text    string `json:"text"`
}

type versionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

type didOpenParams struct {
	TextDocument textDocumentItem `json:"textDocument"`
}

type contentChange struct {
	// Range is the span Text replaces. It is absent when Text is the whole document,
	// which a client may still send under incremental sync.
	Range *rng   `json:"range,omitempty"`
	Text  string `json:"text"`
}

type didCloseParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
}

type didSaveParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Text         *string                `json:"text,omitempty"`
}

type textDocumentPositionParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     position               `json:"position"`
}

// textDocumentParams is every request whose subject is the whole document: formatting and
// the outline. Neither reads an option the client sends with it.
type textDocumentParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
}

// diagnosticSeverity values the protocol defines.
const (
	severityError   = 1
	severityWarning = 2
)

type diagnostic struct {
	Range    rng    `json:"range"`
	Severity int    `json:"severity"`
	Source   string `json:"source"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
}

type publishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     int          `json:"version,omitempty"`
	Diagnostics []diagnostic `json:"diagnostics"`
}

type markupContent struct {
	Kind  string `json:"kind"` // always "markdown" here
	Value string `json:"value"`
}

type hover struct {
	Contents markupContent `json:"contents"`
	Range    *rng          `json:"range,omitempty"`
}

// completionItemKind values, of which this server uses five.
const (
	kindFunction = 3
	kindMethod   = 2
	kindModule   = 9
	kindKeyword  = 14
	kindVariable = 6
	kindStruct   = 22
	// An enum and its variants (RFC 0005).
	kindEnum       = 13
	kindEnumMember = 20
)

type completionItem struct {
	Label         string         `json:"label"`
	Kind          int            `json:"kind,omitempty"`
	Detail        string         `json:"detail,omitempty"`
	Documentation *markupContent `json:"documentation,omitempty"`
	SortText      string         `json:"sortText,omitempty"`
}

type textEdit struct {
	Range   rng    `json:"range"`
	NewText string `json:"newText"`
}

// initializeParams is the part of `initialize` the server reads: where the workspace is,
// which bounds what an include may reach. workspaceFolders supersedes rootUri, and both
// may be absent — an editor with a single loose file open has no workspace.
type initializeParams struct {
	RootURI          string             `json:"rootUri"`
	WorkspaceFolders []workspaceFolder  `json:"workspaceFolders"`
	Capabilities     clientCapabilities `json:"capabilities"`
}

// clientCapabilities is the part of what the client can do that changes an answer: a
// client that applies versioned edits gets quick fixes it will refuse to apply to a
// document that has changed since.
type clientCapabilities struct {
	Workspace struct {
		WorkspaceEdit struct {
			DocumentChanges bool `json:"documentChanges"`
		} `json:"workspaceEdit"`
	} `json:"workspace"`
	// A client that can ask whether a rename is possible before asking for a name gets
	// prepareRename, and with it the reason a name cannot be renamed before typing one.
	TextDocument struct {
		Rename struct {
			PrepareSupport bool `json:"prepareSupport"`
		} `json:"rename"`
	} `json:"textDocument"`
}

type workspaceFolder struct {
	URI string `json:"uri"`
}

// initializeResult tells the client what this server can do. Everything listed here is
// implemented; nothing implemented is left out.
type initializeResult struct {
	Capabilities serverCapabilities `json:"capabilities"`
	ServerInfo   serverInfo         `json:"serverInfo"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type serverCapabilities struct {
	TextDocumentSync           textDocumentSyncOptions `json:"textDocumentSync"`
	HoverProvider              bool                    `json:"hoverProvider"`
	DefinitionProvider         bool                    `json:"definitionProvider"`
	DocumentFormattingProvider bool                    `json:"documentFormattingProvider"`
	CompletionProvider         completionOptions       `json:"completionProvider"`
	DocumentSymbolProvider     bool                    `json:"documentSymbolProvider"`
	CodeActionProvider         codeActionOptions       `json:"codeActionProvider"`
	SignatureHelpProvider      signatureHelpOptions    `json:"signatureHelpProvider"`
	ReferencesProvider         bool                    `json:"referencesProvider"`
	// RenameProvider is true, or renameOptions for a client that supports prepareRename;
	// the protocol allows the options only then.
	RenameProvider any `json:"renameProvider"`
}

type renameOptions struct {
	PrepareProvider bool `json:"prepareProvider"`
}

type referenceParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     position               `json:"position"`
	Context      struct {
		IncludeDeclaration bool `json:"includeDeclaration"`
	} `json:"context"`
}

type renameParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     position               `json:"position"`
	NewName      string                 `json:"newName"`
}

type prepareRenameResult struct {
	Range       rng    `json:"range"`
	Placeholder string `json:"placeholder"`
}

type textDocumentSyncOptions struct {
	OpenClose bool        `json:"openClose"`
	Change    int         `json:"change"` // 2 = only the edited spans on each change
	Save      saveOptions `json:"save"`
}

// saveOptions asks for the text on every save, so that a document whose changes the
// server lost can be brought back by a save as well as by a whole-text change.
type saveOptions struct {
	IncludeText bool `json:"includeText"`
}

type codeActionOptions struct {
	CodeActionKinds []string `json:"codeActionKinds"`
}

type signatureHelpOptions struct {
	TriggerCharacters   []string `json:"triggerCharacters"`
	RetriggerCharacters []string `json:"retriggerCharacters,omitempty"`
}

// codeActionParams is a request for the actions available over a range. The client
// sends the diagnostics it shows there; the server answers from its own compile of the
// text instead, which is what the fix-its belong to.
type codeActionParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Range        rng                    `json:"range"`
	Context      codeActionContext      `json:"context"`
}

type codeActionContext struct {
	// Only is the kinds the client asked for, or nothing for every kind.
	Only []string `json:"only,omitempty"`
}

type codeAction struct {
	Title       string        `json:"title"`
	Kind        string        `json:"kind"`
	Diagnostics []diagnostic  `json:"diagnostics"`
	IsPreferred bool          `json:"isPreferred"`
	Edit        workspaceEdit `json:"edit"`
}

// workspaceEdit is one of two shapes. documentChanges names the document's version, so
// a client applies the edits only to the text they were computed for; changes is the
// plain form, for a client that cannot check a version.
type workspaceEdit struct {
	Changes         map[string][]textEdit `json:"changes,omitempty"`
	DocumentChanges []textDocumentEdit    `json:"documentChanges,omitempty"`
}

type textDocumentEdit struct {
	TextDocument versionedTextDocumentIdentifier `json:"textDocument"`
	Edits        []textEdit                      `json:"edits"`
}

type signatureHelp struct {
	Signatures      []signatureInformation `json:"signatures"`
	ActiveSignature int                    `json:"activeSignature"`
	ActiveParameter int                    `json:"activeParameter"`
}

type signatureInformation struct {
	Label         string                 `json:"label"`
	Documentation *markupContent         `json:"documentation,omitempty"`
	Parameters    []parameterInformation `json:"parameters"`
}

// parameterInformation names a parameter by the text it has in the signature's label.
type parameterInformation struct {
	Label string `json:"label"`
}

type completionOptions struct {
	TriggerCharacters []string `json:"triggerCharacters,omitempty"`
}

// documentSymbol is the outline: what a file declares, in the order it declares it.
type documentSymbol struct {
	Name           string `json:"name"`
	Detail         string `json:"detail,omitempty"`
	Kind           int    `json:"kind"`
	Range          rng    `json:"range"`
	SelectionRange rng    `json:"selectionRange"`
}

// symbolKind values used by the outline.
const (
	symbolFunction = 12
	symbolStruct   = 23
	symbolModule   = 2
	symbolVariable = 13
	symbolConstant = 14
	// An enum and its variants (RFC 0005).
	symbolEnum       = 10
	symbolEnumMember = 22
)
