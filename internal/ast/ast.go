// Package ast defines the syntax tree of SPEC §6. It deliberately does not import
// internal/rx: a RegexLit stores the raw pattern and flag text, and the compile pass
// (SPEC §6.3, owned by the runtime) parks the compiled *rx.Regexp in Compiled as an
// `any`. Keeping ast free of rx is what lets the parser be written without waiting for
// the regex engine.
package ast

import "mzs/internal/token"

// Node is implemented by every syntax node. A node without a position is a bug (§17).
type Node interface {
	Pos() token.Pos
	End() token.Pos
	node()
}

// Expr is a node that produces a value. In mzs every control-flow construct is an
// expression (§4), so IfExpr and friends are Exprs.
type Expr interface {
	Node
	expr()
}

// Stmt is a node that may appear in a statement list. Every Expr reaches a StmtList
// wrapped in an ExprStmt.
type Stmt interface {
	Node
	stmt()
}

// RefKind records what an Ident resolved to during the compile pass (§6.3 step 4). An
// Ident still RefNone when Compile finishes is `undefined variable`: there is no bareword
// fallback (§9.3).
type RefKind uint8

const (
	RefNone RefKind = iota
	RefLocal
	RefGlobal
	RefFunc
	RefBuiltin
	RefModule
)

func (r RefKind) String() string {
	switch r {
	case RefLocal:
		return "local"
	case RefGlobal:
		return "global"
	case RefFunc:
		return "func"
	case RefBuiltin:
		return "builtin"
	case RefModule:
		return "module"
	}
	return "none"
}

// Param is one formal parameter. Rest marks a `*name` parameter, which may only be last.
// Parameter lists are parenthesised everywhere (D14), so a `fn` and a closure share this
// type.
type Param struct {
	Name    string
	Default Expr
	Rest    bool
	NamePos token.Pos
	Slot    int // filled by the compile pass; -1 until then
	// Contract is the kind written after the name, `amount: int` (RFC 0010), and "" for
	// a parameter without one. It is a name `is` accepts — a kind of §7.2, `number`,
	// `task`, or a record or enum name — and is checked when the parameter is bound.
	// Nilable is the trailing `?`, which also admits nil; ContractPos is the type name's
	// position.
	Contract    string
	Nilable     bool
	ContractPos token.Pos
}

// ContractText is the contract as written, `int` or `int?`, or "" when there is none.
func (p Param) ContractText() string {
	if p.Contract == "" {
		return ""
	}
	if p.Nilable {
		return p.Contract + "?"
	}
	return p.Contract
}

// NamedArg is one `name = value` argument at a call site (§8.7). It names a *parameter*
// of the callee, so unlike a Param it carries no slot: which frame slot it fills is
// decided at the call, where the callee's parameter list is known.
//
// Named arguments follow every positional one, and a name may appear once; both rules
// are the parser's (§5.6), so a NamedArg that reached the tree is well formed.
type NamedArg struct {
	Name    string
	Value   Expr
	NamePos token.Pos
	// Spread marks `**d` (RFC 0001): Name is empty, Value is the dict whose entries are
	// passed as named arguments, and NamePos is the position of the `**`. A spread is
	// not a name, so the parser's "named twice" rule cannot see through it; the call
	// does, once the dict's keys are known.
	Spread bool
}

// StrPart is one piece of a string literal: exactly one of Text and Expr is meaningful.
// A part with a nil Expr is a text part, even when Text is empty.
type StrPart struct {
	Text string
	Expr Expr
}

// IsText reports whether p is a literal run rather than an interpolation.
func (p StrPart) IsText() bool { return p.Expr == nil }

// ArmKind is the pattern form of one `match` arm (§5.3).
type ArmKind uint8

const (
	ArmValue ArmKind = iota // equality, or match when the pattern is a regex
	ArmIn                   // `in expr`
	ArmGuard                // `if expr`
	ArmElse                 // `else`
	ArmArray                // `[x, y]` — an array pattern, which binds (§8.15)
	ArmDict                 // `{kind: k}` — a dict pattern, which binds (RFC 0002)
)

func (k ArmKind) String() string {
	switch k {
	case ArmIn:
		return "in"
	case ArmGuard:
		return "guard"
	case ArmElse:
		return "else"
	case ArmArray:
		return "array"
	case ArmDict:
		return "dict"
	}
	return "value"
}

// MatchArm is one arm of a MatchExpr. Pats holds the arm's patterns, and more than one
// means "or" — including for ArmGuard, whose patterns are conditions tested for truth
// with the subject unconsulted. Guard is the arm's trailing `if` condition, which is an
// additional "and" (§5.3). ArmElse has no patterns and must be the last arm.
type MatchArm struct {
	Kind  ArmKind
	Pats  []Expr
	Guard Expr
	Body  *BlockStmt
	Pos   token.Pos
}

