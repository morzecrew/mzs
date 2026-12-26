package mzs

import (
	"context"
	"strings"
	"testing"
)

// TestConstBinds pins what RFC 0004's `const` binds and leaves alone: the names, in the
// current scope, with the value's own mutability untouched.
func TestConstBinds(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"a name", "const rate = 0.2; rate * 10", "2.0"},
		{"a list of names", "const a, b = [1, 2]; a + b", "3"},
		{"a rest element", "const h, *t = [1, 2, 3]; t", "[2,3]"},
		{"a dict pattern", "const {p, q} = {p: 1, q: 2}; p + q", "3"},
		{"a dict pattern's rest", "const {p, **r} = {p: 1, q: 2}; r", `{"q":2}`},
		{"the binding, not the value", "const xs = []; xs.push(1); xs", "[1]"},
		{"an inner := shadows", "const x = 1; y = if true { x := 2; x }; [x, y]", "[1,2]"},
		{"a parameter shadows", "const x = 1; fn f(x) { x = 5; x }; [f(0), x]", "[5,1]"},
		{"an include rebinds a parameter", "const json = 1; fn f(json) { include json; type(json) }; [f(0), json]", `["dict",1]`},
		{"an outward include before a const of its name", "json = 0; x = if true { include json; const json = 1; json }; [x, type(json)]", `[1,"dict"]`},
		{"an outward include in a const's initializer", "json = 0; if true { const json = (include json); type(json) }", "dict"},
		{"an include rebinds a := local", "const json = 1; fn f() { json := 0; include json; type(json) }; [f(), json]", `["dict",1]`},
		{"a block that ran first made its own", "if true { z = 1 }; const z = 2; z", "2"},
		{"a variable called const", "const = 3; const + 1", "4"},
		{"an index of a variable called const", "const = [0]; const [0] = 7; const", "[7]"},
		{"its value is the statement's", "const n = 4", "4"},
		{"a function's own := comes first", "fn outer() { fn inner() { r = 2 }; r := 5; inner(); r }; const r = 1; [outer(), r]", "[2,1]"},
		{"a function's parameter comes first", "fn outer(r) { fn inner() { r = 2 }; inner(); r }; const r = 1; [outer(0), r]", "[2,1]"},
		{"a block before the const made its own", "if true { w = 1; w += 1 }; const w = 5; w", "5"},
		{"a function's later := comes first, const before it", "const r = 1; fn outer() { fn inner() { r = 2 }; r := 5; inner(); r }; [outer(), r]", "[2,1]"},
		{"a write to a function's own local", "const r = 1; fn f() { r := 2; r = 3; r += 1; r }; [f(), r]", "[4,1]"},
		{"a write to a local in between", "const r = 1; fn f() { r := 0; g = { r = 7 }; g(); r }; [f(), r]", "[7,1]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := evStr(t, evInterp(), tt.src); got != tt.want {
				t.Errorf("%s = %s, want %s", tt.src, got, tt.want)
			}
		})
	}
}

