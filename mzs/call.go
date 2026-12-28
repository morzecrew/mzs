package mzs

import (
	"mzs/internal/ast"
	"mzs/internal/token"
)

// Calls, closures and method dispatch. The control-flow rules of §8.10 are all decided
// here, in exactly three places:
//
//   - invoke absorbs `return` at a named-function boundary and `next` at any call;
//   - the loop constructs in eval.go absorb `break` and `next`;
//   - every call site turns a `break` that escaped a closure into the value of that
//     call, which is what makes `xs.each { break 1 }` evaluate to 1.
//
// Nothing uses a Go panic, so the step budget stays accurate (§8.10).

// definedName is the one builtin the evaluator handles structurally: its argument is a
// name to test for boundness, not an expression to evaluate (§12.1).
const definedName = "defined"

// namedArg is one evaluated `name = value` argument (§8.7). The name is the callee's
// parameter, so the value stays unplaced until bindParams knows what that list looks
// like.
type namedArg struct {
	Name string
	Val  Value
	// Key is the dict key a `**` spread took Name from (RFC 0001), and nil for a name
	// written at the call. It is kept so the key stays a root for the whole call: until
	// checkNamed has matched it to a parameter, it may be any string the script built.
	Key Value
	// Pos is where a written `name = value` put its value, so a broken contract is
	// reported there (RFC 0010); a value a `**` spread supplied has none.
	Pos token.Pos
}

// namedArgs is the named half of one call site's argument list. It is nil for every call
// the language makes on a script's behalf — a stdlib row invoking a closure, a host
// function calling back, a task's body — because only a call *expression* can spell a
// parameter name.
type namedArgs []namedArg

// reject is the answer for every callee that has no parameter names to bind: a host
// function, a builtin and a stdlib row all take their arguments by position (§8.7), so
// the name has nowhere to go and saying so beats binding it somewhere plausible.
func (na namedArgs) reject(name string) error {
	if len(na) == 0 {
		return nil
	}
	return argErrorf("%s takes its arguments by position, so '%s = …' has no parameter to bind",
		name, na[0].Name)
}

// init installs the evaluator behind the seam the stdlib calls through. Rebuilding an
// ev from the Ctx is sound because an ev is only ever those pointers, and a call always
// starts a fresh scope from the callee's captured Env.
func init() {
	evalCall = func(c *Ctx, fn Value, args []Value, closure Value) (Value, error) {
		e := ev{rs: c.rs, cx: c}
		// A trailing closure is an ordinary last argument (§4.2), so attaching one is
		// appending it — there is no separate block channel any more.
		if closure.Kind() == KFunc {
			all := make([]Value, 0, len(args)+1)
			args = append(append(all, args...), closure)
		}
		return e.invoke(fn, args, nil, c.pos)
	}
}

// makeFunc builds a closure over the current scope. The parser has already given a
// parameter-less `{ … }` its implicit `it` parameter (§8.9), so nothing is synthesised
// here.
func (e ev) makeFunc(name string, params []ast.Param, body *ast.BlockStmt, lambda, async bool) Value {
	arity := len(params)
	for _, p := range params {
		if p.Rest || p.Default != nil {
			arity = -1
			break
		}
	}
	frame := 0
	if body != nil {
		frame = body.FrameSize
	}
	return funcOf(&Func{
		Name:   name,
		Params: params,
		Body:   body,
		Env:    e.env,
		Arity:  arity,
		Lambda: lambda,
		Async:  async,
		Frame:  frame,
		file:   e.rs.file,
		tree:   e.rs.tree,
	})
}

