// Package resolve carries what the compile pass knows about names to the tools that need
// it — the language server's references and rename (RFC 0019 §5) — without making it
// part of the mzs package's API.
//
// The compile pass already decides, scope by scope, which binding every name reaches:
// that is how it tells `undefined variable` from a local, a module from a value, and a
// method from a call of a script function (§6.3, §8.2, §4.3). A tool that answered the
// same question on its own would be a second implementation of those rules, and the two
// would drift. So the compiler records its answers here when asked, and only then: a
// normal Compile passes no Recorder and pays one nil check per binding.
//
// The mzs package installs Hook when it is initialised; this package cannot import mzs,
// and the indirection is what keeps the recording out of mzs's exported surface.
package resolve

import "mzs/internal/token"

// Kind is how a binding came to exist.
type Kind int

const (
	// Assigned is a binding an `=`, `||=` or `??=` created, directly or through a
	// destructuring, because no enclosing scope had the name (§8.2).
	Assigned Kind = iota
	// Declared is a binding `:=` created (§8.2).
	Declared
	// Param is a parameter of a `fn` or of a closure with a written parameter list.
	Param
	// It is the parameter a bare `{ … }` closure gets (§8.9). It is never written.
	It
	// Field is a field of a `record`: a parameter of its constructor (§7.8).
	Field
	// Fn is a `fn` declaration's name.
	Fn
	// Record is a `record` declaration's name.
	Record
	// Module is the name of an `include` of a built-in module, which names the module
	// itself and cannot be chosen (§12.8).
	Module
	// Include is the name of an `include … from` a path, which the program chooses.
	Include
	// Loop is a `for` variable, a name or a name in its pattern.
	Loop
	// Arm is a name a `match` arm's pattern binds.
	Arm
	// Rescue is the error a `try … (e) -> …` binds.
	Rescue
	// Enum is an `enum` declaration's name (RFC 0005).
	Enum
)

// Scope is one scope of the compile pass: the file's, or one `{ … }` (D2, §8.2).
type Scope struct {
	Parent *Scope
	// Func marks the scope of a function or closure body, a record's field scope
	// included: the code in it runs when it is called, not where it is written.
	Func bool
}

// Binding is one binding. A scope holds at most one binding of a name: `x := 1` twice
// in one scope writes one variable, and is one binding here.
type Binding struct {
	Name  string
	Pos   token.Pos // the name where the binding was created
	Kind  Kind
	Scope *Scope
	// Maybe marks a binding created where its declaration might not run: the right of
	// `&&`, `||` or `??`, the value of `||=`, `&&=` or `??=`, a ternary's arm, a `try`
	// clause that is not a block, a match arm's pattern or guard, a `?.` call's
	// arguments, or a parameter's default. While
	// it has not run, the name reaches whatever binding it reached before, so which
	// binding a later occurrence reaches is known only at run time.
	Maybe bool
	// Sure is where the binding surely exists from: its own name when its declaration
	// always runs, or else the first later declaration of it in its scope that always
	// runs (`x := 2` after `false && (x := 1)`). It is not valid when there is none.
	Sure token.Pos
}

// UseKind says what an occurrence of a name is.
type UseKind int

const (
	// Name is the name standing on its own: a read, the target of a write, or where a
	// binding is created. B is nil for a name no binding answers at compile time: a
	// builtin, a host function, or the name `defined(x)` asks about, which need not
	// exist; any other unresolved name is an error.
	Name UseKind = iota
	// Short is a `{name}` entry of a dict or record pattern: the key and the binding it
	// creates or writes are spelled once, so renaming the binding must keep the key.
	Short
	// Method is `.name` the compile pass rewrote into a call of name (§4.3, §6.3): of B,
	// or of a builtin or host function when B is nil.
	Method
	// MethodLocal is `.name` that is a method, a record field or an imported field, and
	// is also a binding's name in scope or anywhere in the unit: at run time the binding
	// is tried first when it holds a function, and the value decides otherwise (§8.7).
	// B is the binding in scope, or nil when the name is only bound elsewhere.
	MethodLocal
	// MethodFree is `.name` that no binding can answer: a method, a field, or an
	// undefined method. B is nil.
	MethodFree
	// Contract is the name a parameter or field contract gives (RFC 0010). The run
	// matches it by spelling against every record, variant and enum it declares, not by
	// scope, so no binding is recorded: B is nil, and a tool takes the contract together
	// with every record, variant or enum binding of the unit spelled the same.
	Contract
)

// Use is one occurrence of a name.
type Use struct {
	Pos  token.Pos // where the name starts
	Name string
	Kind UseKind
	B    *Binding
	// Write marks the target of a write to a binding that already existed: `x = 2`
	// after `x = 1`, a `fn` or `record` that writes an enclosing binding.
	Write bool
	// Scope is the scope the occurrence stands in. A name inside a function body is
	// looked up when the body runs, so a binding the enclosing code makes after the
	// function may answer it then (§8.2); the scope is what lets a tool see that.
	Scope *Scope
	// Builtin marks an occurrence that reaches no binding but that a builtin or a host
	// function answers by its name, or, for the callee of a prefix call with a first
	// argument and for a MethodLocal `.name`, a stdlib method row or a field (§12, §8.7). In a function body, that holds until a binding
	// of the name made later exists (§8.2, §8.7).
	Builtin bool
}

// Result is everything the compile pass recorded for one source.
type Result struct {
	Bindings []*Binding
	// Uses are in the order the compile pass met them, which is not source order.
	Uses []Use
	// Errors is how many errors the compile reported; a tool may refuse to act on a
	// file the compiler could not make sense of.
	Errors int
	// Checked says, for each `match` with a subject in the order the compile pass met
	// them, whether it is checked over an enum (RFC 0005) — and over which: the enum's
	// declaration site, or the zero Pos. A rename must leave every entry as it was.
	Checked []token.Pos
	// Variants lists, in the order the compile pass met them, the `.variants` calls an
	// enum could answer ahead of a function (RFC 0005). The mark goes with the spelling,
	// so a rename must leave the list as it was.
	Variants []token.Pos
}

// Recorder collects a Result while the compile pass runs.
type Recorder struct {
	Result
	seen map[token.Pos]bool
}

// Bind records a new binding and its occurrence where it is created.
func (r *Recorder) Bind(name string, pos token.Pos, kind Kind, s *Scope, use UseKind) *Binding {
	b := &Binding{Name: name, Pos: pos, Kind: kind, Scope: s}
	r.Bindings = append(r.Bindings, b)
	// An implicit `it` is written nowhere; its Pos is the closure's brace.
	if kind != It {
		r.Use(Use{Pos: pos, Name: name, Kind: use, B: b, Scope: s})
	}
	return b
}

// Use records an occurrence. A position is recorded once: the compile pass reaches a
// hoisted declaration's name both when it hoists it and when it compiles it.
func (r *Recorder) Use(u Use) {
	if !u.Pos.IsValid() {
		return
	}
	if r.seen == nil {
		r.seen = map[token.Pos]bool{}
	}
	if r.seen[u.Pos] {
		return
	}
	r.seen[u.Pos] = true
	r.Uses = append(r.Uses, u)
}

// Hook compiles src, named name, with the options of in — a *mzs.Interp, which this
// package cannot name — and returns what the compile pass recorded. Nothing is cached
// and nothing runs. The Result is nil when the source does not parse: a tree the parser
// had to recover is not one to rename names in. Hook is nil only before the mzs package
// is initialised.
var Hook func(in any, name, src string) *Result
