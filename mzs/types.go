package mzs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"mzs/internal/ast"
	"mzs/internal/lru"
	"mzs/internal/rx"
)

// This file declares the types the whole package hangs off. The evaluator owns their
// behaviour — interp.go writes New/Compile/Eval/Run/RunResult, eval.go and call.go
// write the tree walk — and may append fields; it must not change the shapes that
// options.go, host.go, methods.go and the stdlib already read.

// Interp is a compiled-program factory and a registry of host capabilities. One
// *Interp serves unlimited concurrent Runs. Register, RegisterModule and SetGlobal are
// setup-only: they are not safe once the first Run has started (§13.3).
type Interp struct {
	opts    Options
	globals map[string]Value // defaults installed with SetGlobal, copied per Run
	funcs   map[string]Value // host functions installed with Register
	modules map[string]Value // host modules installed with RegisterModule
	removed map[string]bool  // names dropped with Unregister
	progs   *lru.Cache[string, *Program]
	rxc     *lru.Cache[string, *rx.Regexp]
	started atomic.Bool
	// randMu serialises reads of opts.CryptoRand. crypto.random reads with the Run's
	// lock released, so two tasks may read at once, and an io.Reader need not allow it:
	// with this, each call takes whole, successive bytes of the source (RFC 0016 §7).
	randMu sync.Mutex
}

// initState prepares an Interp for use. interp.go's New MUST call it exactly once
// before returning; every other method assumes the maps and caches exist.
func (in *Interp) initState(opts Options) {
	in.opts = opts.normalize()
	// The one slice in Options is copied, so a host that edits its own list after New
	// changes nothing here: not a Compile in flight, and not a cached Program compiled
	// under the old list.
	in.opts.AllowWarnings = slices.Clone(in.opts.AllowWarnings)
	in.globals = make(map[string]Value)
	in.funcs = make(map[string]Value)
	in.modules = make(map[string]Value)
	in.removed = make(map[string]bool)
	in.progs = lru.New[string, *Program](in.opts.ProgramCache)
	in.rxc = lru.NewCost[string, *rx.Regexp](in.opts.RegexCacheSize, regexCacheBytes)
}

// Options returns a copy of the normalised options this interpreter runs with.
func (in *Interp) Options() Options {
	o := in.opts
	o.AllowWarnings = slices.Clone(o.AllowWarnings)
	return o
}

// regexCacheBytes bounds what the shared regex cache keeps alive, by the estimate of
// rx.Regexp.Size (§11.4). The count bound alone let 256 patterns of a few hundred
// kilobytes each pin gigabytes in an Interp after the Run that compiled them was gone.
// A pattern estimated at more than an eighth of it is compiled and not cached at all.
const regexCacheBytes = 8 << 20

// regexCompileBytesPerStep is how many bytes of a pattern compiled at run time cost one
// step (§11.4). Compiling is parsing, simplifying and lowering the pattern, and then
// counting what it lowered to; a byte of pattern costs about what a step does.
const regexCompileBytesPerStep = 1

// compileRegex compiles a pattern of the program's source through the shared LRU
// (§11.4): the literals, at Compile time, and a literal a hand-built tree left
// uncompiled. What a Run builds while it runs goes through runState.compileRegex,
// which is bounded and charged.
func (in *Interp) compileRegex(pattern, flags string) (*rx.Regexp, error) {
	key := pattern + "\x00" + flags
	if r, ok := in.rxc.Get(key); ok {
		return r, nil
	}
	r, err := rx.Compile(pattern, flags)
	if err != nil {
		return nil, regexErrorf("%s", err.Error())
	}
	r.SetBudget(in.opts.RegexSteps)
	in.cacheRegex(key, r)
	return r, nil
}

// cacheRegex keeps r unless it is large enough to crowd out every other pattern.
func (in *Interp) cacheRegex(key string, r *rx.Regexp) {
	if size := int64(r.Size()); size <= regexCacheBytes/8 {
		in.rxc.AddCost(key, r, size)
	}
}