// invoke calls a function value: a host function, or a script `fn`/closure. named is the
// `name = value` half of the call site's arguments and is nil everywhere but there.
func (e ev) invoke(fn Value, args []Value, named namedArgs, pos token.Pos) (Value, error) {
	if fn.Kind() != KFunc {
		return Nil(), e.at(typeErrorf("not a function: %s", fn.Kind()), pos)
	}
	f := fn.fn()
	if f == nil {
		return Nil(), e.at(typeErrorf("not a function: nil"), pos)
	}
	// The call site belongs to this call alone: cleared here, nothing the callee runs —
	// a default, the body, a call inside either — can mistake it for its own.
	site := e.site
	e.site = nil
	// The arguments are roots for the whole call (§14.2): a host function holds them in
	// Go only, and a script function's defaults run before its frame is the scope.
	m := e.rs.rootMark()
	defer e.rs.rootReset(m)
	e.rs.hold(fn)
	e.rs.pushVals(args)
	for _, a := range named {
		e.rs.hold(a.Key)
		e.rs.hold(a.Val)
	}
	if err := e.rs.step(1); err != nil {
		return Nil(), err
	}
	if err := e.rs.enter(f.Name, pos.Line, pos.Col, funcKey(f)); err != nil {
		return Nil(), e.at(err, pos)
	}
	defer e.rs.leave()

	if f.Host != nil {
		if err := named.reject(fnName(f)); err != nil {
			return Nil(), e.atCall(err, pos)
		}
		if f.Arity >= 0 && len(args) != f.Arity {
			return Nil(), e.atCall(argErrorf("%s expects %d argument(s), got %d",
				fnName(f), f.Arity, len(args)), pos)
		}
		restore := e.enterCall(f.Name, pos, args)
		v, err := e.rs.afterHost(f.Host(e.cx, args))
		restore()
		if e.rs.sh.failedFast {
			// Only the stop itself passes: a skip that comes back from a callback the host
			// function made is as late as any other answer.
			if s, ok := testSignalOf(err); !ok || s.skip {
				// A host call may give the lock up (Ctx.Blocking, a wait), and a case may
				// have failed under fail-fast in another task meanwhile. Whatever the call
				// answered, value or error, came after the stop: no `try` gets to handle
				// it and no case records it as a failure of its own (§12.18).
				return Nil(), &testSignal{}
			}
		}
		// A host function standing in for a closure may end an iteration with `next`;
		// there is no enclosing Go loop for the signal to reach, so absorb it here.
		if c, ok := ctrlOf(err); ok && c.kind == ctrlNext && c.label == "" {
			return c.val, nil
		}
		return v, e.atCall(err, pos)
	}

	if f.Async {
		// `async fn` differs from `fn` at exactly one point, and this is it: the call
		// starts the body on a task and hands back the handle (§8.14). Everything above
		// — the step, the frame, the depth check — is charged to the caller either way.
		return e.spawnTask(f, args, named, pos, site)
	}

	// The frame above was pushed with the caller's file; the body — its defaults
	// included — is the callee's code and runs with the callee's file current.
	prev, prevTree := e.rs.file, e.rs.tree
	if f.file != "" && f.file != prev || f.tree != nil && f.tree != prevTree {
		if f.file != "" {
			e.rs.file = f.file
		}
		if f.tree != nil {
			e.rs.tree = f.tree
		}
		defer func() { e.rs.file, e.rs.tree = prev, prevTree }()
	}
	if f.Enum != nil {
		e.rs.file = prev
		return Nil(), e.atCall(enumCallError(f.Enum), pos)
	}
	env, err := e.bindParams(f, args, named, site)
	if err != nil {
		// A default that failed is positioned already, in the callee's file. What is not
		// — an arity or a missing argument — is the call's own failure, and the call is
		// written in the caller's file; a contract an argument broke is that argument's
		// (RFC 0010).
		e.rs.file = prev
		err, p := unwrapArgFault(err, pos)
		return Nil(), e.atCall(err, p)
	}
	if f.Record != nil {
		// A record's constructor has no body: the fields it has just bound *are* the
		// dict it hands back (§7.8). Everything above this line — the arity check, the
		// `name = value` arguments, the defaults — is the ordinary call of §8.7, which is
		// the point of building it out of a parameter list.
		return f.Record.build(env, f.Params), nil
	}
	if f.Body == nil {
		return Nil(), nil
	}
	// The parameters and the body share one scope: the body's braces are the call's
	// own `{ … }`, not a second one nested inside it (§8.2).
	v, err := e.in(env).execStmts(f.Body.Stmts)
	if err == nil {
		return v, nil
	}
	c, ok := ctrlOf(err)
	if !ok {
		return Nil(), err
	}
	switch {
	case c.kind == ctrlReturn && !f.Lambda:
		// `return` unwinds to the nearest enclosing named function; inside a closure it
		// keeps travelling, so the lexically enclosing function is the one that returns.
		return c.val, nil
	case c.kind == ctrlNext && c.label == "":
		// `next` ends one invocation of a closure, and behaves as `return` in a `fn`.
		return c.val, nil
	}
	return Nil(), err
}

// call invokes fn and converts a `break` that escaped it into the value of this call,
// which is §8.10's rule that `break` ends the call a closure was passed to.
func (e ev) call(fn Value, args []Value, named namedArgs, pos token.Pos) (Value, error) {
	v, err := e.invoke(fn, args, named, pos)
	if bv, ok := isBreak(err); ok {
		return bv, nil
	}
	return v, err
}

// enterCall arms the shared Ctx for one stdlib invocation. A trailing closure argument
// is offered on the Ctx as well as in args, so a library function may reach for it
// either way without the evaluator caring which convention it uses.
func (e ev) enterCall(name string, pos token.Pos, args []Value) func() {
	closure := Nil()
	if n := len(args); n > 0 && args[n-1].Kind() == KFunc {
		closure = args[n-1]
	}
	return e.cx.setCall(name, pos, args, closure)
}

