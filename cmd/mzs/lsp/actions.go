package lsp

import (
	"strings"

	"mzs/mzs"
)

// codeActions answers `textDocument/codeAction` with the fix-its of the diagnostics
// that touch the range (RFC 0019 §5): `'def' is not an mzs keyword; use 'fn'` becomes
// "Replace with 'fn'", one keystroke away. Only mechanical fixes are offered, because
// only those carry edits; a message that asks a person to restructure code offers
// nothing rather than a guess.
//
// With versioned, the edit names the document version it was computed for, so the
// client refuses it if the text has moved on between this answer and the click.
func codeActions(d *document, p codeActionParams, versioned bool) []codeAction {
	if !wantsQuickFix(p.Context.Only) {
		return []codeAction{}
	}
	out := []codeAction{}
	for _, f := range analyze(d) {
		if f.fix == nil || !overlaps(f.diag.Range, p.Range) {
			continue
		}
		edits, ok := d.textEdits(f.fix)
		if !ok {
			continue
		}
		out = append(out, codeAction{
			Title:       f.fix.Title,
			Kind:        "quickfix",
			Diagnostics: []diagnostic{f.diag},
			IsPreferred: true,
			Edit:        d.workspaceEdit(edits, versioned),
		})
	}
	return out
}

func (d *document) workspaceEdit(edits []textEdit, versioned bool) workspaceEdit {
	if versioned {
		return workspaceEdit{DocumentChanges: []textDocumentEdit{{
			TextDocument: versionedTextDocumentIdentifier{URI: d.uri, Version: d.version},
			Edits:        edits,
		}}}
	}
	return workspaceEdit{Changes: map[string][]textEdit{d.uri: edits}}
}

// wantsQuickFix reports whether a client's `only` filter admits quick fixes. A filter
// names a kind or a parent of one: "quickfix" admits "quickfix", and so would "" — a
// client asking for nothing in particular asks for everything.
func wantsQuickFix(only []string) bool {
	if len(only) == 0 {
		return true
	}
	for _, k := range only {
		if k == "quickfix" || k == "" {
			return true
		}
	}
	return false
}

// overlaps reports whether two ranges share a position. A collapsed range — the cursor
// — touches a diagnostic it stands at either end of, which is where it is after typing
// the word the diagnostic underlines; a collapsed diagnostic is touched the same way.
// Two ranges with text share a character only: ends are exclusive, so a selection that
// stops where a diagnostic starts does not reach it.
func overlaps(a, b rng) bool {
	if a.Start == a.End || b.Start == b.End {
		return !before(a.End, b.Start) && !before(b.End, a.Start)
	}
	return before(a.Start, b.End) && before(b.Start, a.End)
}

func before(p, q position) bool {
	return p.Line < q.Line || (p.Line == q.Line && p.Character < q.Character)
}

// textEdits converts a fix-it into protocol edits, checking first that each still
// replaces the text it was made for. The compile and the request read the same text, so
// a mismatch would be a fix pointing at the wrong place; it is dropped instead of
// rewriting what is there.
func (d *document) textEdits(f *mzs.Fix) ([]textEdit, bool) {
	out := make([]textEdit, 0, len(f.Edits))
	for _, e := range f.Edits {
		n := len([]rune(e.Old))
		rs := []rune(d.sourceLine(e.Line - 1))
		if e.Line < 1 || e.Line > len(d.lines) || e.Col < 1 || e.Col-1+n > len(rs) || string(rs[e.Col-1:e.Col-1+n]) != e.Old {
			return nil, false
		}
		if strings.ContainsAny(e.Old, "\r\n") {
			return nil, false
		}
		out = append(out, textEdit{
			Range:   rng{Start: d.lspPosition(e.Line, e.Col), End: d.lspPosition(e.Line, e.Col+n)},
			NewText: e.New,
		})
	}
	return out, len(out) > 0
}