// compileRegex is the `regex()` builtin, Ctx.Regex and Ctx.RegexOf: a pattern the Run
// built while it ran (§11.4). Such a pattern can be as long as a string is allowed to
// be, so it is bounded and paid for before anything is compiled — MaxRegexBytes refuses
// a long one as a catchable `regex` error, the compile is charged a step per byte, and
// the program it compiles to is charged to the memory budget, where the walk then
// weighs it for as long as the Run holds it (§14.2).
func (rs *runState) compileRegex(pattern, flags string) (*rx.Regexp, error) {
	if max := rs.opts.MaxRegexBytes; len(pattern) > max {
		return nil, wrapError(ErrKindRegex, sentinels{ErrRegexLimit, ErrBudget},
			"pattern too long: %d bytes exceeds the limit of %d (MaxRegexBytes)", len(pattern), max)
	}
	key := pattern + "\x00" + flags
	if r, ok := rs.in.rxc.Get(key); ok {
		return r, rs.step(1)
	}
	if err := rs.step(1 + int64(len(pattern))/regexCompileBytesPerStep); err != nil {
		return nil, err
	}
	est := int64(len(pattern)) * regexPerRun
	if err := rs.charge(est); err != nil {
		return nil, err
	}
	r, err := rx.Compile(pattern, flags)
	if err != nil {
		return nil, regexErrorf("%s", err.Error())
	}
	r.SetBudget(rs.opts.RegexSteps)
	// A short pattern can lower to a long program — `a{1000}` is seven bytes — so what
	// it really came to is charged on top of the estimate, in memory and in steps.
	if extra := int64(r.Size()) - est; extra > 0 {
		if err := rs.step(extra / regexPerRun); err != nil {
			return nil, err
		}
		if err := rs.charge(extra); err != nil {
			return nil, err
		}
	}
	rs.in.cacheRegex(key, r)
	return r, nil
}

// Program is a compiled script. It is immutable and may be run concurrently from many
// goroutines; all mutable state lives in the per-Run frame (§6.3).
type Program struct {
	name      string
	src       string
	file      *ast.Program
	warnings  []Warning
	frameSize int
}

// newProgram is what interp.go's Compile builds its result with.
func newProgram(name, src string, file *ast.Program, warns []Warning) *Program {
	p := &Program{name: name, src: src, file: file, warnings: warns}
	if file != nil {
		p.frameSize = file.FrameSize
	}
	return p
}

// Source returns the text the program was compiled from.
func (p *Program) Source() string { return p.src }

// Name returns the diagnostic name given to Compile.
func (p *Program) Name() string { return p.name }

// Warnings returns the compile-time warnings (§11.5, §17). Each call returns a fresh
// copy, fixes included: a Program is shared and immutable, so a caller adapting one
// warning's edits must not change what the next caller reads.
func (p *Program) Warnings() []Warning {
	if p.warnings == nil {
		return nil
	}
	out := make([]Warning, len(p.warnings))
	for i, w := range p.warnings {
		if w.Fix != nil {
			f := *w.Fix
			f.Edits = append([]Edit(nil), f.Edits...)
			w.Fix = &f
		}
		out[i] = w
	}
	return out
}

// String pretty-prints the AST, which is what `mzs --ast` shows.
func (p *Program) String() string {
	if p == nil || p.file == nil {
		return ""
	}
	return ast.Dump(p.file)
}

// ast returns the syntax tree for the evaluator.
func (p *Program) tree() *ast.Program { return p.file }

// Result is the richer return of RunResult (§13.3).
type Result struct {
	Value   Value
	Globals map[string]Value
	Steps   int64
	Elapsed time.Duration
	// Tests is what the `test` module recorded, one entry per `test.case`, in the order
	// they ran (§12.18). It is empty for a program that never included the module, which
	// is every program but a test file.
	Tests []TestCase
	// PeakMemory is the most the memory walk found live at once, in bytes (§14.2). It is
	// what a host reads to size Options.MaxMemory: 0 when the Run never walked, because
	// it never came near the budget, or when the budget is disabled.
	PeakMemory int64
	// Profile is where the Run's steps went, by function and by call path (RFC 0019
	// §4). It is nil unless Options.Profile is set.
	Profile *Profile
}