// ---------------------------------------------------------------------------
// Root and statements
// ---------------------------------------------------------------------------

// Program is a whole compilation unit. FrameSize is the number of local slots the top
// level needs, filled by the compile pass.
type Program struct {
	File      string
	Stmts     []Stmt
	Start     token.Pos
	Stop      token.Pos
	FrameSize int
}

// ExprStmt wraps an expression used for its value or its effect.
type ExprStmt struct {
	X Expr
}

// ReturnStmt unwinds to the nearest enclosing named function (§8.10). X may be nil.
type ReturnStmt struct {
	X    Expr
	Kw   token.Pos
	Stop token.Pos
}

// BreakStmt ends the nearest enclosing loop, or the call a closure was passed to.
// `break@rows` ends the loop labelled `@rows` instead (RFC 0007).
type BreakStmt struct {
	X Expr
	// Label is the name of a loop label without its '@', "" for none, and LabelPos is
	// where the '@' stands (RFC 0007).
	Label    string
	LabelPos token.Pos
	Kw       token.Pos
	Stop     token.Pos
}

// NextStmt ends the current closure invocation or loop iteration. `next@rows` starts
// the next iteration of the loop labelled `@rows` instead (RFC 0007).
type NextStmt struct {
	X Expr
	// Label is the name of a loop label without its '@', "" for none, and LabelPos is
	// where the '@' stands (RFC 0007).
	Label    string
	LabelPos token.Pos
	Kw       token.Pos
	Stop     token.Pos
}

// IncludeDecl is `include name` — a built-in module of §12.8 — or
// `include name from "path"` — another script, read through Options.ModuleLoader. Both
// bind Name in the scope the statement stands in; there is no ambient module, so this
// declaration is the only way `json`, `http` or a script of your own becomes a name
// (§12.8).
//
// `from` is not a keyword: the parser reads it positionally, so a variable may still be
// called `from`.
type IncludeDecl struct {
	Name    string
	Path    string // "" for a built-in module
	HasPath bool
	NamePos token.Pos
	PathPos token.Pos
	Kw      token.Pos
	Stop    token.Pos
}

// ExportDecl is `export fn f(…) { … }`, `export x = 1` or `export name`. Decl is the
// wrapped declaration for the first two forms and nil for the third, which exports a
// binding that already exists. Names is what the statement adds to the module's exports,
// in declaration order (§12.8).
type ExportDecl struct {
	Names []string
	// NamePos is where each of Names stands, in the same order.
	NamePos []token.Pos
	Decl    Stmt
	Kw      token.Pos
	Stop    token.Pos
}

// ConstDecl is `const x = e`, `const a, b = pair` or `const {x, y} = d` (RFC 0004): a
// binding no later assignment may write. X is the *AssignExpr or *DestructureAssign that
// binds, with Op DECLARE, since a const is created in the current scope as `:=` creates a
// name; Names is every identifier it binds, in source order.
type ConstDecl struct {
	Kw    token.Pos
	X     Expr
	Names []*Ident
}

// FnDecl is `fn name(...) { body }`. It is both a statement (hoisted, §8.2) and an
// expression (a `fn` in expression position evaluates to the function value). The frame
// the call needs is Body.FrameSize, which counts the parameter slots too.
//
// Async marks the `async fn` form of §8.14: the same declaration in every respect the
// compiler cares about — same scope, same frame, same hoisting — and a different thing
// at the call, where it starts a task instead of running the body. Kw is the `async`
// token in that form, so a diagnostic points at the modifier rather than past it.
type FnDecl struct {
	Name   string
	Params []Param
	Body   *BlockStmt
	Async  bool
	Kw     token.Pos
	// NamePos is where the name stands, as RecordDecl has had from the beginning. It is
	// the zero Pos for the anonymous form, which has no name to point at. A tool that
	// selects a declaration — go to definition, an outline, a rename one day — needs the
	// name and not the whole body, and Kw points at `fn`, which is not it.
	NamePos token.Pos
	Stop    token.Pos
}

