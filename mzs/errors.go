package mzs

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"mzs/internal/token"
)

// Sentinel errors (§13.5). ErrTimeout, ErrBudget, ErrMemory, ErrDepth and ErrCanceled are the
// unrecoverable limits: `try … else …` never catches them, they always reach the host
// (§8.11, §14.1). ErrFatal is what a host function wraps to make its own error
// uncatchable too. ErrExit is the `exit` builtin (§12.1): not a failure at all, but it
// travels the same way — nothing catches it and the host decides what it means.
var (
	ErrTimeout  = errors.New("mzs: execution timed out")
	ErrBudget   = errors.New("mzs: step budget exceeded")
	ErrDepth    = errors.New("mzs: max call depth exceeded")
	ErrMemory   = errors.New("mzs: memory budget exceeded")
	ErrCanceled = errors.New("mzs: canceled")
	ErrFatal    = errors.New("mzs: fatal")
	ErrExit     = errors.New("mzs: exit")

	// ErrRegexLimit is a regex call refused by the regex limits rather than by the
	// Run's: the backtracking budget of one call (Options.RegexSteps) ran out, or a
	// pattern built at run time is longer than Options.MaxRegexBytes (§11.2, §11.4).
	// Unlike the limits above it is catchable — its kind is `regex` and the Run goes
	// on — because it ends one call, not the Run, and the work it did was paid for in
	// steps. An error that wraps it also satisfies errors.Is(err, ErrBudget).
	ErrRegexLimit = errors.New("mzs: regex limit exceeded")
)

// sentinels is an error that is several sentinels at once, so errors.Is matches each of
// them: a regex budget overrun is both ErrRegexLimit and ErrBudget, and a Run cancelled
// by its context is ErrCanceled and also whatever the context said. The text is the
// first one's.
type sentinels []error

func (s sentinels) Error() string   { return s[0].Error() }
func (s sentinels) Unwrap() []error { return s }

// Error kinds (§13.5). These are the exact strings that appear between the position
// and the message in a rendered diagnostic, and the `kind` a handler reads off the error
// dict (§8.11). The set is closed for the *runtime*: every failure the language itself
// produces is one of these, so `match e["kind"]` is a decision over a known list rather
// than over prose. A script names its own with `raise(msg, kind)`, which is why a host
// switching on Kind still needs a default branch.
const (
	ErrKindSyntax   = "syntax"
	ErrKindName     = "name"
	ErrKindType     = "type"
	ErrKindArgument = "argument"
	ErrKindIndex    = "index"
	ErrKindKey      = "key"
	ErrKindZeroDiv  = "zero-division"
	ErrKindRegex    = "regex"
	ErrKindJSON     = "json"
	ErrKindDecimal  = "decimal"
	ErrKindCSV      = "csv"
	ErrKindHTTP     = "http"
	ErrKindIO       = "io"
	// The two ways a wait ends without the value it waited for (§12.12). Both are the
	// script's own decision — `t.timeout(d)` chose the limit, `t.cancel` ended the task —
	// so unlike the Run's limits they are ordinary catchable errors: a program that asked
	// three mirrors and took the first answer is written with `try`, not with a Run that
	// stops.
	ErrKindTimeout  = "timeout"
	ErrKindCanceled = "canceled"
	ErrKindRaise    = "raise"
	ErrKindLimit    = "limit"
	ErrKindExit     = "exit"
	ErrKindInternal = "internal"
)

// reservedKinds are the kinds a script may not put on an error of its own. Each one is a
// claim only the runtime can make truthfully: `limit` and `exit` are what `try` refuses
// to catch and what a host reads to end a Run (§13.5), `internal` means a recovered
// panic, and `syntax` cannot happen at run time at all. Everything else is open —
// "user", "billing", "retryable" are the point of the feature (§8.11).
var reservedKinds = []string{ErrKindSyntax, ErrKindLimit, ErrKindExit, ErrKindInternal}