// Func is a callable: a script `fn`, a `{ … }` closure literal, or a Go function
// installed by the host. Closures capture their defining Env by reference, so assigning
// to an outer local from inside a closure mutates the outer local (§7.7).
type Func struct {
	Name   string
	Params []ast.Param
	Body   *ast.BlockStmt
	Env    *Env
	Host   HostFunc
	Arity  int  // -1 for variadic
	Lambda bool // true for a `{ … }` literal, false for a named `fn` (§7.7)
	Async  bool // true for `async fn`: the call starts a task and returns it (§8.14)
	// Record is the shape a `record` declaration's constructor builds, and nil for every
	// other function (§7.8). The call binds Params the way any other script function's
	// call does; what differs is that there is no body — the bound parameters *are* the
	// dict it hands back.
	Record *RecordType
	// Enum is set on the value an `enum` declaration binds its name to (RFC 0005). It is
	// a function only so that no tenth kind of value is needed: calling it is refused, and
	// what it answers is `.variants`, a `match` arm for any variant, and its printed form.
	Enum *EnumType
	// file is the program or module the function was written in. A call makes it the
	// current file for the body, so an exported function's errors and frames name the
	// module rather than whichever file called it (§8.11, §12.8).
	file string
	// tree is the program the function was written in. Its body is a part of that tree
	// but does not keep the rest alive, and coverage counts a node only while its tree
	// lives (RFC 0019 §3): holding it here keeps a function's hits counted for as long as the
	// function can be called, in this Run or a later one it is handed to.
	tree *ast.Program
	// Frame is the number of local slots one invocation needs, from the compile pass.
	// It mirrors Body.FrameSize for script functions and is 0 for host functions.
	Frame int
}

// LenientArity reports whether the arity check is skipped for this function. Closure
// literals are exempt (§7.7): they are handed to library functions that decide how many
// values to pass, so extra arguments are dropped and missing ones become nil. That is
// what lets `dict.each { (k, v) -> … }` and `dict.each { it }` both work. A named `fn`
// and a host function are always checked.
func (f *Func) LenientArity() bool { return f != nil && f.Lambda && f.Host == nil }

// Env is one lexical scope. Every `{ … }` is a closure, so every `{ … }` — including
// an `if`, `while`, `for` or `match` body — invokes one and gets its own Env (D2, §8.2).
// Lookup walks the parent chain; the compile pass resolves most references to a slot
// index so the hot path never touches the name list.
type Env struct {
	parent *Env
	names  []string
	slots  []Value
	// consts holds the names whose latest binding in this scope is a const (RFC 0004).
	// Define drops a name from it, so a later binding of the same name here is not
	// taken for the const. It stays nil for a scope without one, which keeps `:=` and
	// the const checks O(1) there.
	consts map[string]bool
}

// newEnv creates a scope with room for size locals.
func newEnv(parent *Env, size int) *Env {
	e := &Env{parent: parent}
	if size > 0 {
		e.names = make([]string, 0, size)
		e.slots = make([]Value, 0, size)
	}
	return e
}

// Parent returns the enclosing scope, or nil at the top.
func (e *Env) Parent() *Env { return e.parent }

// Lookup finds a binding by name, walking outwards.
func (e *Env) Lookup(name string) (Value, bool) {
	for s := e; s != nil; s = s.parent {
		for i := len(s.names) - 1; i >= 0; i-- {
			if s.names[i] == name {
				return s.slots[i], true
			}
		}
	}
	return Nil(), false
}

// Assign writes to the nearest existing binding and reports whether it found one.
// Plain `=` creates the binding in the current scope when this returns false (§8.2).
func (e *Env) Assign(name string, v Value) bool {
	for s := e; s != nil; s = s.parent {
		for i := len(s.names) - 1; i >= 0; i-- {
			if s.names[i] == name {
				s.slots[i] = v
				return true
			}
		}
	}
	return false
}

// Define creates or shadows a binding in this scope, which is what `:=` does.
func (e *Env) Define(name string, v Value) int {
	if e.consts != nil {
		delete(e.consts, name)
	}
	e.names = append(e.names, name)
	e.slots = append(e.slots, v)
	return len(e.slots) - 1
}

// MarkConst records that the binding of name just made in this scope is a const.
func (e *Env) MarkConst(name string) {
	if e.consts == nil {
		e.consts = map[string]bool{}
	}
	e.consts[name] = true
}

// IsConst reports whether the nearest binding of name is a const, which is the binding
// `=` would write. Without a const anywhere in the chain it answers after one walk of
// the scopes; otherwise it looks the name up as the Assign that follows it does.
func (e *Env) IsConst(name string) bool {
	marked := false
	for s := e; s != nil && !marked; s = s.parent {
		marked = s.consts != nil
	}
	if !marked {
		return false
	}
	for s := e; s != nil; s = s.parent {
		if s.consts[name] {
			return true
		}
		if s.binds(name) {
			return false
		}
	}
	return false
}