// RecordDecl is `record Name(field, field = default)` (§7.8): a named shape over the
// dict mzs already has. It binds Name to a constructor and does nothing else — there is
// no class, no inheritance and no method table, so the functions that work on the shape
// stay free functions and are reached by UFCS like every other operation (D18).
//
// Fields are Params because the constructor binds them exactly as a `fn` binds its
// parameters: a default is an expression evaluated at each call, a name may be given as
// `Money(currency = "RUB")`, and a missing value is the arity diagnostic of §8.7 rather
// than a second set of rules. A `*rest` field is refused by the parser — a record has as
// many fields as it names.
//
// Type is filled by the compile pass with the runtime's *RecordType, the way RegexLit
// carries its compiled pattern: the identity a `match Money ->` arm asks about belongs to
// the declaration, so every Run of one *Program agrees on it and two declarations of the
// same name are two types.
type RecordDecl struct {
	Name    string
	Fields  []Param
	Type    any
	Kw      token.Pos
	NamePos token.Pos
	Stop    token.Pos
	// Enum is the `enum` this record is a variant of (RFC 0005), or nil for a record
	// declared on its own. A variant has no `record` keyword, so Kw is its name's position.
	Enum *EnumDecl
}

// EnumDecl is `enum Name { A(fields), B, … }` (RFC 0005): a closed set of record shapes
// under one name. Each variant is an ordinary RecordDecl that binds its constructor in the
// enclosing scope, exactly as a `record` statement would; what the enum adds is Name, a
// value that answers `x.is("Name")`, a `match` arm for any variant and `Name.variants`,
// and the compile-time check that a `match` over its variants names every one.
//
// Type is filled by the compile pass with the runtime's *EnumType, for the reason
// RecordDecl.Type is: the identity belongs to the declaration.
type EnumDecl struct {
	Name     string
	Variants []*RecordDecl
	Type     any
	Kw       token.Pos
	NamePos  token.Pos
	Stop     token.Pos
}

// BlockStmt is a statement list and a scope of its own: every `{ … }` is a closure, so
// every `{ … }` is a scope (D2, §8.2). FrameSize is the number of local slots that scope
// needs, filled by the compile pass; for a function or closure body it includes the
// parameter slots, so it is the size of the frame a call allocates.
//
// It is an Expr as well as a Stmt, because its value is the value of its last statement
// (§8.1) — the same thing an `if` body already yields. Only the braced clauses of a `try`
// put one in expression position (§8.11); a `{ … }` an operand position reads is a
// closure or a dict and neither is this node (D2, §3.12).
type BlockStmt struct {
	Stmts     []Stmt
	Start     token.Pos
	Stop      token.Pos
	FrameSize int
}

// ---------------------------------------------------------------------------
// Control flow (all expressions)
// ---------------------------------------------------------------------------

// IfExpr is `if cond { … }` and the `if` statement modifier (§6.2). Else is nil, a
// *BlockStmt, or a nested *IfExpr for `else if`. There is no `unless` (§5.6).
type IfExpr struct {
	Cond Expr
	Then *BlockStmt
	Else Stmt
	Kw   token.Pos
	Stop token.Pos
}

// WhileExpr is `while cond { … }` and the `while` statement modifier. There is no
// `until` and no `loop`: both are spelled with `while` (§5.6).
type WhileExpr struct {
	Cond Expr
	Body *BlockStmt
	// Label is the name of a loop label without its '@', "" for none, and LabelPos is
	// where the '@' stands (RFC 0007).
	Label    string
	LabelPos token.Pos
	Kw       token.Pos
	Stop     token.Pos
}

// ForExpr is `for k[, v] in iter { … }`. ValVar is "" for the one-variable form.
//
// A loop variable may be a pattern instead of a name (RFC 0002): `for [id, row] in
// pairs` and `for k, {total} in by_user`. KeyPat or ValPat is then the *ArrayPattern or
// *DictPattern, and KeyVar or ValVar is "" in its place. A pattern binds fresh names per
// iteration, as a name does, so it holds names and nested patterns only.
type ForExpr struct {
	KeyVar string
	ValVar string
	// Label is the name of a loop label without its '@', "" for none, and LabelPos is
	// where the '@' stands (RFC 0007).
	Label    string
	LabelPos token.Pos
	// KeyPos and ValPos are where KeyVar and ValVar stand, the zero Pos for a pattern or
	// an absent second variable, so a tool can point at a loop variable (references,
	// rename).
	KeyPos token.Pos
	ValPos token.Pos
	KeyPat Expr
	ValPat Expr
	Iter   Expr
	Body   *BlockStmt
	Kw     token.Pos
	Stop   token.Pos
}

// MatchExpr is `match [subject] { arms }` (§5.2). Subject is nil for the subject-less
// form, where every pattern is evaluated as a condition (§5.4). Arms are tested in order
// and the first one that fires wins; with no arm firing the value is nil.
type MatchExpr struct {
	Subject Expr
	Arms    []MatchArm
	Kw      token.Pos
	Stop    token.Pos
	// Enum is the *EnumDecl a checked match ranges over (RFC 0005), set by the compile
	// pass when every arm names a variant of that one enum and there is no `else`. With no
	// arm firing, such a match raises instead of yielding nil.
	Enum *EnumDecl
}