// bindParams builds the callee's frame. Positions come first, then the `name = value`
// arguments of §8.7, then the declared defaults; a parameter no rule reached is the
// arity error. A closure literal is exempt from that check because library functions
// decide how many values to pass it: extra arguments are dropped and missing ones become
// nil (§7.7).
func (e ev) bindParams(f *Func, args []Value, named namedArgs, site ast.Node) (*Env, error) {
	size := f.Frame
	if size < len(f.Params) {
		size = len(f.Params)
	}
	env := newEnv(f.Env, size)
	fe := e.in(env)
	if err := checkNamed(f, args, named); err != nil {
		return nil, err
	}
	// bind defines one parameter and checks its contract (RFC 0010) before the next
	// parameter's default can run, so `fn f(x: int, y = x + 1)` called with a string
	// fails on x, not inside y's default. The value came from positional argument pos
	// or named argument nam (-1 when not); the position is looked up only on failure.
	// With no call site — a module call, a call from a library function — every failure
	// is reported at the call, named or not (§8.7).
	bind := func(p ast.Param, v Value, pos, nam int) error {
		if err := e.rs.checkContract(f, p, v); err != nil {
			var at token.Pos
			switch {
			case site == nil:
			case pos >= 0:
				at = argPos(site, pos)
			case nam >= 0:
				at = named[nam].Pos
			}
			return contractAt(err, at)
		}
		env.Define(p.Name, v)
		return nil
	}
	for i, p := range f.Params {
		if p.Rest {
			rest := []Value{}
			if i < len(args) {
				rest = append(rest, args[i:]...)
			}
			if p.Contract != "" {
				// `*rest: int` holds every collected element to the contract, and an
				// empty rest still resolves the name, reported at the call.
				if len(rest) == 0 {
					if err := e.rs.contractKnown(f, p); err != nil {
						return nil, contractAt(err, token.Pos{})
					}
				}
				for k, v := range rest {
					if err := e.rs.checkContract(f, p, v); err != nil {
						return nil, contractAt(err, argPos(site, i+k))
					}
				}
			}
			env.Define(p.Name, arrayOf(rest))
			return env, nil
		}
		var err error
		switch j := named.index(p.Name); {
		case i < len(args):
			err = bind(p, args[i], i, -1)
		case j >= 0:
			err = bind(p, named[j].Val, -1, j)
		case p.Default != nil:
			// Defaults see the parameters bound before them — including one another and
			// any parameter a name filled, since binding runs in declaration order.
			dv, derr := fe.eval(p.Default)
			if derr != nil {
				return nil, derr
			}
			err = bind(p, dv, -1, -1)
		case f.LenientArity():
			err = bind(p, Nil(), -1, -1)
		default:
			return nil, missingArgError(f, args, named, p.Name)
		}
		if err != nil {
			return nil, err
		}
	}
	if len(args) > len(f.Params) && !f.LenientArity() {
		return nil, argErrorf("%s expects %d argument(s), got %d", fnName(f), len(f.Params), len(args))
	}
	return env, nil
}

// index finds the named argument for parameter name, or -1.
func (na namedArgs) index(name string) int {
	for i, a := range na {
		if a.Name == name {
			return i
		}
	}
	return -1
}

// checkNamed rejects the three named-argument mistakes the call site cannot see for
// itself, all of which need the callee's parameter list: a name that is not a parameter,
// a name for a parameter a position already filled, and a name for `*rest`, which
// collects positions and so has no single value to be given. The parser has already
// ruled out a repeated name and a positional argument after a named one (§5.6).
func checkNamed(f *Func, args []Value, named namedArgs) error {
	for _, a := range named {
		i := paramIndex(f.Params, a.Name)
		switch {
		case i < 0:
			return argErrorf("%s has no parameter named '%s'%s", fnName(f), a.Name,
				paramHint(f.Params))
		case f.Params[i].Rest:
			return argErrorf("%s collects '*%s' from the remaining positions, so it cannot be given by name",
				fnName(f), a.Name)
		case i < len(args):
			return argErrorf("%s got two values for parameter '%s': one by position and one by name",
				fnName(f), a.Name)
		}
	}
	return nil
}

// missingArgError names the parameter that was left without a value. Where the call used
// no names at all the count is the whole story and §8.7's original wording still says it
// best; once names are in play the counts stop lining up and the parameter's name is the
// only useful thing to print.
func missingArgError(f *Func, args []Value, named namedArgs, param string) error {
	if len(named) == 0 {
		return argErrorf("%s expects %d argument(s), got %d", fnName(f), len(f.Params), len(args))
	}
	return argErrorf("%s is missing a value for parameter '%s'%s", fnName(f), param, paramHint(f.Params))
}

// paramHint lists what the callee will answer to, which is the whole fix for a misspelled
// or misremembered parameter name.
func paramHint(params []ast.Param) string {
	if len(params) == 0 {
		return ""
	}
	out := "; it takes "
	for i, p := range params {
		switch {
		case i == 0:
		case i == len(params)-1:
			out += " and "
		default:
			out += ", "
		}
		if p.Rest {
			out += "'*" + p.Name + "'"
			continue
		}
		out += "'" + p.Name + "'"
	}
	return out
}

func paramIndex(params []ast.Param, name string) int {
	for i, p := range params {
		if p.Name == name {
			return i
		}
	}
	return -1
}

