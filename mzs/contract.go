package mzs

import (
	"mzs/internal/ast"
	"mzs/internal/token"
)

// kindIs is the table `is(v, name)` reads (§12.1), and the one a parameter contract reads
// too (RFC 0010), so the function and the contract can never disagree. known is false for
// a name that is neither a kind nor a shape declared in this Run.
//
// The kind names of §7.2 answer first, so `record int(x)` does not change what
// `is(1, "int")` says. `number` and `task` are the exception: they became kind names
// after a program could already have claimed them for a record, so a record or enum of
// that name declared in the Run answers for them, and the kind meaning applies only
// where there is none.
func (rs *runState) kindIs(v Value, name string) (yes, known bool) {
	declared := func() bool { return rs.sh.records[name] || rs.sh.enums[name] }
	switch name {
	case "number", "task":
		if declared() {
			return shapeIs(v, name), true
		}
		if name == "number" {
			return v.IsNum(), true
		}
		return v.Kind() == KTask, true
	}
	if yes, known := isKindName(v, name); known {
		return yes, true
	}
	if declared() {
		return shapeIs(v, name), true
	}
	return false, false
}

// shapeIs answers by **name**, which is the question `type` answers, so the two never
// disagree (§7.8). An enum's name answers for every one of its variants (RFC 0005).
func shapeIs(v Value, name string) bool {
	rt := v.recordType()
	return rt != nil && (rt.Name == name || rt.Enum != nil && rt.Enum.Name == name)
}

// checkContract is the check a parameter's contract makes as the parameter is bound
// (RFC 0010). There is no coercion: a string where an int is expected is an error,
// never a conversion (§9.1).
func (rs *runState) checkContract(f *Func, p ast.Param, v Value) error {
	if p.Contract == "" {
		return nil
	}
	// The name is resolved before nil is let through, so `x: integer?` is the same
	// mistake on a call that passes nil as on one that passes 1.
	yes, known := rs.kindIs(v, p.Contract)
	if !known {
		return unknownContract(f, p)
	}
	if yes || p.Nilable && v.Kind() == KNil {
		return nil
	}
	want := p.Contract
	if p.Nilable {
		want += " or nil"
	}
	return argErrorf("%s: '%s' expects %s, got %s", fnName(f), p.Name, want, contractGot(v))
}

// contractKnown resolves a contract's name with no value to check, as an empty `*rest`
// binds: the name is resolved whatever arrives, none included.
func (rs *runState) contractKnown(f *Func, p ast.Param) error {
	if p.Contract == "" {
		return nil
	}
	if _, known := rs.kindIs(Nil(), p.Contract); !known {
		return unknownContract(f, p)
	}
	return nil
}

func unknownContract(f *Func, p ast.Param) error {
	return argErrorf("%s: '%s' expects %s, which is not a kind or a record or enum declared in this run",
		fnName(f), p.Name, quoteString(p.Contract))
}

// contractGot names what arrived: its kind, and for a scalar its value, cut to the
// length a diagnostic quotes. A collection is named only — printing one would put the
// whole of it into a one-line message.
func contractGot(v Value) string {
	switch v.Kind() {
	case KString:
		// Only the first runes can show: quote those, not the whole string, so refusing
		// a large string costs no more than refusing a short one. Each rune quotes to at
		// least one, and the opening quote comes first, so the cut is the same.
		s := v.Str()
		n := 0
		for i := range s {
			if n == ellipsisRunes {
				s = s[:i]
				break
			}
			n++
		}
		return v.TypeName() + " (" + ellipsis(Str(s).Inspect()) + ")"
	case KInt, KFloat, KBool:
		return v.TypeName() + " (" + ellipsis(v.Inspect()) + ")"
	}
	return v.TypeName()
}

// argFault is a binding failure that belongs to one argument of the call rather than to
// the call as a whole: the position is the argument's, in the caller's file. It never
// leaves bindParams' two callers, which unwrap it.
type argFault struct {
	err error
	pos token.Pos
}

func (a *argFault) Error() string { return a.err.Error() }

// unwrapArgFault returns the error to report and where: an argFault's own position, or
// the call's.
func unwrapArgFault(err error, call token.Pos) (error, token.Pos) {
	if af, ok := err.(*argFault); ok {
		return af.err, af.pos
	}
	return err, call
}

// argPos is where the value at index i of a call's positional list was written, read
// off the call node only when a contract fails, so a call that succeeds builds nothing.
// For a method call the receiver is index 0. A `*` splat expands into a number of
// values the source does not show, so an index at or past the first splat has no
// position of its own and is reported at the call (the zero Pos).
func argPos(site ast.Node, i int) token.Pos {
	var recv ast.Expr
	var args []ast.Expr
	switch n := site.(type) {
	case *ast.CallExpr:
		args = n.Args
	case *ast.MethodCall:
		recv, args = n.Recv, n.Args
	default:
		return token.Pos{}
	}
	if recv != nil {
		if i == 0 {
			return recv.Pos()
		}
		i--
	}
	for k, a := range args {
		if _, splat := a.(*ast.Splat); splat {
			return token.Pos{}
		}
		if k == i {
			return a.Pos()
		}
	}
	return token.Pos{}
}

// contractAt places a contract failure: at p when the argument has a position, and
// otherwise — a default, a spread, a library function's call — at the call.
func contractAt(err error, p token.Pos) error {
	if p.Line == 0 {
		return err
	}
	return &argFault{err: err, pos: p}
}