// TryExpr is the whole `try` form (§8.11): `try X else Y`, `try X else (e) -> Y` and the
// braced `try { … } else { … } ensure { … }`. X and Fallback hold an ordinary expression
// in the first two forms and a *BlockStmt in the braced one; the evaluator runs either
// the same way, which is what makes the braces sugar rather than a second semantics —
// with the one difference every brace carries, that a block is a scope (D2, §8.2).
//
// Var is "" unless the source bound the error dict. Fallback is nil when there is no
// `else` at all — `try { … } ensure { … }` releases without catching — and Ensure is nil
// when there is no `ensure`; the parser rejects a `try` with neither.
type TryExpr struct {
	X        Expr
	Var      string
	VarPos   token.Pos // where Var stands; the zero Pos when there is none
	Fallback Expr
	Ensure   *BlockStmt
	Kw       token.Pos
	Stop     token.Pos
}

// ---------------------------------------------------------------------------
// Expressions
// ---------------------------------------------------------------------------

type NilLit struct {
	Start token.Pos
	Stop  token.Pos
}

type BoolLit struct {
	Value bool
	Start token.Pos
	Stop  token.Pos
}

type IntLit struct {
	Value int64
	Start token.Pos
	Stop  token.Pos
}

type FloatLit struct {
	Value float64
	Start token.Pos
	Stop  token.Pos
}

// StrLit is a (possibly interpolated) string. mzs has no symbol type, so a literal
// string always has exactly one text part.
type StrLit struct {
	Parts []StrPart
	Start token.Pos
	Stop  token.Pos
}

// IsConst reports whether the literal has no interpolation, so the compile pass may
// fold it to a constant.
func (s *StrLit) IsConst() bool {
	for _, p := range s.Parts {
		if p.Expr != nil {
			return false
		}
	}
	return true
}

// ConstText returns the concatenated literal text; only meaningful when IsConst.
func (s *StrLit) ConstText() string {
	if len(s.Parts) == 1 {
		return s.Parts[0].Text
	}
	out := ""
	for _, p := range s.Parts {
		out += p.Text
	}
	return out
}

// RegexLit holds the *raw* pattern and flag letters exactly as they appeared between
// the slashes. Compiled is filled by the compile pass with an *rx.Regexp; ast keeps it
// as `any` so this package never imports internal/rx.
type RegexLit struct {
	Pattern  string
	Flags    string
	Compiled any
	Start    token.Pos
	Stop     token.Pos
}

type ArrayLit struct {
	Elems  []Expr
	Lbrack token.Pos
	Rbrack token.Pos
}

// DictLit keeps Keys and Vals parallel so insertion order (D11) is the source order.
// `{a: 1}` gives a StrLit key, `{}` gives an empty DictLit (D3).
type DictLit struct {
	Keys   []Expr
	Vals   []Expr
	Lbrack token.Pos
	Rbrack token.Pos
}

// Ident is a bare name. Ref and Slot are filled by the compile pass; a name that
// resolves to nothing is an error, not a string (§9.3).
type Ident struct {
	Name  string
	Ref   RefKind
	Slot  int
	Start token.Pos
	Stop  token.Pos
}

// GlobalVar is `$name`; Name includes the leading '$'. It is never resolved through the
// scope chain (D7).
type GlobalVar struct {
	Name  string
	Start token.Pos
	Stop  token.Pos
}

type UnaryExpr struct {
	Op    token.Kind
	X     Expr
	OpPos token.Pos
}

// BinaryExpr covers arithmetic, comparison, the match operators and `in` — membership,
// which is KW_IN in Op and spells the same question as an `in` arm of a `match` (§5.3).
// Ranges have their own node; short-circuit operators have their own node.
type BinaryExpr struct {
	Op    token.Kind
	L, R  Expr
	OpPos token.Pos
}

// LogicalExpr is `&&`, `||` and `??` — the short-circuiting operators (§8.5).
type LogicalExpr struct {
	Op    token.Kind
	L, R  Expr
	OpPos token.Pos
}

type TernaryExpr struct {
	Cond Expr
	Then Expr
	Else Expr
}

// RangeExpr is `a..b` and `a..<b` (Exclusive). The operator is non-associative (§5.1).
// As the whole index of `x[…]`, one bound may be nil: `x[a..]` and `x[..b]` (RFC 0006).
type RangeExpr struct {
	Lo        Expr
	Hi        Expr
	Exclusive bool
	OpPos     token.Pos
}