func fnName(f *Func) string {
	if f.Name == "" {
		return "function"
	}
	return f.Name
}

// ---------------------------------------------------------------------------
// Call expressions
// ---------------------------------------------------------------------------

// enumVariants is `Shape.variants`: a fresh array of the variant names each time, so no
// program can change what the declaration says, held to MaxCollection like any other.
func (e ev) enumVariants(et *EnumType) (Value, error) {
	if err := e.rs.allocCollection(len(et.Variants), len(et.Variants)); err != nil {
		return Nil(), err
	}
	names := et.names()
	out := make([]Value, len(names))
	for i, n := range names {
		out[i] = Str(n)
	}
	return Array(out...), nil
}

func (e ev) evalCallExpr(n *ast.CallExpr) (Value, error) {
	if id, ok := n.Fn.(*ast.Ident); ok {
		if id.Name == definedName {
			if _, shadowed := e.env.Lookup(id.Name); !shadowed {
				return e.evalDefined(n)
			}
		}
		args, named, err := e.evalArgs(n.Args, n.Named)
		if err != nil {
			return Nil(), err
		}
		if n.Variants && len(args) > 0 {
			if et := args[0].enumOf(); et != nil {
				if err := named.reject("variants"); err != nil {
					return Nil(), e.at(err, n.Lparen)
				}
				if len(args) > 1 {
					return Nil(), e.at(argErrorf("'variants' of %s takes no arguments, got %d", et.Name, len(args)-1), n.Lparen)
				}
				v, err := e.enumVariants(et)
				if err != nil {
					return Nil(), e.at(err, n.Lparen)
				}
				return v, nil
			}
		}
		// RefFunc is the compile pass saying this name is the function rather than a
		// binding of the same name — the UFCS rewrite of `x.f(y)` reaches here that way
		// even when `f` also names a module (§12.8).
		ec := e
		ec.site = n
		v, ok, err := ec.callNamed(id.Name, args, named, id.Start, id.Ref == ast.RefFunc)
		if !ok {
			if gap := capabilityGap(e.rs.in, id.Name); gap != "" {
				return Nil(), e.at(nameErrorf("undefined function '%s': %s", id.Name, gap), id.Start)
			}
			return Nil(), e.at(undefinedFunctionError(id.Name, e.scriptFuncNames()), id.Start)
		}
		return v, err
	}
	// The callee is the receiver position of a trailer, so a `?.` under it skips this
	// call whole — arguments included (§8.7).
	fn, err := e.evalChain(n.Fn)
	if err != nil {
		return Nil(), err
	}
	args, named, err := e.evalArgs(n.Args, n.Named)
	if err != nil {
		return Nil(), err
	}
	e.site = n
	return e.call(fn, args, named, n.Stop)
}

// callFunction resolves a bare name to something callable and invokes it: a binding in
// scope, a host function, a builtin, and finally the method table of the first
// argument's kind. It is both the `f(…)` path and the UFCS fallback of §4.3 step 2, so
// the two can never disagree. ok is false when no such function exists, which is the
// caller's cue to produce its own diagnostic.
func (e ev) callFunction(name string, args []Value, pos token.Pos) (Value, bool, error) {
	return e.callNamed(name, args, nil, pos, false)
}

// callNamed is callFunction with one extra decision exposed: overName steps over a
// binding of that name that is not a function. It is the UFCS half of the lookup — the
// `f` of `x.f(y)` is a stdlib row, not the module dict `include json` bound under the
// same spelling, so `nil.json` still encodes (§4.3 step 2). A direct `f(…)` passes
// false, because there the binding *is* what was called and `not a function` is the
// answer.
func (e ev) callNamed(name string, args []Value, named namedArgs, pos token.Pos, overName bool) (Value, bool, error) {
	if fv, ok := e.env.Lookup(name); ok {
		switch {
		case fv.Kind() == KFunc:
			v, err := e.call(fv, args, named, pos)
			return v, true, err
		case !overName:
			return Nil(), true, e.at(typeErrorf("not a function: %s", fv.Kind()), pos)
		}
	}
	if !e.rs.in.isRemoved(name) {
		if fv, ok := e.rs.in.hostFunc(name); ok {
			v, err := e.call(fv, args, named, pos)
			return v, true, err
		}
		// A seq answers its own rows in both spellings, and it is the one kind that has
		// to: the builtins of §12.1 read a value that is already there — `len` counts
		// what a Value holds, `sum` takes its elements — and a lazy sequence holds
		// nothing until it is pulled. Letting `len(s)` fall through to the builtin would
		// answer 0 while `s.len` counted, and UFCS promises the two are one operation
		// (§12). So the row comes first, for this kind alone (§12.14).
		if len(args) > 0 && args[0].Kind() == KSeq {
			if m, ok := LookupMethod(KSeq, name); ok && m.Available(e.rs.opts) {
				if err := named.reject(name); err != nil {
					return Nil(), true, e.at(err, pos)
				}
				v, err := e.invokeMethod(m, name, args[0], args[1:], pos)
				return v, true, err
			}
		}
		if b, ok := LookupBuiltin(name); ok && b.Available(e.rs.opts) {
			if err := named.reject(b.Name); err != nil {
				return Nil(), true, e.at(err, pos)
			}
			v, err := e.invokeBuiltin(b, args, pos)
			return v, true, err
		}
	}
	// UFCS has one namespace, not a function namespace plus a method namespace (§12):
	// `filter(xs, f)` and `xs.filter(f)` are the same operation, so a prefix call whose
	// name is only a method of the first argument's kind resolves here. dispatch calls
	// back into callFunction, but only after this same lookup has already failed, so the
	// two cannot recur.
	if len(args) > 0 && !e.rs.in.isRemoved(name) {
		if m, ok := LookupMethod(args[0].Kind(), name); ok && m.Available(e.rs.opts) {
			if err := named.reject(name); err != nil {
				return Nil(), true, e.at(err, pos)
			}
			v, err := e.invokeMethod(m, name, args[0], args[1:], pos)
			return v, true, err
		}
	}
	return Nil(), false, nil
}