// checkKind validates the kind a script asked for. The message names the whole reserved
// set rather than just the one that failed, because the next guess is the interesting
// part (§17).
func checkKind(kind string) *Error {
	if kind == "" {
		return argErrorf("an error kind cannot be empty")
	}
	for _, k := range reservedKinds {
		if kind == k {
			return argErrorf("kind %q belongs to the runtime and cannot be raised by a script (%s)",
				kind, strings.Join(quoteAll(reservedKinds), ", "))
		}
	}
	return nil
}

// ellipsisRunes is how many runes ellipsis keeps.
const ellipsisRunes = 24

// ellipsis shortens what a diagnostic quotes back. The text a script hands to a stdlib
// row may be as long as a string is allowed to be (§14.2), and a diagnostic is read by a
// person. It cuts on a rune boundary, because everything else in this language counts
// runes (§3.1) and half a character in an error message is a second bug to read past.
func ellipsis(s string) string {
	const show = ellipsisRunes
	if len(s) <= show {
		return s
	}
	n := 0
	for i := range s {
		if n == show {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strconv.Quote(s)
	}
	return out
}

// Frame is one entry of a script call stack, innermost first. A frame is a call site:
// Fn was called from File:Line:Col, so the innermost frame names the call that led to
// the failure and the error's own position names the failure itself (§8.11). Fn is the
// called function's name, "{}" for a closure literal. File is the program or module the
// call was written in.
type Frame struct {
	Fn   string
	File string
	Line int
	Col  int
}

func (f Frame) String() string {
	return f.Fn + " (" + strconv.Itoa(f.Line) + ":" + strconv.Itoa(f.Col) + ")"
}

// maxTraceLines is how many entries FormatTrace shows before it says how many it left out.
const maxTraceLines = 8

// FormatTrace renders a stack the way the CLI prints it under a diagnostic (§15): one
// line per call site, innermost first, `in f, called from file:line:col`. A run of
// identical frames — a recursion that failed at its bottom — is one line with a count,
// and after eight lines the rest is summarised. The text is diagnostic output, not a
// format to parse (§21.2); Frame's fields are what a program should read.
func FormatTrace(stack []Frame) []string {
	type run struct {
		f Frame
		n int
	}
	var runs []run
	for _, f := range stack {
		if k := len(runs); k > 0 && runs[k-1].f == f {
			runs[k-1].n++
			continue
		}
		runs = append(runs, run{f, 1})
	}
	out := make([]string, 0, min(len(runs), maxTraceLines+1))
	for i, r := range runs {
		if i == maxTraceLines {
			out = append(out, "… "+strconv.Itoa(len(runs)-i)+" more")
			break
		}
		at := strconv.Itoa(r.f.Line) + ":" + strconv.Itoa(r.f.Col)
		if r.f.File != "" {
			at = r.f.File + ":" + at
		}
		line := "in " + r.f.Fn + ", called from " + at
		if r.n > 1 {
			line += " (×" + strconv.Itoa(r.n) + ")"
		}
		out = append(out, line)
	}
	return out
}

// Warning is a non-fatal diagnostic produced at compile time (§11.5, §17).
// Options.StrictWarnings promotes the set to a compile error.
//
// Code names the rule — `unused-variable`, `unreachable` — and, unlike Msg, is stable
// (§21.1): it is what a `# mzs:allow` comment, Options.AllowWarnings and an editor's
// filter key on, so a rule's code never changes once it has shipped.
type Warning struct {
	Code string
	Msg  string
	Line int
	Col  int
	// Fix is the mechanical correction the message names, or nil (§17).
	Fix *Fix
}

// Fix is a fix-it as edits to the source: what a diagnostic's "use 'fn'" or "did you
// mean 'lower'?" says to change, in a form a tool can apply (§17). A diagnostic carries
// one only when the change is mechanical; "use braces: if c { … }" asks a person.
//
// The edits do not overlap and are listed in source order. An editor applies them all
// at once; a tool applying them one by one goes from the last to the first, so the
// positions of the ones still to come stay true.
type Fix struct {
	Title string // what applying it does: "Replace with 'lower'"
	Edits []Edit
}

// Edit replaces Old, which starts at Line:Col, with New. Lines count from 1 and columns
// in runes from 1, as every position in a diagnostic does, and Old never spans a line
// break. An empty Old is an insertion.
//
// Old is the text exactly as the compiler read it. A tool holding a copy of the source
// that has changed since compares it first and drops a fix that no longer applies,
// rather than rewriting text that is not there any more.
type Edit struct {
	Line, Col int
	Old, New  string
}

// renameFix is the fix-it of a "did you mean" diagnostic: the name the reader wrote, at
// the position the diagnostic points to, replaced with the suggestion.
func renameFix(line, col int, name, to string) *Fix {
	if name == "" || to == "" || name == to || line < 1 {
		return nil
	}
	return &Fix{
		Title: "Replace with '" + to + "'",
		Edits: []Edit{{Line: line, Col: col, Old: name, New: to}},
	}
}

func (w Warning) String() string {
	s := strconv.Itoa(w.Line) + ":" + strconv.Itoa(w.Col) + ": warning: " + w.Msg
	if w.Code != "" {
		s += " [" + w.Code + "]"
	}
	return s
}

// Error is every script-visible failure: a syntax error from Compile, a runtime type
// error, a `raise`, or a limit. Every Error carries a position — a node without one is
// a bug (§17).
type Error struct {
	Kind  string
	Msg   string
	File  string
	Line  int
	Col   int
	Stack []Frame
	Data  Value
	// Fix is the mechanical correction the message names, or nil. Only compile errors
	// carry one (§17): a runtime error points at an expression, not at text to change.
	Fix     *Fix
	wrapped error
}

// Error renders as `<file>:<line>:<col>: <kind>: <message>` (§17).
func (e *Error) Error() string {
	var sb strings.Builder
	if e.File != "" {
		sb.WriteString(e.File)
		sb.WriteByte(':')
	}
	if e.Line > 0 {
		sb.WriteString(strconv.Itoa(e.Line))
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(e.Col))
		sb.WriteString(": ")
	} else if e.File != "" {
		sb.WriteString(" ")
	}
	if e.Kind != "" {
		sb.WriteString(e.Kind)
		sb.WriteString(": ")
	}
	sb.WriteString(e.Msg)
	return sb.String()
}