// AssignExpr covers `=`, `:=` and every compound assignment. Target is an *Ident,
// *GlobalVar, *IndexExpr or *FieldExpr; the evaluator evaluates the target exactly once (§6.2).
type AssignExpr struct {
	Target Expr
	Op     token.Kind
	Value  Expr
	OpPos  token.Pos
}

// ArrayPattern is the left side of a destructuring assignment and an array pattern in a
// `match` arm (§8.15). Brackets is false for the bare `a, b = …` form, which the parser
// accepts at statement level only.
//
// Elems holds one entry per position, and what an entry may be depends on the side it
// stands on. On the left of `=` it is a target: an *Ident, a *GlobalVar, an *IndexExpr
// or a nested *ArrayPattern. In a `match` arm a bare *Ident binds that position and any
// other expression is compared exactly as an ordinary arm pattern is (§5.3), so
// `[0, x]` fires on an array of two whose first element is 0 and binds the second.
//
// A pattern is never evaluated on its own: it is consumed by the node that owns it.
type ArrayPattern struct {
	Elems    []Expr
	Brackets bool
	Start    token.Pos
	Stop     token.Pos
}

// DictPattern is `{name, age: a, **rest}`: the left side of a destructuring assignment,
// an element of another pattern, a `for` loop variable, or a `match` arm (RFC 0002).
//
// Each entry names a key and says where its value goes. On the left of `=` the value is
// a target, as an ArrayPattern element is. In a `match` arm a bare *Ident binds, a nested
// pattern recurses, In marks `key: in expr` (membership), and any other expression is
// compared exactly as an arm pattern is (§5.3). A pattern is open: keys it does not name
// are ignored, unless Rest collects them.
//
// HasRest is a written `**`; Rest is its name, or nil for the anonymous `**` a `match`
// arm may use. Like ArrayPattern, a DictPattern is never evaluated on its own.
//
// Record is the name in front of a record shape, `Money {amount}` (RFC 0002): the arm
// also asks that the subject was built by that `record`. Whether a name is one is the
// compile pass's to say, because it follows the binding, and `choose {it}` is a call
// with a trailing closure unless `choose` is a record. For the two shapes that read both
// ways — `Name {}` and `Name {x}` — Alt holds the call reading, and the compile pass puts
// it in the pattern's place when the name is not a record. Alt is not walked.
//
// Module is the qualifier of `money.Money {amount}` (RFC 0003): Record is then the name
// of a record the module exports, not a binding of this unit, and Alt — when the brace
// reads both ways — is the method call with a trailing closure the same tokens are.
type DictPattern struct {
	Module  *Ident
	Record  *Ident
	Alt     Expr
	Entries []DictPatternEntry
	HasRest bool
	Rest    *Ident
	Lbrace  token.Pos
	Rbrace  token.Pos
	Stop    token.Pos
}

// DictPatternEntry is one `key: value` of a DictPattern. Short is the `{name}` form,
// whose Value is the *Ident spelled like the key.
type DictPatternEntry struct {
	Key    string
	KeyPos token.Pos
	KeyEnd token.Pos
	Value  Expr
	In     bool
	Short  bool
}

// DestructureAssign is `a, b = xs`, `[a, [b, c]] = xs`, `{name, age} = user` and their
// `:=` forms (§8.15). Pattern is an *ArrayPattern or a *DictPattern. The value of the
// expression is the right side, exactly as it is for `a = 1`. A right side of the wrong
// shape is a run-time error rather than a silent nil.
type DestructureAssign struct {
	Pattern Expr
	Op      token.Kind // ASSIGN or DECLARE
	Value   Expr
	OpPos   token.Pos
}

// IndexExpr is `x[i]` or `x[i, n]`; Index2 is nil for the one-argument form.
type IndexExpr struct {
	X      Expr
	Index  Expr
	Index2 Expr
	Lbrack token.Pos
	Rbrack token.Pos
}

// FieldExpr is `m.amount` on the left of an assignment (RFC 0003): a record's field
// written in place. It is the write `m["amount"] = v` makes, except that it never adds a
// key, so a name the compile pass accepted cannot grow a shape. On the right of `=` the
// same spelling is a *MethodCall with no arguments, dispatched at run time (§7.8); the
// parser builds a FieldExpr only where a value is written.
type FieldExpr struct {
	X       Expr
	Name    string
	NamePos token.Pos
	Stop    token.Pos
}