// scriptFuncNames feeds the §17 "did you mean" suggestion with the functions this
// program actually declared, not just the builtins.
func (e ev) scriptFuncNames() []string {
	var out []string
	for s := e.env; s != nil; s = s.Parent() {
		for i, name := range s.names {
			if s.slots[i].Kind() == KFunc {
				out = append(out, name)
			}
		}
	}
	return out
}

func (e ev) invokeBuiltin(b Builtin, args []Value, pos token.Pos) (Value, error) {
	if err := b.CheckArity(len(args)); err != nil {
		return Nil(), e.at(err, pos)
	}
	m := e.rs.rootMark()
	e.rs.pushVals(args)
	if err := e.rs.step(1); err != nil {
		e.rs.rootReset(m)
		return Nil(), err
	}
	if err := e.rs.enter(b.Name, pos.Line, pos.Col, profKey{name: b.Name}); err != nil {
		e.rs.rootReset(m)
		return Nil(), e.at(err, pos)
	}
	restore := e.enterCall(b.Name, pos, args)
	v, err := e.rs.afterHost(b.Fn(e.cx, args))
	restore()
	e.rs.leave()
	e.rs.rootReset(m)
	if bv, ok := isBreak(err); ok {
		return bv, nil
	}
	return v, e.at(err, pos)
}

// evalDefined is the one structural builtin (§12.1): its argument is a name to test,
// not an expression to evaluate, which is why an unbound `$price` is legal here and
// nowhere else.
func (e ev) evalDefined(n *ast.CallExpr) (Value, error) {
	if len(n.Named) > 0 || hasSplat(n.Args) {
		if len(n.Named) == 0 || n.Named[0].Spread {
			return Nil(), e.at(argErrorf("%s takes a name to test, not a spread", definedName), n.Stop)
		}
		// `defined` takes a name to test for boundness, so `defined(x = 1)` reads as an
		// argument named after the very thing being asked about. Say which one it is
		// rather than counting to zero at it.
		return Nil(), e.at(argErrorf("%s takes a name to test, not a named argument: write %s(%s)",
			definedName, definedName, n.Named[0].Name), n.Stop)
	}
	if len(n.Args) != 1 {
		return Nil(), e.at(argErrorf("%s expects 1 argument, got %d", definedName, len(n.Args)), n.Stop)
	}
	switch a := n.Args[0].(type) {
	case *ast.GlobalVar:
		_, ok := e.rs.globals[a.Name]
		return Bool(ok), nil
	case *ast.Ident:
		if _, ok := e.env.Lookup(a.Name); ok {
			return Bool(true), nil
		}
		if e.rs.in.isRemoved(a.Name) {
			return Bool(false), nil
		}
		if _, ok := e.rs.in.hostFunc(a.Name); ok {
			return Bool(true), nil
		}
		if b, ok := LookupBuiltin(a.Name); ok && b.Available(e.rs.opts) {
			return Bool(true), nil
		}
		_, ok := e.lookupModule(a.Name)
		return Bool(ok), nil
	}
	v, err := e.eval(n.Args[0])
	return Bool(err == nil && !v.IsNil()), nil
}