// constHere reports whether this scope's own binding of name is a const, which is what
// `:=` would shadow.
func (e *Env) constHere(name string) bool {
	return e.consts[name]
}

// binds reports whether this scope has a binding of name.
func (e *Env) binds(name string) bool {
	for i := len(e.names) - 1; i >= 0; i-- {
		if e.names[i] == name {
			return true
		}
	}
	return false
}

// Set is `=`: assign where the name already lives, otherwise create it here.
func (e *Env) Set(name string, v Value) {
	if !e.Assign(name, v) {
		e.Define(name, v)
	}
}

// Slot and SetSlot are the resolved-reference fast path.
func (e *Env) Slot(i int) Value {
	if i < 0 || i >= len(e.slots) {
		return Nil()
	}
	return e.slots[i]
}

func (e *Env) SetSlot(i int, v Value) {
	if i >= 0 && i < len(e.slots) {
		e.slots[i] = v
	}
}

// Len is the number of bindings in this scope alone.
func (e *Env) Len() int { return len(e.slots) }

// runState is the mutable state of one Run: the globals table, the budget, the call
// stack. It is never shared between Runs, which is what makes two concurrent
// dialogues on the same *Program isolated (§10).
//
// The evaluator owns this type's behaviour and may append fields.
type runState struct {
	in   *Interp
	ctx  context.Context
	opts *Options
	file string
	// tree is the program whose code is running: the Run's own, a module's while its
	// statements run, a function's while its body does. A function made here keeps it.
	tree    *ast.Program
	globals map[string]Value
	stack   []Frame

	// sh is the half of the Run every task shares: the lock that serialises them, the
	// step counter they all spend from, and the group the Run joins before it returns
	// (§8.14). A task runs on a copy of this struct — its own stack, depth and file —
	// and the two halves are exactly what may and may not diverge.
	sh *runShared
	// task is the task this state belongs to, or nil in the main program. It is what
	// makes `t.await` inside t itself a diagnostic rather than a hang.
	task *task

	limit    int64
	tick     int
	deadline time.Time
	hasDL    bool
	depth    int
	maxDepth int

	// rxMeter is what this state's regex calls are charged to, and rxAcc the
	// backtracking steps of the current call not yet worth an interpreter step
	// (regexMeter). rxOwner is the state the meter was made for: a task's state is a
	// copy of its parent's, and must not charge through the parent's meter.
	rxMeter rx.Meter
	rxAcc   int
	rxOwner *runState

	// hostCtx is what Ctx.Context hands a host function: ctx with the Run's deadline on
	// it, so a blocking call the host makes with it ends when the Run's time does. It is
	// made on first use and remade when ctx or the deadline moved — a task has a context
	// of its own, and http.serve re-arms the deadline per request (hostContext).
	hostCtx    context.Context
	hostParent context.Context
	hostDL     time.Time
	hostCancel context.CancelFunc
	// pending is a limit Ctx.Blocking found broken when the host's wait returned. The
	// host function cannot be made to return it, so the call site does: whatever the
	// function answered, the Run ends there (afterHost).
	pending error

	// modules caches the script modules this Run has loaded, keyed on the name the
	// loader resolved, and loading is the include stack that catches a cycle. exports
	// collects the names the module currently being loaded exported, in order; it is
	// nil while the main program runs (§12.8).
	modules map[string]Value
	// cov is Options.Coverage, or nil: read once per statement, so it is a field of
	// its own rather than a load through opts.
	cov *Coverage
	// pnode is where this Run, or this task, stands in the profile's call tree: nil when
	// the Run does not profile. A task starts at the node of the call that spawned it.
	pnode *profNode
	// pdeep counts the calls open below profMaxDepth, all standing in one (deeper)
	// node: 0 when the Run is above the bound.
	pdeep   int
	loading []string
	exports []string

	// roots is what this state is holding right now, for the memory walk (§14.2): the
	// scopes that are executing, the arguments of the calls in progress, and the values
	// the evaluator and the stdlib hold in Go variables while they call back into the
	// script. It is pushed and popped like the call stack, and a task starts with none.
	roots []memRoot
	held  []Value

	// testGroups is the `test.group` names around the code running now, outermost
	// first, and testDepth is how many `test.case` blocks it is inside (§12.18). They are
	// per state rather than shared because they are the shape of the code a state is
	// running: a task started inside a group is inside it too, and one started elsewhere
	// is not.
	testGroups []string
	testDepth  int
	// testOut is the capture of the innermost case this state is running inside, under
	// Options.Test.Capture, or nil. It is per state for the reason the groups are: a task
	// started inside a case prints into that case, and two cases running in two tasks
	// at once each keep their own output, whichever finishes first.
	testOut *caseOut
}