// CallExpr is `f(...)`. Named holds the `f(c = 5)` arguments, which bind by parameter
// name (§8.7). A trailing closure is not a field: the parser appends it to Args (§4.2).
type CallExpr struct {
	Fn     Expr
	Args   []Expr
	Named  []NamedArg
	Lparen token.Pos
	Stop   token.Pos
	// Variants marks the UFCS rewrite of `x.variants` where an enum is in sight (RFC
	// 0005): an enum receiver answers its own `.variants` ahead of the function, and any
	// other receiver gets the call exactly as written.
	Variants bool
}

// MethodCall is `recv.name(...)` and `recv?.name(...)`. `x.foo` without parentheses is a
// zero-argument call, not a field access (§4.2). Cache is reserved for the compile-time
// method cache of §14.4 and must not be mutated after Compile — a *Program is shared by
// concurrent Runs.
type MethodCall struct {
	Recv  Expr
	Name  string
	Args  []Expr
	Named []NamedArg
	Safe  bool
	// Local is set by the compile pass when a binding spelled Name is in lexical scope at
	// this call. Only then does the evaluator look the name up before the stdlib table
	// (§8.7), so a call with no such binding pays nothing for the rule.
	Local   bool
	Cache   any
	NamePos token.Pos
	Stop    token.Pos
}

// FuncLit is a closure literal `{ … }` — one of the two function-value forms (D2, §4.1),
// the other being an FnDecl with no name. A literal with no `(params) ->` list gets
// ImplicitIt and a single parameter named "it" (§8.9). The frame a call allocates is
// Body.FrameSize.
type FuncLit struct {
	Params     []Param
	Body       *BlockStmt
	ImplicitIt bool
	Start      token.Pos
	Stop       token.Pos
}

// Splat is `*x` and `**x` (RFC 0001, §8.16): the one node for every place a value is
// taken apart into positions or entries. Which job it does is the owner's to say:
//
//   - an element of an ArrayLit: `[*a, x]` puts a's elements there;
//   - an element of CallExpr.Args or MethodCall.Args: `f(*xs)` passes xs's elements as
//     positional arguments (a `**` at a call is a NamedArg with Spread instead);
//   - a key of a DictLit, with a nil value beside it: `{**d, k: v}` puts d's entries
//     there (Double is always true here);
//   - an element of an ArrayPattern: `a, *rest = xs` binds the middle as a new array,
//     and in a `match` arm a nil X is the anonymous `*` that skips without binding.
//
// A Splat is never evaluated on its own: like an ArrayPattern it is consumed by the node
// that owns it.
type Splat struct {
	X      Expr
	Double bool
	Star   token.Pos
	Stop   token.Pos
}

// GroupExpr is `( a; b; c )`; its value is the last statement. This is what lets a
// one-liner group statements inside an expression (§4).
type GroupExpr struct {
	Stmts  []Stmt
	Lparen token.Pos
	Rparen token.Pos
}

// ---------------------------------------------------------------------------
// Interface plumbing
// ---------------------------------------------------------------------------

func (*Program) node()           {}
func (*ExprStmt) node()          {}
func (*ReturnStmt) node()        {}
func (*BreakStmt) node()         {}
func (*NextStmt) node()          {}
func (*IncludeDecl) node()       {}
func (*ExportDecl) node()        {}
func (*ConstDecl) node()         {}
func (*FnDecl) node()            {}
func (*RecordDecl) node()        {}
func (*EnumDecl) node()          {}
func (*BlockStmt) node()         {}
func (*IfExpr) node()            {}
func (*WhileExpr) node()         {}
func (*ForExpr) node()           {}
func (*MatchExpr) node()         {}
func (*TryExpr) node()           {}
func (*NilLit) node()            {}
func (*BoolLit) node()           {}
func (*IntLit) node()            {}
func (*FloatLit) node()          {}
func (*StrLit) node()            {}
func (*RegexLit) node()          {}
func (*ArrayLit) node()          {}
func (*DictLit) node()           {}
func (*Ident) node()             {}
func (*GlobalVar) node()         {}
func (*UnaryExpr) node()         {}
func (*BinaryExpr) node()        {}
func (*LogicalExpr) node()       {}
func (*TernaryExpr) node()       {}
func (*RangeExpr) node()         {}
func (*AssignExpr) node()        {}
func (*ArrayPattern) node()      {}
func (*DictPattern) node()       {}
func (*DestructureAssign) node() {}
func (*IndexExpr) node()         {}
func (*FieldExpr) node()         {}
func (*CallExpr) node()          {}
func (*MethodCall) node()        {}
func (*FuncLit) node()           {}
func (*GroupExpr) node()         {}
func (*Splat) node()             {}