func (e *Error) Unwrap() error { return e.wrapped }

// Catchable reports whether `try X else Y` may swallow this error. Limits and anything
// wrapping ErrFatal are not catchable (§8.11).
func (e *Error) Catchable() bool {
	if e == nil {
		return false
	}
	if e.Kind == ErrKindLimit || e.Kind == ErrKindInternal || e.Kind == ErrKindExit {
		return false
	}
	if _, ok := testSignalOf(e.wrapped); ok {
		return false // test.skip and fail-fast are not failures (§12.18)
	}
	if errors.Is(e.wrapped, ErrRegexLimit) {
		return true // one call refused, not the Run: §11.2
	}
	switch {
	case errors.Is(e.wrapped, ErrExit),
		errors.Is(e.wrapped, ErrFatal),
		errors.Is(e.wrapped, ErrTimeout),
		errors.Is(e.wrapped, ErrBudget),
		errors.Is(e.wrapped, ErrMemory),
		errors.Is(e.wrapped, ErrDepth),
		errors.Is(e.wrapped, ErrCanceled):
		return false
	}
	return true
}

// ErrorValue is the dict a `try X else (e) -> Y` clause binds to e (§8.11). The dict
// remembers the error it was made from, which is what lets `raise(e)` re-throw with the
// position and stack of the original failure instead of the position of the re-throw
// (§8.11). Nothing in the language can read that link — it is not a key, it does not
// serialise and it does not compare — so the dict is exactly the entries set below.
func (e *Error) ErrorValue() Value {
	d := NewOrderedDictCap(7)
	_ = d.Set(Str("message"), Str(e.Msg))
	_ = d.Set(Str("kind"), Str(e.Kind))
	_ = d.Set(Str("file"), Str(e.File))
	_ = d.Set(Str("line"), Int(int64(e.Line)))
	_ = d.Set(Str("col"), Int(int64(e.Col)))
	_ = d.Set(Str("stack"), stackValue(e.Stack))
	if e.Data.Kind() != KNil {
		_ = d.Set(Str("data"), e.Data)
	}
	d.src = e
	return dictOf(d)
}