// TestConstRefusesWrites pins the compile check: every write that would reach a const is
// refused, before or after its line, including from a function body that runs later.
func TestConstRefusesWrites(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"=", "const x = 1; x = 2", "cannot assign to const 'x' (declared at 1:7); use ':=' for a new local"},
		{"a compound operator", "const x = 1; x += 2", "cannot assign to const 'x'"},
		{"||=", "const x = nil; x ||= 2", "cannot assign to const 'x'"},
		{":= in the same scope", "const x = 1; x := 2", "cannot assign to const 'x'"},
		{"a destructuring", "const a, b = [1, 2]; a, b = [3, 4]", "cannot assign to const 'a'"},
		{"a dict pattern", "const p = 1; {p} = {p: 2}", "cannot assign to const 'p'"},
		{"a block's =", "const x = 1; if true { x = 2 }", "cannot assign to const 'x'"},
		{"a later function", "const rate = 1; fn set() { rate = 2 }", "cannot assign to const 'rate' (declared at 1:7)"},
		{"an earlier function", "fn set() { rate = 2 }; const rate = 1; set()", "cannot assign to const 'rate' (declared at 1:30)"},
		{"an earlier function's block", "fn g() { if true { y = 1 } }; const y = 2", "cannot assign to const 'y'"},
		{"an earlier closure", "f = { k = 2 }; const k = 1", "cannot assign to const 'k'"},
		{"an earlier nested fn", "fn g() { fn h() { 1 } }; const h = 2", "cannot assign to const 'h'"},
		{"a write after an earlier nested fn", "fn g() { fn h() { 1 }; h = 3 }; const h = 2", "1:24: syntax: cannot assign to const 'h' (declared at 1:39)"},
		{"a later fn declaration", "const f = 1; if true { fn f() { 2 } }", "cannot assign to const 'f'"},
		{"a later record", "const R = 1; if true { record R(a) }", "cannot assign to const 'R'"},
		{"an include", "const json = 1; include json", "cannot assign to const 'json'"},
		{"an earlier function's include", "fn g() { include json }; const json = 1", "cannot assign to const 'json' (declared at 1:32)"},
		{"a second const", "const x = 1; const x = 2", "'x' is already bound in this scope"},
		{"a parameter default", "fn f(a = (x = 2)) { a }; const x = 1", "cannot assign to const 'x' (declared at 1:32)"},
		{"a field default", "record P(a = (x = 2)); const x = 1", "cannot assign to const 'x'"},
		{"a const that shadows what the body wrote", "r = 0; fn outer() { fn inner() { r = 2 }; const r = 1; inner() }", "cannot assign to const 'r' (declared at 1:49)"},
		{"a const that shadows what a body's include rebinds", "json = 0; fn outer() { fn inner() { include json }; const json = 1; inner() }", "cannot assign to const 'json' (declared at 1:59)"},
		{"a const that shadows what a body's include rebinds twice", "json = 0; fn outer() { fn inner() { include json; include json }; const json = 1; inner() }", "cannot assign to const 'json' (declared at 1:73)"},
		{"a const that shadows what a body's record rebinds", "R = 0; fn outer() { fn inner() { record R(a) }; const R = 1; inner() }", "cannot assign to const 'R'"},
		{"a const that shadows what a body's fn rebinds", "g = 0; fn outer() { fn inner() { fn g() { 1 } }; const g = 1; inner() }", "cannot assign to const 'g'"},
		{"a const that shadows what a body's destructuring writes", "a = 0; fn outer() { fn inner() { a, b = [1, 2] }; const a = 1; inner() }", "cannot assign to const 'a'"},
		{"its own initializer binds it", "const x = (x = 1)", "'x' is bound more than once by this const"},
		{"a repeated target", "const y, y = [1, 2]", "'y' is bound more than once by this const"},
		{"a nested const's target", "const z = (const z = 1)", "cannot assign to const 'z'"},
		{"a name already bound", "x = 1; const x = 2", "'x' is already bound in this scope; a const must be the first binding of its name here"},
		{"a hoisted fn", "fn f() { 1 }; const f = 2", "'f' is already bound in this scope"},
		{":= is not the spelling", "const x := 1", "a const is bound with '=', not ':='"},
		{"a host global", "const $x = 1", "a const binds names only"},
		{"an index in a list", "xs = [0]; const a, xs[0] = [1, 2]", "a const binds names only"},
		{"a nested array pattern", "const a, [b] = [1, [2]]", "a const does not take an array pattern"},
		{"an array pattern in a dict pattern", "const {p: [a]} = {p: [1]}", "a const does not take an array pattern"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Compile, not Eval: the refusal must come from the compiler, not fall
			// through to the run-time guard.
			_, err := evInterp().Compile("eval", tt.src)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s: Compile = %v, want it to say %q", tt.src, err, tt.want)
			}
		})
	}
}

// TestConstExport pins `export const`: every name the const binds is exported, and
// running the file directly binds them as an ordinary const does.
func TestConstExport(t *testing.T) {
	if got := evStr(t, evInterp(), "export const rate = 0.2; export const a, b = [1, 2]; [rate, a, b]"); got != "[0.2,1,2]" {
		t.Errorf("got %s", got)
	}
	e := evErr(t, evInterp(), "export const rate = 0.2; rate = 1", nil)
	if !strings.Contains(e.Error(), "cannot assign to const 'rate'") {
		t.Errorf("got %v", e)
	}
}

// TestEnvConstGuard pins the run-time half: the binding carries the flag, so a write the
// compile pass could not see is still refused.
func TestEnvConstGuard(t *testing.T) {
	outer := newEnv(nil, 1)
	outer.Define("rate", Nil())
	outer.MarkConst("rate")
	inner := newEnv(outer, 1)
	if !inner.IsConst("rate") {
		t.Fatal("IsConst through a child scope = false, want true")
	}
	inner.Define("rate", Nil())
	if inner.IsConst("rate") {
		t.Fatal("IsConst past a shadowing := = true, want false")
	}
	if outer.IsConst("other") {
		t.Fatal("IsConst of an unbound name = true, want false")
	}
	// The flag belongs to the binding, not the name: a later binding of the name in the
	// same scope, which a host may make, is not a const.
	outer.Define("rate", Nil())
	if outer.IsConst("rate") || outer.constHere("rate") {
		t.Fatal("a later binding of the name in the const's scope is taken for the const")
	}
	// A scope that never held a const keeps no map, so `:=` there does no const work.
	if inner.consts != nil {
		t.Fatal("a scope without a const allocated const flags")
	}
}