// evalArgs evaluates arguments strictly left to right (§8.7) and folds keyword
// arguments into the one trailing dict argument. A trailing closure is not special: it
// is already an element of Args.
func (e ev) evalArgs(exprs []ast.Expr, named []ast.NamedArg) ([]Value, namedArgs, error) {
	if len(exprs) == 0 && len(named) == 0 {
		return nil, nil, nil
	}
	if hasSplat(exprs) || hasSpread(named) {
		return e.evalSpreadArgs(exprs, named)
	}
	// The arguments already evaluated are roots while the rest are (§14.2): the slice
	// is filled in place, so the one root sees each value as it lands.
	args := make([]Value, len(exprs))
	m := e.rs.rootMark()
	defer e.rs.rootReset(m)
	e.rs.pushVals(args)
	for i, a := range exprs {
		v, err := e.eval(a)
		if err != nil {
			return nil, nil, err
		}
		args[i] = v
	}
	if len(named) == 0 {
		return args, nil, nil
	}
	// Positions before names is the source order, since the parser refuses a positional
	// argument after a named one (§5.6). The one exception is a trailing closure, which
	// §4.2 appends to the positional list and so is *constructed* before the named values
	// are evaluated; a closure literal only captures the scope it stands in, so no
	// evaluation of the script's can observe the difference (§8.7).
	out := make(namedArgs, 0, len(named))
	for _, a := range named {
		v, err := e.eval(a.Value)
		if err != nil {
			return nil, nil, err
		}
		e.rs.hold(v)
		out = append(out, namedArg{Name: a.Name, Val: v, Pos: a.Value.Pos()})
	}
	return args, out, nil
}

func hasSpread(named []ast.NamedArg) bool {
	for _, a := range named {
		if a.Spread {
			return true
		}
	}
	return false
}

// evalSpreadArgs is evalArgs for a call that splats (RFC 0001): `f(1, *xs)` passes xs's
// elements as positions and `f(**opts)` passes opts's entries as names. Evaluation is
// still strictly left to right, positions before names, and the arity is checked on the
// expanded list by the callee exactly as for any other call.
//
// A parameter given a value twice is an error, never last-wins: by two spreads, or by a
// spread and a written `name = …`. The parser can only see the written names, so this
// is where the rule is kept for the others.
func (e ev) evalSpreadArgs(exprs []ast.Expr, named []ast.NamedArg) ([]Value, namedArgs, error) {
	m := e.rs.rootMark()
	defer e.rs.rootReset(m)
	// Laid out as each argument is reached, so a splat is a snapshot of its operand at
	// that moment, and the list is a root throughout. Every position counts toward the
	// limit, written or spread: it is on the list the callee receives.
	args := make([]Value, 0, len(exprs))
	e.rs.holdGrowing(&args)
	for _, a := range exprs {
		s, isSplat := a.(*ast.Splat)
		if !isSplat {
			v, err := e.eval(a)
			if err != nil {
				return nil, nil, err
			}
			if err := e.rs.checkCollection(len(args) + 1); err != nil {
				return nil, nil, err
			}
			args = append(args, v)
			continue
		}
		v, err := e.eval(s.X)
		if err != nil {
			return nil, nil, err
		}
		if args, err = e.appendSplat(args, v, s.Star); err != nil {
			return nil, nil, err
		}
	}
	if len(named) == 0 {
		return args, nil, nil
	}
	out := make(namedArgs, 0, len(named))
	// A set rather than a scan of out, so a spread of a large dict stays linear in its
	// size — the arity error it is heading for is reached in time proportional to the
	// dict, not to its square.
	seen := make(map[string]struct{}, len(named))
	add := func(name string, key, v Value, pos, at token.Pos) error {
		if _, dup := seen[name]; dup {
			return e.at(argErrorf("argument '%s' is given twice, once through '**'; a spread never overrides", name), pos)
		}
		// A name written after a spread is one more entry in the list the callee gets.
		if err := e.rs.checkCollection(len(out) + 1); err != nil {
			return err
		}
		seen[name] = struct{}{}
		out = append(out, namedArg{Name: name, Val: v, Key: key, Pos: at})
		return nil
	}
	for _, a := range named {
		v, err := e.eval(a.Value)
		if err != nil {
			return nil, nil, err
		}
		e.rs.hold(v)
		if !a.Spread {
			if err := add(a.Name, Nil(), v, a.NamePos, a.Value.Pos()); err != nil {
				return nil, nil, err
			}
			continue
		}
		src := v.odict()
		if v.Kind() != KDict || src == nil {
			return nil, nil, e.at(typeErrorf("cannot splat %s as named arguments; '**' takes a dict", v.Kind()), a.NamePos)
		}
		// One step per entry, as `merge` charges, and the list it builds is bounded and
		// paid for like any other.
		if err := e.rs.step(int64(src.Len())); err != nil {
			return nil, nil, err
		}
		if err := e.rs.allocCollection(len(out)+src.Len(), src.Len()); err != nil {
			return nil, nil, err
		}
		var bad error
		src.Each(func(k, val Value) bool {
			if k.Kind() != KString {
				bad = e.at(typeErrorf("'**' passes a dict's keys as parameter names, and %s is not a string", k.Inspect()), a.NamePos)
				return false
			}
			// The key and the value are reachable through the dict only until a later
			// argument replaces or deletes the entry; held, they stay roots for as long
			// as the list is being built (§14.2), and invoke holds both again for the
			// whole call, through checkNamed and any default it runs.
			e.rs.hold(k)
			e.rs.hold(val)
			bad = add(k.Str(), k, val, a.NamePos, token.Pos{})
			return bad == nil
		})
		if bad != nil {
			return nil, nil, bad
		}
	}
	return args, out, nil
}