// caseOut is one case's captured output. A task can outlive the case that started it,
// so a capture is closed rather than dropped when its case ends, and what is printed
// into a closed one goes to the case around it — or to Stdout — instead of nowhere.
//
// A capture is bounded by Options.MaxStringBytes, like any string the Run makes: past it,
// what a case prints is dropped and the capture says it was truncated, so a case that
// prints without end cannot hold the runner's memory hostage (§12.18, §14.1).
type caseOut struct {
	b         strings.Builder
	limit     int
	truncated bool
	done      bool
	parent    *caseOut
}

// write keeps what fits under the limit, cut at a rune boundary, and reports the whole
// write as done: a print that overflows a capture is not the script's error.
func (w *caseOut) write(p []byte) (int, error) {
	if w.truncated {
		// Once something was dropped, nothing after it is kept: the capture stays a
		// prefix of what the case printed, not a prefix with later scraps in the gap.
		return len(p), nil
	}
	room := w.limit - w.b.Len()
	if len(p) <= room {
		return w.b.Write(p)
	}
	if room > 0 {
		for room > 0 && !utf8.RuneStart(p[room]) {
			room--
		}
		w.b.Write(p[:room])
	}
	w.truncated = true
	return len(p), nil
}

// lastRuneStart is the index of the byte the last rune of s starts at, or -1.
func lastRuneStart(s string) int {
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			return i
		}
	}
	return -1
}

// text is the captured output, with a note at the end when some of it was dropped.
func (w *caseOut) text() string {
	if !w.truncated {
		return w.b.String()
	}
	s := w.b.String()
	// A rune whose bytes came in two writes may have been cut between them; what is kept
	// ends on a whole rune, so Output is valid UTF-8 whatever the writes were.
	if i := lastRuneStart(s); i >= 0 && !utf8.FullRuneInString(s[i:]) {
		s = s[:i]
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + fmt.Sprintf("… (output truncated at %d bytes)\n", w.limit)
}

// newRunState builds the per-Run state with the budget already armed.
func newRunState(in *Interp, ctx context.Context, file string, globals map[string]Value) *runState {
	rs := &runState{
		in:       in,
		ctx:      ctx,
		opts:     &in.opts,
		file:     file,
		globals:  globals,
		sh:       &runShared{},
		limit:    in.opts.StepBudget,
		maxDepth: in.opts.MaxDepth,
		// The module cache is created here rather than on first use because a task runs
		// on a copy of this struct: an `include` inside a task must land in the map the
		// whole Run shares, not in one the copy grew for itself (§12.8).
		modules: map[string]Value{},
		cov:     in.opts.Coverage,
	}
	if in.opts.Timeout > 0 {
		rs.deadline = time.Now().Add(in.opts.Timeout)
		rs.hasDL = true
	}
	if rs.globals == nil {
		rs.globals = make(map[string]Value)
	}
	return rs
}

// evalCall is the seam between the stdlib and the evaluator. call.go installs the real
// implementation from an init(); every path that invokes a script function — Ctx.Call,
// Ctx.CallClosure, a host function calling back into a closure it was handed — goes
// through here, so no stdlib file needs to know how frames are built.
//
// closure is the trailing closure to attach to the call (Nil() for none). The returned
// error may be a control signal: a `return` or `break` that escaped fn's body (§8.10).
var evalCall = func(c *Ctx, fn Value, args []Value, closure Value) (Value, error) {
	return Nil(), newError(ErrKindInternal, "mzs: evaluator not installed")
}

// globalName normalises a global's spelling: the table is keyed on the '$'-prefixed
// form, and the host may pass either (§10).
func globalName(name string) string {
	if name == "" || name[0] == '$' {
		return name
	}
	return "$" + name
}
