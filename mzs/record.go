package mzs

import (
	"strings"

	"mzs/internal/ast"
	"mzs/internal/token"
)

// Records (SPEC §7.8). `record Money(amount, currency)` is not a tenth kind of value: it
// is a **name for a shape** over the dict mzs already has, so `json`, `keys`, `dig`,
// `each`, `==` and every other dict row go on meaning exactly what they meant, and the
// only thing that is new is a label the value carries.
//
// The label answers three questions and no others:
//
//	type(m) == "Money"                  what shape is this
//	m.amount                            read a field by name
//	match m { Money -> …; else -> … }   dispatch on the shape
//
// Everything a class would add is deliberately absent (§1.2): no inheritance, no methods
// on the type, no `method_missing`. Functions over a record stay free functions and are
// reached by UFCS like any other operation (D18), which is what keeps one namespace and
// one spelling per thing.
//
// The label is provenance and not content, in the same sense odict's `src` is: equality,
// hashing, JSON, `keys` and iteration all ignore it, so a `Money` and a hand-written dict
// with the same entries are the same value. What propagates it is the copy a record makes
// of itself — `dup` and `merge` — because those answer "the same shape with one field
// changed", which is the `with`-update the shape exists for.

// RecordType is one `record` declaration. It is created by the compile pass and shared by
// every value the constructor builds, so identity is the question a `match Money ->` arm
// asks: two declarations of the same name are two types, and one declaration is one type
// across every Run of the program that holds it.
type RecordType struct {
	Name   string
	Fields []string
	// Enum is the enum this shape is a variant of (RFC 0005), or nil.
	Enum *EnumType
}

// EnumType is one `enum` declaration (RFC 0005): a closed set of record shapes. Like a
// RecordType it is built by the compile pass and shared by every Run of the program, so
// `match s { Shape -> … }` asks identity, not a name.
type EnumType struct {
	Name     string
	Variants []*RecordType
}

// newEnumType builds the runtime type for a declaration whose variants already carry
// their own types, and points each variant back at it.
func newEnumType(n *ast.EnumDecl) *EnumType {
	et := &EnumType{Name: n.Name}
	for _, v := range n.Variants {
		rt, ok := v.Type.(*RecordType)
		if !ok || rt == nil {
			rt = newRecordType(v)
			v.Type = rt
		}
		rt.Enum = et
		et.Variants = append(et.Variants, rt)
	}
	return et
}

// names is the variant names, in declaration order: what `Shape.variants` answers.
func (et *EnumType) names() []string {
	out := make([]string, len(et.Variants))
	for i, v := range et.Variants {
		out[i] = v.Name
	}
	return out
}

// describeFor is how a checked match names a value it did not expect: a variant of an
// enum by both names (`Color.Red`), so one of a different enum is not mistaken for a
// shape of this one, and anything else by its type.
func describeFor(v Value) string {
	if rt := v.recordType(); rt != nil && rt.Enum != nil {
		return rt.Enum.Name + "." + rt.Name
	}
	return v.TypeName()
}

// Has reports whether name is one of the record's fields. Field lists are short enough
// that a scan beats a map by every measure that matters here.
func (r *RecordType) Has(name string) bool {
	if r == nil {
		return false
	}
	for _, f := range r.Fields {
		if f == name {
			return true
		}
	}
	return false
}

// newRecordType builds the runtime type for a declaration. The compile pass parks it on
// the node (ast.RecordDecl.Type), the way it parks a compiled regex on a RegexLit.
func newRecordType(n *ast.RecordDecl) *RecordType {
	fields := make([]string, len(n.Fields))
	for i, f := range n.Fields {
		fields[i] = f.Name
	}
	return &RecordType{Name: n.Name, Fields: fields}
}