// stackValue is the `stack` key of the error dict: one `{fn, file, line, col}` per call
// site, innermost first, and `[]` for an error raised at the top level (§8.11).
func stackValue(fs []Frame) Value {
	out := make([]Value, len(fs))
	for i, f := range fs {
		d := NewOrderedDictCap(4)
		_ = d.Set(Str("fn"), Str(f.Fn))
		_ = d.Set(Str("file"), Str(f.File))
		_ = d.Set(Str("line"), Int(int64(f.Line)))
		_ = d.Set(Str("col"), Int(int64(f.Col)))
		out[i] = dictOf(d)
	}
	return arrayOf(out)
}

// errorSource returns the error a dict was made from by ErrorValue. A dict a script
// built by hand has none, and is positioned at the `raise` like any other value.
func errorSource(v Value) *Error {
	if d := v.odict(); d != nil {
		return d.src
	}
	return nil
}

// At stamps a position onto e and returns it, so call sites can build an error without
// knowing where they are and let the evaluator position it on the way out.
func (e *Error) At(file string, line, col int) *Error {
	if e.File == "" {
		e.File = file
	}
	if e.Line == 0 {
		e.Line = line
		e.Col = col
	}
	return e
}

// framesOutside is the stack for an error raised by the call whose frame is innermost:
// that frame is the failure itself — `raise`, `xs.fetch(9)`, `f()` with the wrong arity —
// and the error's position already names it, so no frame repeats what the caret shows
// (§8.11). It is only ever called where the innermost frame is known to be that call's:
// inside a stdlib row, and inside invoke after its own enter. Nowhere is it decided by
// comparing positions, which cannot tell the failing call from the previous level of a
// recursion written at the same site.
func framesOutside(fs []Frame) []Frame {
	if len(fs) == 0 {
		return fs
	}
	return fs[1:]
}

// newError builds a positionless script error; the evaluator positions it with At.
func newError(kind, format string, a ...any) *Error {
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, a...)}
}

// wrapError builds an error that carries a sentinel for errors.Is.
func wrapError(kind string, sentinel error, format string, a ...any) *Error {
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, a...), wrapped: sentinel}
}

// The kind-specific constructors. Every stdlib and runtime file should use these
// rather than fmt.Errorf, so the Kind field is always right and `mzs --check`,
// condition.go's "error means no match" rule and `try` all see consistent values.
func typeErrorf(format string, a ...any) *Error  { return newError(ErrKindType, format, a...) }
func nameErrorf(format string, a ...any) *Error  { return newError(ErrKindName, format, a...) }
func argErrorf(format string, a ...any) *Error   { return newError(ErrKindArgument, format, a...) }
func indexErrorf(format string, a ...any) *Error { return newError(ErrKindIndex, format, a...) }
func regexErrorf(format string, a ...any) *Error { return newError(ErrKindRegex, format, a...) }
func syntaxErrorf(format string, a ...any) *Error {
	return newError(ErrKindSyntax, format, a...)
}

func limitErrorf(sentinel error, format string, a ...any) *Error {
	return wrapError(ErrKindLimit, sentinel, format, a...)
}

// exitError is what the `exit` builtin raises (§12.1). The code rides in Data, where
// ExitCode reads it back; nothing else in the language produces this kind, so a host
// that asks for the code gets an answer only from an actual `exit`.
func exitError(code int64) *Error {
	e := wrapError(ErrKindExit, ErrExit, "exit with code %d", code)
	e.Data = Int(code)
	return e
}

// ExitCode reports the status an `exit(code)` asked for. ok is false for every other
// error, including a script that failed on its own: a host distinguishes "the program
// chose to stop" from "the program broke" by asking here first (§12.1, §13.5).
//
//	if code, ok := mzs.ExitCode(err); ok {
//	    os.Exit(code)
//	}
func ExitCode(err error) (code int, ok bool) {
	var e *Error
	if !errors.As(err, &e) || e.Kind != ErrKindExit {
		return 0, false
	}
	return int(e.Data.Int()), true
}

