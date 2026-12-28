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
	if p.Contract == "" || p.Nilable && v.Kind() == KNil {
		return nil
	}
	yes, known := rs.kindIs(v, p.Contract)
	if !known {
		return argErrorf("%s: '%s' expects %s, which is not a kind or a record or enum declared in this run",
			fnName(f), p.Name, quoteString(p.Contract))
	}
	if yes {
		return nil
	}
	want := p.Contract
	if p.Nilable {
		want += " or nil"
	}
	return argErrorf("%s: '%s' expects %s, got %s", fnName(f), p.Name, want, contractGot(v))
}

// contractGot names what arrived: its kind, and for a scalar its value, cut to the
// length a diagnostic quotes. A collection is named only — printing one would put the
// whole of it into a one-line message.
func contractGot(v Value) string {
	switch v.Kind() {
	case KString, KInt, KFloat, KBool:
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

// argPositions is where each argument of a call was written: the positional ones in
// order, then the named ones. A `**` spread makes the named half a function of the dict,
// so then only the positional half is kept; a value with no recorded position is
// reported at the call.
func argPositions(recv ast.Expr, args []ast.Expr, named []ast.NamedArg) []token.Pos {
	out := make([]token.Pos, 0, len(args)+len(named)+1)
	if recv != nil {
		out = append(out, recv.Pos())
	}
	for _, a := range args {
		out = append(out, a.Pos())
	}
	for _, a := range named {
		if a.Spread {
			return out
		}
		out = append(out, a.Value.Pos())
	}
	return out
}

// contractAt picks the position for parameter i's failure: the argument it came from,
// or no position (the call's) for a default or a missing value.
func contractAt(err error, at []token.Pos, i int) error {
	if i < 0 || i >= len(at) || at[i].Line == 0 {
		return err
	}
	return &argFault{err: err, pos: at[i]}
}