func (*ExprStmt) stmt()    {}
func (*ReturnStmt) stmt()  {}
func (*BreakStmt) stmt()   {}
func (*NextStmt) stmt()    {}
func (*IncludeDecl) stmt() {}
func (*ExportDecl) stmt()  {}
func (*ConstDecl) stmt()   {}
func (*FnDecl) stmt()      {}
func (*RecordDecl) stmt()  {}
func (*EnumDecl) stmt()    {}
func (*BlockStmt) stmt()   {}
func (*IfExpr) stmt()      {}
func (*WhileExpr) stmt()   {}
func (*ForExpr) stmt()     {}
func (*MatchExpr) stmt()   {}
func (*TryExpr) stmt()     {}

func (*BlockStmt) expr()         {}
func (*FnDecl) expr()            {}
func (*IfExpr) expr()            {}
func (*WhileExpr) expr()         {}
func (*ForExpr) expr()           {}
func (*MatchExpr) expr()         {}
func (*TryExpr) expr()           {}
func (*NilLit) expr()            {}
func (*BoolLit) expr()           {}
func (*IntLit) expr()            {}
func (*FloatLit) expr()          {}
func (*StrLit) expr()            {}
func (*RegexLit) expr()          {}
func (*ArrayLit) expr()          {}
func (*DictLit) expr()           {}
func (*Ident) expr()             {}
func (*GlobalVar) expr()         {}
func (*UnaryExpr) expr()         {}
func (*BinaryExpr) expr()        {}
func (*LogicalExpr) expr()       {}
func (*TernaryExpr) expr()       {}
func (*RangeExpr) expr()         {}
func (*AssignExpr) expr()        {}
func (*ArrayPattern) expr()      {}
func (*DictPattern) expr()       {}
func (*DestructureAssign) expr() {}
func (*IndexExpr) expr()         {}
func (*FieldExpr) expr()         {}
func (*CallExpr) expr()          {}
func (*MethodCall) expr()        {}
func (*FuncLit) expr()           {}
func (*GroupExpr) expr()         {}
func (*Splat) expr()             {}

// ---------------------------------------------------------------------------
// Positions
// ---------------------------------------------------------------------------

func (n *Program) Pos() token.Pos { return n.Start }
func (n *Program) End() token.Pos { return n.Stop }

func (n *ExprStmt) Pos() token.Pos { return nodePos(n.X) }
func (n *ExprStmt) End() token.Pos { return nodeEnd(n.X) }

func (n *ReturnStmt) Pos() token.Pos { return n.Kw }
func (n *ReturnStmt) End() token.Pos { return n.Stop }

func (n *BreakStmt) Pos() token.Pos { return n.Kw }
func (n *BreakStmt) End() token.Pos { return n.Stop }

func (n *NextStmt) Pos() token.Pos { return n.Kw }
func (n *NextStmt) End() token.Pos { return n.Stop }

func (n *IncludeDecl) Pos() token.Pos { return n.Kw }
func (n *IncludeDecl) End() token.Pos { return n.Stop }

func (n *ExportDecl) Pos() token.Pos { return n.Kw }
func (n *ExportDecl) End() token.Pos { return n.Stop }

func (n *ConstDecl) Pos() token.Pos { return n.Kw }
func (n *ConstDecl) End() token.Pos { return n.X.End() }

func (n *FnDecl) Pos() token.Pos { return n.Kw }
func (n *FnDecl) End() token.Pos { return n.Stop }

func (n *RecordDecl) Pos() token.Pos { return n.Kw }
func (n *RecordDecl) End() token.Pos { return n.Stop }
func (n *EnumDecl) Pos() token.Pos   { return n.Kw }
func (n *EnumDecl) End() token.Pos   { return n.Stop }

func (n *BlockStmt) Pos() token.Pos { return n.Start }
func (n *BlockStmt) End() token.Pos { return n.Stop }

func (n *IfExpr) Pos() token.Pos { return n.Kw }
func (n *IfExpr) End() token.Pos { return n.Stop }

func (n *WhileExpr) Pos() token.Pos { return n.Kw }
func (n *WhileExpr) End() token.Pos { return n.Stop }

func (n *ForExpr) Pos() token.Pos { return n.Kw }
func (n *ForExpr) End() token.Pos { return n.Stop }

func (n *MatchExpr) Pos() token.Pos { return n.Kw }
func (n *MatchExpr) End() token.Pos { return n.Stop }

func (n *TryExpr) Pos() token.Pos { return n.Kw }
func (n *TryExpr) End() token.Pos { return n.Stop }