// zeroDivError is the one arithmetic error mzs raises; float division by zero is IEEE
// and never errors (§8.3).
func zeroDivError() *Error { return newError(ErrKindZeroDiv, "divided by 0") }

// raiseError is what the `raise` builtin produces. data is the payload of raise(dict).
func raiseError(msg string, data Value) *Error {
	return &Error{Kind: ErrKindRaise, Msg: msg, Data: data}
}

// raiseValue is the whole of `raise` (§8.11):
//
//	raise("msg")                             a message; the kind is "raise"
//	raise("msg", "user")                     the same, with a kind the script names
//	raise({message: …, kind: …, data: …})    the three keys the dict form reads
//	raise(e)                                 re-raise the dict a handler bound
//
// A dict with none of those three keys is attached whole as `data`, exactly as it was
// before kinds existed: `raise({code: "limit", id: o})` is still a payload and not a
// malformed error. Re-raising the dict a handler bound keeps the original's file, line
// and stack — the point of a `match` over kinds is that the branch which does not know
// what to do says `raise(e)`, and a re-throw that moved the position would make the
// diagnostic name the handler instead of the failure.
func raiseValue(c *Ctx, args []Value) error {
	v := args[0]
	msg, kind, data := v.Str(), ErrKindRaise, Nil()
	src := errorSource(v)
	if src != nil {
		msg, kind, data = src.Msg, src.Kind, src.Data
	}
	if d := v.odict(); d != nil {
		if m, ok := d.Get(Str("message")); ok {
			msg = m.Str()
		}
		k, hasKind := d.Get(Str("kind"))
		if hasKind {
			if k.Kind() != KString {
				return c.ArgErrorf("raise: 'kind' must be a string, got %s", k.TypeName())
			}
			kind = k.Str()
		}
		switch x, hasData := d.Get(Str("data")); {
		case hasData:
			data = x
		case src == nil && !hasKind:
			// Neither an error a handler bound nor a dict that names a kind: this is a
			// payload, and it is carried whole as it always was.
			data = v
		}
	}
	if len(args) > 1 {
		k, err := argStr(c, args[1])
		if err != nil {
			return err
		}
		kind = k
	}
	if err := checkKind(kind); err != nil {
		return c.position(err)
	}
	e := raiseError(msg, data)
	e.Kind = kind
	if src != nil {
		e.File, e.Line, e.Col, e.Stack = src.File, src.Line, src.Col, src.Stack
	}
	return c.position(e)
}

// asError extracts an *Error from err, or synthesises one. Everything crossing the
// host boundary goes through it so Run always returns a positioned *Error.
func asError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	kind := ErrKindRaise
	switch {
	case errors.Is(err, ErrRegexLimit):
		kind = ErrKindRegex
	case errors.Is(err, ErrTimeout), errors.Is(err, ErrBudget), errors.Is(err, ErrMemory),
		errors.Is(err, ErrDepth), errors.Is(err, ErrCanceled):
		kind = ErrKindLimit
	case errors.Is(err, ErrExit):
		kind = ErrKindExit
	}
	return &Error{Kind: kind, Msg: err.Error(), wrapped: err}
}

// ---------------------------------------------------------------------------
// "did you mean" suggestions (§17)
// ---------------------------------------------------------------------------

// renameTable is the Ruby-to-mzs table of §19.2, restricted to the spellings that lex
// as mzs identifiers (there is no `?`/`!` suffix, §3.4), plus the names mzs itself has
// renamed. The codemod and the did-you-mean diagnostics are driven by the same table, so
// an expression the codemod missed fails loudly with the right fix-it instead of a bare
// "undefined method". None of these names exists in the standard library — D17 forbids
// aliases — so an exact hit here is always a rename, never a shadow. That is also why a
// rename must land here in the same change that performs it: I3 pays for "one name per
// operation" with a diagnostic, and the old name silently becoming undefined is not one.
var renameTable = map[string]string{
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
	"match":    "captures",
	"select":   "filter",
	"collect":  "map",
	"detect":   "find",
	"inject":   "reduce",
	"to_s":     "str",
	"to_i":     "int",
	"to_f":     "float",
	"to_a":     "array",
	"to_h":     "dict",
	"to_json":  "json",
	"puts":     "println",
	"p":        "debug",
	// The other languages' names for reading one line off the console (§12.1).
	"gets":      "input",
	"raw_input": "input",
	"readline":  "input",
	// The other languages' names for the arithmetic mean (RFC 0016).
	"avg":     "mean",
	"average": "mean",
	// mzs's own former spelling: `say` was renamed to `println` so that the pair with
	// `print` says which one adds the newline.
	"say": "println",
}