// TestConstRunTimeGuard pins the writes only the run-time flag can refuse: a function whose
// own `:=` of the name has not run yet calls a body that writes it, so the write reaches
// the const. The compile pass sees the `:=` in between and lets each of these through.
func TestConstRunTimeGuard(t *testing.T) {
	const tail = "; inner(); r := 5 }; const r = 1; outer()"
	tests := []struct{ name, src string }{
		{"=", "fn outer() { fn inner() { r = 2 }" + tail},
		{"a destructuring", "fn outer() { fn inner() { r, q = [1, 2] }" + tail},
		{"a fn", "fn outer() { fn inner() { fn r() { 1 } }" + tail},
		{"a record", "fn outer() { fn inner() { record r(a) }" + tail},
		{"an include", "fn outer() { fn inner() { include json }; inner(); json := 5 }; const json = 1; outer()"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each program compiles: the const error must come from the run-time guard,
			// whose message names no declaration site.
			in := evInterp()
			p, err := in.Compile("eval", tt.src)
			if err != nil {
				t.Fatalf("%s: Compile: %v, want it to compile", tt.src, err)
			}
			_, err = in.Run(context.Background(), p, nil)
			if err == nil || strings.Contains(err.Error(), "(declared at") || !strings.Contains(err.Error(), "cannot assign to const") || !strings.Contains(err.Error(), "use ':=' for a new local") {
				t.Errorf("%s: Run = %v, want the run-time const error", tt.src, err)
			}
		})
	}
}

// TestConstDestructureWritesNothing pins that a destructuring the run-time guard refuses
// writes none of its targets, not even the ones left of the const (§8.15: a refused
// destructuring writes nothing).
func TestConstDestructureWritesNothing(t *testing.T) {
	src := `q = 0; fn outer() { fn inner() { q, r = [1, 2] }; inner(); r := 5 }; const r = 1; e = try outer() else (err) -> err["kind"]; [e, q]`
	if got := evStr(t, evInterp(), src); got != `["syntax",0]` {
		t.Errorf("got %s, want q untouched", got)
	}
}

// TestConstIncludeRefusedBeforeLoading pins that a path include refused by the run-time
// guard does not load the module first: the const error wins over the load error a
// missing file would give, and no module body runs.
func TestConstIncludeRefusedBeforeLoading(t *testing.T) {
	in, src := importInterp(false, map[string]string{})
	_, err := in.Eval(context.Background(), `fn outer() { fn inner() { include lib from "missing" }; inner(); lib := 5 }; const lib = 1; outer()`, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot assign to const 'lib'") {
		t.Fatalf("err = %v, want the const error before any load", err)
	}
	if len(src.asked) != 0 {
		t.Errorf("loader asked for %v, want nothing", src.asked)
	}
}

// TestConstDestructureChecksAfterTargetCode pins the names the up-front const check
// leaves to the write: those after an index target whose expressions run code. That
// code may bind the name, or let another task bind a const, before the name is written.
func TestConstDestructureChecksAfterTargetCode(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"an index binds the local the name then writes",
			`const r = 1; xs = [0]; fn f() { xs[(r := 0)], r = [1, 2]; r }; [f(), r]`, `[2,1]`},
		// flags[0]: the index has started; flags[1]: the const exists. The index waits
		// for the const, so the name is unbound when the destructuring starts.
		{"a const made while an index waits is still refused",
			`xs = [0]; flags = [false, false]; async fn outer() { fn inner() { xs[(flags[0] = true; while !flags[1] { sleep(0.001) }; 0)], r = [1, 2] }; inner(); r := 5 }; t = outer(); while !flags[0] { sleep(0.001) }; const r = 1; flags[1] = true; e = try t.await else (err) -> err["kind"]; [e, r]`,
			`["syntax",1]`},
		{"an index of operators is checked up front, so nothing is written",
			`xs = [0]; i = 0; fn outer() { fn inner() { xs[i + 0], r = [1, 2] }; e = try inner() else (err) -> err["kind"]; r := 5; [e, xs] }; const r = 1; outer()`,
			`["syntax",[0]]`},
		{"an index with % is not checked up front, so it is written first",
			`xs = [0]; i = 0; fn outer() { fn inner() { xs[i % 1], r = [1, 2] }; e = try inner() else (err) -> err["kind"]; r := 5; [e, xs] }; const r = 1; outer()`,
			`["syntax",[1]]`},
		{"targets are still written left to right",
			`xs = [0, 0]; a = 0; a, xs[a] = [1, 9]; xs`, `[0,9]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := evStr(t, evInterp(), tt.src); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

// TestConstRefusedRecordLeavesNoType pins that a record declaration the run-time guard
// refuses registers no type: `is` then calls the name unknown rather than answering false.
func TestConstRefusedRecordLeavesNoType(t *testing.T) {
	src := `fn outer() { fn inner() { record r(a) }; x = try inner() else (e) -> e["kind"]; r := 5; [x, try is(0, "r") else (e) -> e["kind"], r] }; const r = 1; outer()`
	if got, want := evStr(t, evInterp(), src), `["syntax","argument",5]`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