func (n *NilLit) Pos() token.Pos   { return n.Start }
func (n *NilLit) End() token.Pos   { return n.Stop }
func (n *BoolLit) Pos() token.Pos  { return n.Start }
func (n *BoolLit) End() token.Pos  { return n.Stop }
func (n *IntLit) Pos() token.Pos   { return n.Start }
func (n *IntLit) End() token.Pos   { return n.Stop }
func (n *FloatLit) Pos() token.Pos { return n.Start }
func (n *FloatLit) End() token.Pos { return n.Stop }
func (n *StrLit) Pos() token.Pos   { return n.Start }
func (n *StrLit) End() token.Pos   { return n.Stop }
func (n *RegexLit) Pos() token.Pos { return n.Start }
func (n *RegexLit) End() token.Pos { return n.Stop }

func (n *ArrayLit) Pos() token.Pos { return n.Lbrack }
func (n *ArrayLit) End() token.Pos { return n.Rbrack }
func (n *DictLit) Pos() token.Pos  { return n.Lbrack }
func (n *DictLit) End() token.Pos  { return n.Rbrack }

func (n *Ident) Pos() token.Pos     { return n.Start }
func (n *Ident) End() token.Pos     { return n.Stop }
func (n *GlobalVar) Pos() token.Pos { return n.Start }
func (n *GlobalVar) End() token.Pos { return n.Stop }

func (n *UnaryExpr) Pos() token.Pos { return n.OpPos }
func (n *UnaryExpr) End() token.Pos { return nodeEnd(n.X) }

func (n *BinaryExpr) Pos() token.Pos { return nodePos(n.L) }
func (n *BinaryExpr) End() token.Pos { return nodeEnd(n.R) }

func (n *LogicalExpr) Pos() token.Pos { return nodePos(n.L) }
func (n *LogicalExpr) End() token.Pos { return nodeEnd(n.R) }

func (n *TernaryExpr) Pos() token.Pos { return nodePos(n.Cond) }
func (n *TernaryExpr) End() token.Pos { return nodeEnd(n.Else) }

func (n *RangeExpr) Pos() token.Pos {
	if n.Lo != nil {
		return nodePos(n.Lo)
	}
	return n.OpPos
}
func (n *RangeExpr) End() token.Pos {
	if n.Hi != nil {
		return nodeEnd(n.Hi)
	}
	// `x[a..]` (RFC 0006) ends with its operator.
	w := 2
	if n.Exclusive {
		w = 3
	}
	return token.Pos{Offset: n.OpPos.Offset + w, Line: n.OpPos.Line, Col: n.OpPos.Col + w}
}

func (n *AssignExpr) Pos() token.Pos { return nodePos(n.Target) }
func (n *AssignExpr) End() token.Pos { return nodeEnd(n.Value) }

func (n *ArrayPattern) Pos() token.Pos { return n.Start }
func (n *ArrayPattern) End() token.Pos { return n.Stop }

func (n *DictPattern) Pos() token.Pos {
	if n.Module != nil {
		return n.Module.Start
	}
	if n.Record != nil {
		return n.Record.Start
	}
	return n.Lbrace
}

// RecordName is the record a shape names as it is written, `Money` or `money.Money`. It is
// asked only of a record shape, one with Record set.
func (n *DictPattern) RecordName() string {
	if n.Module != nil {
		return n.Module.Name + "." + n.Record.Name
	}
	return n.Record.Name
}
func (n *DictPattern) End() token.Pos { return n.Stop }

func (n *DestructureAssign) Pos() token.Pos { return nodePos(n.Pattern) }
func (n *DestructureAssign) End() token.Pos { return nodeEnd(n.Value) }

func (n *IndexExpr) Pos() token.Pos { return nodePos(n.X) }
func (n *IndexExpr) End() token.Pos { return n.Rbrack }

func (n *FieldExpr) Pos() token.Pos { return nodePos(n.X) }
func (n *FieldExpr) End() token.Pos { return n.Stop }

func (n *CallExpr) Pos() token.Pos { return nodePos(n.Fn) }
func (n *CallExpr) End() token.Pos { return n.Stop }

func (n *MethodCall) Pos() token.Pos {
	if n.Recv != nil {
		return nodePos(n.Recv)
	}
	return n.NamePos
}
func (n *MethodCall) End() token.Pos { return n.Stop }

func (n *FuncLit) Pos() token.Pos { return n.Start }
func (n *FuncLit) End() token.Pos { return n.Stop }

func (n *GroupExpr) Pos() token.Pos { return n.Lparen }
func (n *GroupExpr) End() token.Pos { return n.Rparen }

func (n *Splat) Pos() token.Pos { return n.Star }
func (n *Splat) End() token.Pos { return n.Stop }

func nodePos(n Node) token.Pos {
	if n == nil {
		return token.Pos{}
	}
	return n.Pos()
}

func nodeEnd(n Node) token.Pos {
	if n == nil {
		return token.Pos{}
	}
	return n.End()
}