// recordTypeFor is the shape one declaration names. It is the *RecordType the compile
// pass parked on the node — which is every program Compile produced — and otherwise one
// built here and remembered for the rest of the Run.
//
// Remembering it is not optional, and the node is the wrong place to remember it. A
// declaration is evaluated at two points, the hoist and the statement itself (§8.2), and
// two identities for one declaration would make `match m { Money -> … }` stop firing on
// values the hoisted constructor built. Writing the answer back onto the node would fix
// that and break something worse: a *Program is immutable and shared by concurrent Runs
// (§13.3), so the Run is as far as a fallback may reach.
func (rs *runState) recordTypeFor(n *ast.RecordDecl) *RecordType {
	if r, ok := n.Type.(*RecordType); ok && r != nil {
		return r
	}
	if r, ok := rs.sh.fallbackRecords[n]; ok {
		return r
	}
	r := newRecordType(n)
	if rs.sh.fallbackRecords == nil {
		rs.sh.fallbackRecords = map[*ast.RecordDecl]*RecordType{}
	}
	rs.sh.fallbackRecords[n] = r
	return r
}

// build turns a bound frame into the record's dict. The parameters were bound by
// bindParams, so positions, `name = value` arguments and defaults have all already had
// their say and the fields come out in declaration order (D11).
func (r *RecordType) build(env *Env, params []ast.Param) Value {
	d := NewOrderedDictCap(len(params))
	for _, p := range params {
		v, _ := env.Lookup(p.Name)
		_ = d.Set(Str(p.Name), v)
	}
	d.rec = r
	return dictOf(d)
}

// recordType is the shape a dict was built with, or nil for an ordinary dict and for
// every other kind.
func (v Value) recordType() *RecordType {
	if v.k != KDict {
		return nil
	}
	if d := v.odict(); d != nil {
		return d.rec
	}
	return nil
}

// enumOf is the enum a value names, set only on the binding an `enum` declaration makes.
func (v Value) enumOf() *EnumType {
	if f := v.fn(); f != nil && v.k == KFunc {
		return f.Enum
	}
	return nil
}

// recordCtor is the shape a function constructs, or nil for every other function. It is
// what makes a bare `Money` a pattern rather than a value to compare against (§5.3).
func (v Value) recordCtor() *RecordType {
	if f := v.fn(); f != nil {
		return f.Record
	}
	return nil
}

// makeRecord evaluates a declaration: it binds the name to a constructor closed over the
// scope the declaration stands in, so a field default reads the same names the rest of
// that scope does.
func (e ev) makeRecord(n *ast.RecordDecl) Value {
	rt := e.rs.recordTypeFor(n)
	e.rs.declareRecord(rt.Name)
	arity := len(n.Fields)
	for _, f := range n.Fields {
		if f.Default != nil {
			arity = -1
			break
		}
	}
	return funcOf(&Func{
		Name:   n.Name,
		Params: n.Fields,
		Env:    e.env,
		Arity:  arity,
		Frame:  len(n.Fields),
		Record: rt,
		// A field's default is the declaring program's code: the constructor keeps its
		// tree, as a function does (Func.tree), so coverage counts it wherever it runs.
		tree: e.rs.tree,
	})
}

// enumTypeFor is the enum one declaration names, by the rule recordTypeFor follows: the
// type the compile pass parked on the node, or one built here and kept for the Run. Its
// variants are the very types their constructors build, so the two always agree.
func (rs *runState) enumTypeFor(n *ast.EnumDecl) *EnumType {
	if et, ok := n.Type.(*EnumType); ok && et != nil {
		return et
	}
	if et, ok := rs.sh.fallbackEnums[n]; ok {
		return et
	}
	et := &EnumType{Name: n.Name}
	for _, v := range n.Variants {
		rt := rs.recordTypeFor(v)
		rt.Enum = et
		et.Variants = append(et.Variants, rt)
	}
	if rs.sh.fallbackEnums == nil {
		rs.sh.fallbackEnums = map[*ast.EnumDecl]*EnumType{}
	}
	rs.sh.fallbackEnums[n] = et
	return et
}