// renameKeys is renameTable's keys, sorted, so the near-miss pass over them is
// deterministic.
var renameKeys = sortedKeys(renameTable)

// suggest produces the "did you mean" half of a name or type diagnostic (§17), from the
// two sources the spec names: an exact lookup in the rename table of §19.2, and a
// Levenshtein-1 search over the candidates the receiver actually offers.
//
// The third pass is what makes the §17 example work: `lenght` is one edit from `length`,
// which the rename table maps to `len`. One-liners are typed by hand into a web input,
// and a bad suggestion costs less than none.
func suggest(name string, candidates []string) string {
	if name == "" {
		return ""
	}
	if to, ok := renameTable[name]; ok && to != name {
		return to
	}
	if s := nearest(name, candidates); s != "" {
		return s
	}
	if k := nearest(name, renameKeys); k != "" {
		return renameTable[k]
	}
	return ""
}

// nearest returns the alphabetically first candidate within edit distance 1, or "".
// The distance counts a transposition as one edit, so `lenght` reaches `length` — typing
// two adjacent runes the wrong way round is the mistake this exists for.
func nearest(name string, candidates []string) string {
	lower := strings.ToLower(name)
	pool := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if spellable(c) {
			pool = append(pool, c)
		}
	}
	sort.Strings(pool)
	for _, c := range pool {
		// The name itself is never a suggestion: when it is in the pool it exists and is
		// merely out of reach (a gated row, a name the host took away), and "did you mean
		// 'now'?" under a failed `now()` sends the reader looking for a typo there is not.
		// Only the exact spelling is skipped: `NOW()` is a typo, and `now` is its fix.
		if c == name {
			continue
		}
		if editDistance(lower, strings.ToLower(c)) <= 1 {
			return c
		}
	}
	return ""
}

// spellable rejects the rows a script cannot name. §12.9 registers `&`, `|` and `^` on
// bool, but §3.9 has no such lexeme and §3.4 no such identifier, so they are reachable
// only through the Go API — and one rune away from every one-letter typo, which made
// `{a: 1}.a` suggest `'&'`. A suggestion nobody can type is worse than none.
func spellable(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 && !token.IsIdentStart(r) {
			return false
		}
		if i > 0 && !token.IsIdentPart(r) {
			return false
		}
	}
	return true
}

// undefinedMethodError produces the §8.7 message with the §17 suggestion, drawn from the
// receiver kind's own method table plus the universal ones.
func undefinedMethodError(k Kind, name string) *Error {
	cands := append(MethodNames(k), MethodNames(KAny)...)
	if s := suggest(name, cands); s != "" {
		return nameErrorf("undefined method '%s' for %s (did you mean '%s'?)", name, k, s)
	}
	return nameErrorf("undefined method '%s' for %s", name, k)
}

// undefinedRecordMethodError is undefinedMethodError for a receiver that carries a shape
// (§7.8): it names the record rather than the dict underneath it, and it puts the
// record's own fields at the head of the candidate pool, because on a value with a shape
// the likeliest miss is a mistyped field.
func undefinedRecordMethodError(rt *RecordType, name string) *Error {
	cands := append(append([]string(nil), rt.Fields...), MethodNames(KDict)...)
	cands = append(cands, MethodNames(KAny)...)
	if s := suggest(name, cands); s != "" {
		return nameErrorf("undefined method '%s' for %s (did you mean '%s'?)", name, rt.Name, s)
	}
	return nameErrorf("undefined method '%s' for %s", name, rt.Name)
}