// ---------------------------------------------------------------------------
// Method calls (§4.3, §8.7)
// ---------------------------------------------------------------------------

func (e ev) evalMethodCall(n *ast.MethodCall) (Value, error) {
	if n.Recv == nil {
		return Nil(), e.at(newError(ErrKindInternal, "mzs: method call without a receiver"), n.NamePos)
	}
	recv, err := e.evalChain(n.Recv)
	if err != nil {
		return Nil(), err
	}
	// `?.` short-circuits on a nil receiver *before* the arguments are evaluated, and
	// the whole postfix chain above it goes with it (§8.7) — errNilChain is how the
	// trailers stacked on this one learn to skip themselves.
	if n.Safe && recv.IsNil() {
		return Nil(), errNilChain
	}
	m := e.rs.rootMark()
	defer e.rs.rootReset(m)
	e.rs.hold(recv)
	args, named, err := e.evalArgs(n.Args, n.Named)
	if err != nil {
		return Nil(), err
	}
	e.rs.pushVals(args)
	for _, a := range named {
		e.rs.hold(a.Val)
	}
	// A module is reached with `.` like anything else (§12.8), and the compile pass has
	// already decided that this receiver names one. An ordinary dict never dispatches
	// `.` to its own keys (§8.7), which is what keeps UFCS unambiguous.
	if id, ok := n.Recv.(*ast.Ident); ok && id.Ref == ast.RefModule {
		v, err := e.moduleCall(recv, id.Name, n.Name, args, named, n.NamePos)
		return v, e.at(err, n.NamePos)
	}
	if v, ok, err := e.shadowingFunc(n, recv, args, named); ok {
		return v, e.at(err, n.NamePos)
	}
	v, err := e.dispatch(recv, n.Name, args, named, n.NamePos)
	return v, e.at(err, n.NamePos)
}

// shadowingFunc is the first step of §8.7 for an ordinary receiver: a function the
// program can see under the method's name, or one the host registered, answers `x.f(y)`
// before the stdlib table does, exactly as it answers `f(x, y)`. Without it a new stdlib
// row would take `xs.mean` away from a program's own `fn mean` (and from a host's
// `Register("mean", …)`), which is the collision §21.2 promises cannot happen. A
// record's own field still comes first (§7.8): that is what the shape is for, and
// dispatch handles it.
func (e ev) shadowingFunc(n *ast.MethodCall, recv Value, args []Value, named namedArgs) (Value, bool, error) {
	if rt := recv.recordType(); rt.Has(n.Name) {
		return Nil(), false, nil
	}
	// An enum answers `.variants` itself, ahead of any function of that name, as a record
	// answers its fields (RFC 0005).
	if n.Name == "variants" && recv.enumOf() != nil {
		return Nil(), false, nil
	}
	fv, ok := Nil(), false
	if n.Local {
		// A binding that does not hold a function is not a candidate: `count = 0` must
		// leave `xs.count { … }` to the stdlib, as it always has.
		if v, found := e.env.Lookup(n.Name); found && v.Kind() == KFunc {
			fv, ok = v, true
		}
	}
	if !ok && !e.rs.in.isRemoved(n.Name) {
		fv, ok = e.rs.in.hostFunc(n.Name)
	}
	if !ok {
		return Nil(), false, nil
	}
	ufcs := make([]Value, 0, len(args)+1)
	ufcs = append(append(ufcs, recv), args...)
	e.site = n
	v, err := e.call(fv, ufcs, named, n.NamePos)
	return v, true, err
}

// moduleCall resolves `math.sqrt(4)`: the module's own members first, then the Dict rows
// a module answers like any other value (`json.len`). It deliberately stops short of
// UFCS step 2 — rewriting `math.max(1, 2)` to `max(math, 1, 2)` can never be what was
// meant, and the error it produces names the wrong thing entirely.
func (e ev) moduleCall(mod Value, modName, name string, args []Value, named namedArgs, pos token.Pos) (Value, error) {
	if v, ok, err := e.moduleMember(mod, name, args, named, pos); ok {
		return v, err
	}
	if m, ok := LookupMethod(mod.Kind(), name); ok && m.Available(e.rs.opts) {
		if err := named.reject(modName + "." + name); err != nil {
			return Nil(), err
		}
		return e.invokeMethod(m, name, mod, args, pos)
	}
	if msg := closedMemberMessage(modName, name, e.rs.opts); msg != "" && isBuiltinModuleDict(modName, mod) {
		return Nil(), nameErrorf("%s", msg)
	}
	return Nil(), undefinedMemberError(modName, name, mod.Keys())
}