// makeEnum evaluates the name half of an `enum` declaration: the value `Shape` holds.
// The variants are bound by the caller, as the records they are.
func (e ev) makeEnum(n *ast.EnumDecl) Value {
	et := e.rs.enumTypeFor(n)
	if e.rs.sh.enums == nil {
		e.rs.sh.enums = make(map[string]bool, 2)
	}
	e.rs.sh.enums[et.Name] = true
	return funcOf(&Func{Name: n.Name, Enum: et, Env: e.env, Arity: -1, tree: e.rs.tree})
}

// evalEnumDecl runs the declaration statement: every variant's constructor is bound in
// this scope, then the enum's name. Its value is the enum.
func (e ev) evalEnumDecl(n *ast.EnumDecl) (Value, error) {
	// Every name is guarded before any is bound, so a refused declaration leaves nothing
	// behind (RFC 0004).
	if n.Name != "" {
		if err := e.guardConst(n.Name, token.ASSIGN, n.NamePos); err != nil {
			return Nil(), err
		}
	}
	for _, v := range n.Variants {
		if err := e.guardConst(v.Name, token.ASSIGN, v.NamePos); err != nil {
			return Nil(), err
		}
	}
	for _, v := range n.Variants {
		e.env.Set(v.Name, e.makeRecord(v))
	}
	en := e.makeEnum(n)
	if n.Name != "" {
		e.env.Set(n.Name, en)
	}
	return en, nil
}

// enumCallError is the refusal of `Shape(…)`: an enum names a set of shapes, and the
// value to build is one of them.
func enumCallError(et *EnumType) error {
	return typeErrorf("%s is an enum, not a constructor: build one of its variants (%s)",
		et.Name, strings.Join(et.names(), ", "))
}

// declareRecord notes that this Run has a shape of that name, which is all `is` needs:
// it answers by name, exactly as `type` does (§7.8). Keeping the *type* here instead
// would be wrong as well as unnecessary — a second declaration of one name would replace
// the entry, and `x.is("A")` would start disagreeing with `type(x) == "A"` for values the
// first one built.
//
// The table lives on the half of the Run every task shares (a task runs on a copy of
// runState) and is created here rather than up front, so a program that declares no shape
// allocates nothing.
func (rs *runState) declareRecord(name string) {
	if rs.sh.records == nil {
		rs.sh.records = make(map[string]bool, 4)
	}
	rs.sh.records[name] = true
}

// evalRecordDecl runs the declaration statement. Its value is the constructor, exactly as
// a `fn` declaration's is.
func (e ev) evalRecordDecl(n *ast.RecordDecl) (Value, error) {
	// A refused declaration leaves nothing behind, so the guard runs before the
	// constructor registers the record's type (RFC 0004).
	if n.Name != "" {
		if err := e.guardConst(n.Name, token.ASSIGN, n.NamePos); err != nil {
			return Nil(), err
		}
	}
	v := e.makeRecord(n)
	if n.Name != "" {
		e.env.Set(n.Name, v)
	}
	return v, nil
}

// recordAddError is the one pair of dicts `+` refuses (§8.3). `+` on dicts is `merge`,
// and merge keeps the right-hand value of every key both sides carry — which between two
// dicts of one *shape* is every key, so `a + b` is `b`, silently and always. On a
// hand-written dict that is a legible answer to a legible question ("these two dicts,
// combined"); on two values of one shape it is never what the line meant, and the shapes
// are exactly the values a program adds: `price + vat`, `Money(…) + Money(…)`.
//
// So the rule is narrow and reads off the label alone: **both** sides labelled is an
// error, one side labelled is still the with-update the label exists for
// (`m + {amount: 2}`), and everything else is the merge it always was. A shape that has
// an addition of its own says so in the message, because that is the line the author was
// reaching for (§17).
func recordAddError(a, b Value) error {
	ra, rb := a.recordType(), b.recordType()
	if ra == nil || rb == nil {
		return nil
	}
	hint := "overwrite fields with 'merge'"
	if ra == decShape && rb == decShape {
		hint = "add two decimals with 'decimal.plus' (§12.15), and overwrite fields with 'merge'"
	}
	return typeErrorf("cannot add %s to %s: '+' merges dicts, so this is the right-hand value and not a sum; %s",
		rb.Name, ra.Name, hint)
}