// capabilityGap says why a name the standard library does have is out of reach here: it
// is gated on a host capability this interpreter was not given (D15), and the fix is an
// option, not a spelling. It answers "" when the name is not gated, when the capability
// is installed, and when the host removed the name with Unregister — a name taken away
// on purpose is not one the host forgot to enable, and saying otherwise would invite the
// reader to switch on what the host meant to withhold.
//
// With no kinds it asks every method table, for a call whose receiver is not known (a
// prefix call, or a method the compile pass refuses). With kinds it asks only those: a
// receiver of that kind could reach the row, so `"x".shuffle` is not blamed on missing
// randomness when no string has a `shuffle` to enable (§12). A builtin counts either way,
// since UFCS reaches it from any receiver.
func capabilityGap(in *Interp, name string, kinds ...Kind) string {
	if in == nil || in.isRemoved(name) {
		return ""
	}
	needsNow, needsRand := false, false
	if b, ok := LookupBuiltin(name); ok {
		needsNow, needsRand = b.NeedsNow, b.NeedsRand
	}
	if len(kinds) == 0 {
		kinds = dispatchKinds[:]
	}
	for _, k := range kinds {
		if m, ok := methodTables[k][name]; ok {
			needsNow = needsNow || m.NeedsNow
			needsRand = needsRand || m.NeedsRand
		}
	}
	switch {
	case needsNow && in.opts.Now == nil:
		return "it needs a clock, and the host did not install Options.Now (mzs --time)"
	case needsRand && in.opts.Rand == nil:
		return "it needs randomness, and the host did not install Options.Rand (mzs --rand)"
	}
	return ""
}

// undefinedFunctionError is the same idea for a call whose name is not a method of any
// kind and not a function in scope — UFCS step 3 with the receiver's kind unknown
// (§4.3), and a plain `f(1)` whose f does not exist.
func undefinedFunctionError(name string, extra []string) *Error {
	if s := suggest(name, namePool(extra)); s != "" {
		return nameErrorf("undefined function '%s' (did you mean '%s'?)", name, s)
	}
	return nameErrorf("undefined function '%s'", name)
}

// undefinedMemberError is what `math.max(1, 2)` gets: `math` is a module, `max` is not
// one of its members, and UFCS deliberately does not apply to a module receiver, so the
// only truthful thing to say names the module (§12.8).
func undefinedMemberError(module, name string, members []Value) *Error {
	cands := make([]string, 0, len(members))
	for _, m := range members {
		cands = append(cands, m.Str())
	}
	if s := suggest(name, cands); s != "" {
		return nameErrorf("undefined member '%s' in module '%s' (did you mean '%s'?)", name, module, s)
	}
	return nameErrorf("undefined member '%s' in module '%s'", name, module)
}

// namePool is the whole callable namespace: the builtins, every stdlib row of every kind
// (UFCS makes them all callable in prefix position, §12) and the names extra adds from
// the failing scope.
func namePool(extra []string) []string {
	pool := append(BuiltinNames(), extra...)
	for _, k := range dispatchKinds {
		pool = append(pool, MethodNames(k)...)
	}
	return pool
}

// undefinedVariableError is what Compile reports for an identifier that is not a local,
// a parameter, a declared fn, a builtin or a module (§9.3). There is no bareword shim:
// a plain-text answer template is not a program. extra carries the names visible in the
// failing scope.
func undefinedVariableError(name string, extra []string) *Error {
	cands := append(BuiltinNames(), extra...)
	if s := suggest(name, cands); s != "" {
		return nameErrorf("undefined variable '%s' (did you mean '%s'?)", name, s)
	}
	return nameErrorf("undefined variable '%s'", name)
}

// editDistance is the optimal string alignment distance: insertion, deletion,
// substitution and the transposition of two adjacent runes each cost one. It works on
// runes, not bytes, because the identifiers it compares are routinely Cyrillic (§3.4).
func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	// Three rows: the transposition case needs the row before the previous one.
	prev2 := make([]int, len(br)+1)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			d := min(min(cur[j-1]+1, prev[j]+1), prev[j-1]+cost)
			if i > 1 && j > 1 && ar[i-1] == br[j-2] && ar[i-2] == br[j-1] {
				d = min(d, prev2[j-2]+1)
			}
			cur[j] = d
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(br)]
}