// dispatch is the rest of §8.7's lookup order, after shadowingFunc: the record's field,
// the receiver kind's stdlib table (falling back to the universal table), then any other
// function of that name taking the receiver as its first argument, then `undefined
// method` with a suggestion. The `in` operator calls it directly for `has`, so a
// program's own `fn has` does not change what an operator means.
func (e ev) dispatch(recv Value, name string, args []Value, named namedArgs, pos token.Pos) (Value, error) {
	// A record's own fields come first (§7.8). The label exists so that `m.amount` reads
	// the field, and a field sharing a name with a stdlib row would otherwise be the one
	// thing the shape could not say. Nothing is lost: UFCS gives every row a prefix
	// spelling, so `len(m)` still counts the entries of a record whose field is `len`
	// (D18), and the compile pass warns where the two names collide (§17).
	if rt := recv.recordType(); rt.Has(name) {
		if err := named.reject(name); err != nil {
			return Nil(), err
		}
		if len(args) > 0 {
			return Nil(), argErrorf("'%s' is a field of %s, so it takes no arguments, got %d",
				name, rt.Name, len(args))
		}
		return recv.Get(Str(name)), nil
	}
	// `Shape.variants` is the one question an enum answers by name (RFC 0005). A fresh
	// array each time, so no program can change what the declaration says.
	if et := recv.enumOf(); et != nil && name == "variants" {
		if err := named.reject(name); err != nil {
			return Nil(), err
		}
		if len(args) > 0 {
			return Nil(), argErrorf("'variants' of %s takes no arguments, got %d", et.Name, len(args))
		}
		return e.enumVariants(et)
	}
	// Unregister narrows the surface a script can reach, and UFCS gives every row two
	// spellings, so a removed name has to disappear from both of them.
	if !e.rs.in.isRemoved(name) {
		if m, ok := LookupMethod(recv.Kind(), name); ok && m.Available(e.rs.opts) {
			if err := named.reject(name); err != nil {
				return Nil(), err
			}
			return e.invokeMethod(m, name, recv, args, pos)
		}
	}
	// UFCS: `x.f(y)` is `f(x, y)` (D18). The compile pass rewrites what it can prove
	// statically; this covers the rest, where the name is a method of some other kind.
	// A binding that is not a function is not a candidate here — `include json` must not
	// take `nil.json` down with it.
	ufcs := make([]Value, 0, len(args)+1)
	ufcs = append(append(ufcs, recv), args...)
	if v, ok, err := e.callNamed(name, ufcs, named, pos, true); ok {
		return v, err
	}
	if gap := capabilityGap(e.rs.in, name, recv.Kind(), KAny); gap != "" {
		return Nil(), nameErrorf("undefined method '%s' for %s: %s", name, recv.Kind(), gap)
	}
	if rt := recv.recordType(); rt != nil {
		return Nil(), undefinedRecordMethodError(rt, name)
	}
	return Nil(), undefinedMethodError(recv.Kind(), name)
}

// invokeMethod runs one stdlib row against a receiver. It is shared by the two spellings
// of the same call — `xs.filter(f)` through dispatch and `filter(xs, f)` through
// callFunction — so neither can drift from the other in arity checking, step accounting
// or the `break` rule of §8.10.
func (e ev) invokeMethod(m Method, name string, recv Value, args []Value, pos token.Pos) (Value, error) {
	if err := m.CheckArity(len(args)); err != nil {
		return Nil(), err
	}
	mark := e.rs.rootMark()
	e.rs.hold(recv)
	e.rs.pushVals(args)
	if err := e.rs.step(1); err != nil {
		e.rs.rootReset(mark)
		return Nil(), err
	}
	if err := e.rs.enter(name, pos.Line, pos.Col, profKey{name: "." + name}); err != nil {
		e.rs.rootReset(mark)
		return Nil(), err
	}
	restore := e.enterCall(name, pos, args)
	v, err := e.rs.afterHost(m.Fn(e.cx, recv, args))
	restore()
	e.rs.leave()
	e.rs.rootReset(mark)
	if bv, ok := isBreak(err); ok {
		return bv, nil
	}
	return v, err
}

// moduleMember reads `json.parse` and `math.pi` off a module value. A member that is a
// function is called; any other member is the value itself, so a module constant needs
// no parentheses.
func (e ev) moduleMember(mod Value, name string, args []Value, named namedArgs, pos token.Pos) (Value, bool, error) {
	if mod.Kind() != KDict {
		return Nil(), false, nil
	}
	member, ok := mod.odict().Get(Str(name))
	if !ok {
		return Nil(), false, nil
	}
	if member.enumOf() != nil && len(args) == 0 {
		// An enum cannot be called (RFC 0005), so `shapes.Shape` can only mean the
		// member itself: what `.variants` and a `match` arm read.
		if err := named.reject(name); err != nil {
			return Nil(), true, err
		}
		return member, true, nil
	}
	if member.Kind() == KFunc {
		// A module's exported `fn` is an ordinary script function, so `m.f(c = 5)` binds
		// by name exactly as `f(c = 5)` does inside the module (§12.8).
		v, err := e.call(member, args, named, pos)
		return v, true, err
	}
	if err := named.reject(name); err != nil {
		return Nil(), true, err
	}
	if len(args) == 0 {
		return member, true, nil
	}
	return Nil(), true, typeErrorf("not a function: %s", member.Kind())
}