// ---------------------------------------------------------------------------
// Control-flow signals (§8.10)
// ---------------------------------------------------------------------------

// `return`, `break` and `next` travel as sentinel error values rather than as Go
// panics, so the step budget stays accurate and the cost stays predictable (§8.10). They
// are never returned to a host: the evaluator absorbs them at the function, loop or
// call boundary that owns them.
type ctrlKind uint8

const (
	ctrlReturn ctrlKind = iota + 1
	ctrlBreak
	ctrlNext
)

type ctrl struct {
	kind ctrlKind
	val  Value
	// label is the loop a `break@l` or `next@l` names, "" for the nearest one (RFC
	// 0007). The compile pass proves the loop encloses the statement in the same
	// function, so a labelled signal never meets a call boundary.
	label string
}

// stops reports whether a loop labelled label is the one this break or next is for: the
// nearest loop takes an unlabelled signal, and only its own loop a labelled one.
func (c *ctrl) stops(label string) bool { return c.label == "" || c.label == label }

func (c *ctrl) Error() string {
	switch c.kind {
	case ctrlReturn:
		return "mzs: return outside a function"
	case ctrlBreak:
		return "mzs: break outside a loop"
	}
	return "mzs: next outside a closure"
}

func returnSignal(v Value) error { return &ctrl{kind: ctrlReturn, val: v} }
func breakSignal(v Value) error  { return &ctrl{kind: ctrlBreak, val: v} }
func nextSignal(v Value) error   { return &ctrl{kind: ctrlNext, val: v} }

func labelledSignal(kind ctrlKind, label string, v Value) error {
	return &ctrl{kind: kind, val: v, label: label}
}

// errNilChain is the signal a `?.` sends when its receiver is nil: the whole postfix
// chain built on top of it is skipped and its value is nil, and no argument anywhere in
// the chain is evaluated (§4.3, §8.7). It travels only through the receiver position of
// a trailer; the evaluator turns it into nil at every other expression boundary, so a
// `?.` inside parentheses or inside an argument stops there.
var errNilChain = errors.New("mzs: nil chain")

// undefinedNameMessage is the §17 diagnostic for a name that resolved to nothing. A
// name that is a module the program never included is the common case now that nothing
// is ambient (§12.8), and saying so beats a suggestion list that cannot help.
func undefinedNameMessage(in *Interp, name string, visible []string) (string, nameFix) {
	if _, ok := lookupIncludable(in, name); ok {
		return fmt.Sprintf("undefined variable '%s' (add `include %s` at the top of the file)", name, name), nameFix{include: name}
	}
	if _, ok := moduleGateOf(name); ok {
		// A module that exists but is gated off: the fix is a host option, not a line
		// at the top of the file.
		return unknownModuleMessage(in, name), nameFix{}
	}
	if gap := capabilityGap(in, name); gap != "" {
		return fmt.Sprintf("undefined variable '%s': %s", name, gap), nameFix{}
	}
	return undefinedVariableError(name, visible).Msg, nameFix{rename: suggest(name, append(BuiltinNames(), visible...))}
}

// nameFix is what the message of undefinedNameMessage tells the reader to do, for the
// compiler to turn into a fix-it: write another name, or include a module.
type nameFix struct {
	rename  string
	include string
}

// ctrlOf reports whether err is a control signal, and which.
func ctrlOf(err error) (*ctrl, bool) {
	var c *ctrl
	if errors.As(err, &c) {
		return c, true
	}
	return nil, false
}

// isBreak reports a `break v` travelling out of a closure. A stdlib method must return
// such an error unchanged; the evaluator's method-call site turns it into the value of
// the whole call, which is what makes `xs.each { break 1 }` evaluate to 1 (§8.10).
func isBreak(err error) (Value, bool) {
	if c, ok := ctrlOf(err); ok && c.kind == ctrlBreak && c.label == "" {
		return c.val, true
	}
	return Nil(), false
}
