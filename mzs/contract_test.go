package mzs

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
)

// RFC 0010: a parameter or a record field may name the kind it accepts, and the call
// checks it as the parameter is bound.

func TestContractsAccept(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"a kind", `fn pay(amount: int, to: string) { "${to}:${amount}" }; pay(5, "ann")`, "ann:5"},
		{"number takes an int and a float", `fn half(x: number) { x / 2 }; [half(4), half(1.0)].json`, "[2,0.5]"},
		{"a ? admits nil", `fn f(x: int?) { x }; inspect(f(nil))`, "nil"},
		{"a ? still takes the kind", `fn f(x: int?) { x }; f(3)`, "3"},
		{"a record name", `record Money(a); fn f(m: Money) { m.a }; f(Money(7))`, "7"},
		{"an enum name takes every variant",
			`enum Shape { Circle(r: float), Square(s: int) }; fn f(x: Shape) { type(x) }; [f(Circle(1.0)), f(Square(2))].json`,
			`["Circle","Square"]`},
		{"a variant name", `enum Shape { Circle(r), Square(s) }; fn f(x: Circle) { x.r }; f(Circle(2))`, "2"},
		{"array takes a range, as is does", `fn f(xs: array) { xs.len }; f(1..4)`, "4"},
		{"function, range, seq, dict, regex, bool",
			`fn f(a: function, b: range, c: seq, d: dict, e: regex, g: bool) { 1 }; f({ 1 }, 1..2, (1..3).seq, {}, /x/, true)`,
			"1"},
		{"task", `async fn w() { 1 }; fn f(t: task) { t.await }; f(w())`, "1"},
		{"a named argument", `fn f(a: int, b: string = "x") { b }; f(1, b = "y")`, "y"},
		{"a default is checked and passes", `fn f(a: int = 3) { a }; f()`, "3"},
		{"a rest parameter", `fn f(*xs: int) { xs.sum }; f(1, 2, 3)`, "6"},
		{"an empty rest", `fn f(*xs: int) { xs.len }; f()`, "0"},
		{"a closure", `[1, 2].map { (x: int) -> x * 2 }.json`, "[2,4]"},
		{"an arrow function", `g = (s: string) -> { s.upper }; g("a")`, "A"},
		{"a record field with a default", `record Money(amount: int, currency: string = "RUB"); Money(5).json`,
			`{"amount":5,"currency":"RUB"}`},
		{"UFCS passes the receiver as the first argument", `fn twice(s: string) { s * 2 }; "ab".twice`, "abab"},
		{"no contract, no check", `fn f(x) { x }; f("s")`, "s"},
		{"a record named like a kind does not change the kind",
			`record int(x); [is(1, "int"), int(3).is("int")].json`, "[true,false]"},
		{"a record named number answers for number", `record number(x); fn f(n: number) { n.x }; f(number(4))`, "4"},
		{"a record named task answers for task", `record task(x); task(1).is("task")`, "true"},
	}
	in := evInterp()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := evOK(t, in, tt.src, nil).String(); got != tt.want {
				t.Errorf("%s = %s, want %s", tt.src, got, tt.want)
			}
		})
	}
}

// TestContractsRefuse is the error half: an argument error that names the function, the
// parameter, what was expected and what arrived, at the argument that broke it.
func TestContractsRefuse(t *testing.T) {
	tests := []struct {
		name, src string
		line, col int
		want      string
	}{
		{"a wrong kind", `fn pay(amount: int) { amount }; pay("1500")`, 1, 37,
			`pay: 'amount' expects int, got string ("1500")`},
		{"the second argument", `fn f(a: int, b: string) { 1 }; f(1, 2)`, 1, 37, `f: 'b' expects string, got int (2)`},
		{"nil without ?", `fn f(x: int) { x }; f(nil)`, 1, 23, `f: 'x' expects int, got nil`},
		{"a ? names nil in the message", `fn f(x: int?) { x }; f("a")`, 1, 24, `f: 'x' expects int or nil, got string ("a")`},
		{"a collection is named, not printed", `fn f(x: int) { x }; f([1, 2, 3])`, 1, 23, `f: 'x' expects int, got array`},
		{"a long string is cut", `fn f(x: int) { x }; f("abcdefghijklmnopqrstuvwxyz")`, 1, 23,
			`f: 'x' expects int, got string ("abcdefghijklmnopqrstuvw…)`},
		{"a float is not an int", `fn f(x: int) { x }; f(1.5)`, 1, 23, `f: 'x' expects int, got float (1.5)`},
		{"a dict is not a record", `record Money(a); fn f(m: Money) { m }; f({a: 1})`, 1, 42, `f: 'm' expects Money, got dict`},
		{"another record", `record A(x); record B(x); fn f(a: A) { a }; f(B(1))`, 1, 47, `f: 'a' expects A, got B`},
		{"a named argument is reported where it was written", `fn f(a: int, b: int) { a }; f(1, b = "s")`, 1, 38,
			`f: 'b' expects int, got string ("s")`},
		{"a named argument from a spread is reported at the call", `fn f(a: int, b: int) { a }; d = {b: "s"}; f(1, **d)`, 1, 43,
			`f: 'b' expects int, got string ("s")`},
		{"a rest element is reported where it was written", `fn f(*xs: int) { xs }; f(1, 2, "3")`, 1, 32,
			`f: 'xs' expects int, got string ("3")`},
		{"a default is checked, and reported at the call", `fn f(x: int = "a") { x }; f()`, 1, 27,
			`f: 'x' expects int, got string ("a")`},
		{"the contract is checked before a later default runs", `fn f(x: int, y = x + 1) { y }; f("a")`, 1, 34,
			`f: 'x' expects int, got string ("a")`},
		{"a record field", `record Money(amount: int, currency: string = "RUB"); Money("5")`, 1, 60,
			`Money: 'amount' expects int, got string ("5")`},
		{"a variant field", `enum Shape { Circle(r: float) }; Circle(1)`, 1, 41, `Circle: 'r' expects float, got int (1)`},
		{"a closure argument a library function passed", `["a"].map { (x: int) -> x }`, 1, 7,
			`function: 'x' expects int, got string ("a")`},
		{"a closure called with too few values gets nil, and nil is checked", `g = { (a, b: int) -> b }; [1].each(g)`, 1, 31,
			`function: 'b' expects int, got nil`},
		{"UFCS reports at the receiver", `fn twice(s: string) { s * 2 }; 5.twice`, 1, 32, `twice: 's' expects string, got int (5)`},
		{"a method call on a closure reports at the receiver", `h = { (s: string) -> s }; 5.h`, 1, 27,
			`function: 's' expects string, got int (5)`},
		{"a method call on a closure reports at a later argument", `h = { (s: string, n: int) -> s * n }; "a".h("x")`, 1, 45,
			`function: 'n' expects int, got string ("x")`},
		{"a computed callee", `fs = [(x: int) -> { x }]; fs[0]("s")`, 1, 33, `function: 'x' expects int, got string ("s")`},
		{"an async fn refuses before the task starts", `async fn w(x: int) { x }; w("s")`, 1, 29,
			`w: 'x' expects int, got string ("s")`},
		{"a record named number takes the place of the kind", `record number(x); fn f(n: number) { n }; f(3)`, 1, 44,
			`f: 'n' expects number, got int (3)`},
		{"an unknown name", `fn f(x: integer) { x }; f(1)`, 1, 27,
			`f: 'x' expects "integer", which is not a kind or a record or enum declared in this run`},
		{"an argument before a splat keeps its position", `fn f(a: int, b: int, c: int) { a }; f("x", *[1, 2])`, 1, 39,
			`f: 'a' expects int, got string ("x")`},
		{"a value from a splat is reported at the call", `fn f(a: int, b: int) { a }; f(*[1, "x"])`, 1, 29,
			`f: 'b' expects int, got string ("x")`},
		{"an argument after a splat is reported at the call", `fn f(a: int, b: int) { a }; f(*[], "x", 3)`, 1, 29,
			`f: 'a' expects int, got string ("x")`},
		{"a named argument written after a spread keeps its position", `fn f(a: int, b: int) { a }; f(**{a: 1}, b = "x")`, 1, 45,
			`f: 'b' expects int, got string ("x")`},
		{"an unknown name is reported even for nil", `fn f(x: integer?) { 42 }; f(nil)`, 1, 29,
			`f: 'x' expects "integer", which is not a kind or a record or enum declared in this run`},
		{"an unknown name is reported for an empty rest", `fn f(*xs: integer) { 1 }; f()`, 1, 27,
			`f: 'xs' expects "integer", which is not a kind or a record or enum declared in this run`},
		{"a call inside the callee is positioned by its own arguments",
			`fn g(n: int) { n }; fn f(s) { g(s) }; f("q")`, 1, 33, `g: 'n' expects int, got string ("q")`},
	}
	in := evInterp()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := evErr(t, in, tt.src, nil)
			if e.Kind != ErrKindArgument || e.Msg != tt.want || e.Line != tt.line || e.Col != tt.col {
				t.Errorf("%s:\n got %d:%d %s: %s\nwant %d:%d argument: %s", tt.src, e.Line, e.Col, e.Kind, e.Msg, tt.line, tt.col, tt.want)
			}
		})
	}
}

// A host value is always a string (D8), which is the mistake contracts exist to catch at
// the boundary: `pay($amount)` where `pay($amount.int)` was meant.
func TestContractsCatchHostStrings(t *testing.T) {
	e := evErr(t, evInterp(), `fn pay(amount: int) { amount }; pay($amount)`, map[string]Value{"amount": Str("1500")})
	if e.Line != 1 || e.Col != 37 || !strings.Contains(e.Msg, `'amount' expects int, got string ("1500")`) {
		t.Errorf("got %d:%d %s", e.Line, e.Col, e.Msg)
	}
	if v := evOK(t, evInterp(), `fn pay(amount: int) { amount }; pay($amount.int)`, map[string]Value{"amount": Str("1500")}); v.String() != "1500" {
		t.Errorf("pay($amount.int) = %s", v)
	}
}

// is() reads the same table a contract reads, so the two additions answer there too.
func TestIsNumberAndTask(t *testing.T) {
	tests := []struct{ src, want string }{
		{`[1, 1.5, "1", nil, true].map { it.is("number") }.json`, "[true,true,false,false,false]"},
		{`async fn w() { 1 }; t = w(); [t.is("task"), 1.is("task"), t.await].json`, "[true,false,1]"},
		{`record number(x); [number(1).is("number"), 1.is("number")].json`, "[true,false]"},
	}
	for _, tt := range tests {
		if got := evOK(t, evInterp(), tt.src, nil).String(); got != tt.want {
			t.Errorf("%s = %s, want %s", tt.src, got, tt.want)
		}
	}
}

// argFault is unwrapped by both of bindParams' callers, but it is an error in its own
// right and says what it wraps.
func TestArgFaultIsItsError(t *testing.T) {
	inner := argErrorf("f: 'x' expects int, got nil")
	if got := (&argFault{err: inner}).Error(); got != inner.Error() {
		t.Errorf("Error() = %q, want %q", got, inner.Error())
	}
}

// A module call has no call site the binding can read argument positions from, so a
// failure is reported at the call, named argument or positional (§8.7).
func TestContractsInModuleCallsReportAtTheCall(t *testing.T) {
	src := &modSource{files: map[string]string{"lib": "export fn f(x: int) { x }\n"}}
	o := DefaultOptions()
	o.ModuleLoader = src.loader()
	for _, code := range []string{"include lib from \"lib\"\nlib.f(\"s\")", "include lib from \"lib\"\nlib.f(x = \"s\")"} {
		_, err := New(o).Eval(context.Background(), code, nil)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%q: err = %v, want an *Error", code, err)
		}
		if e.Kind != ErrKindArgument || e.Line != 2 || e.Col != 5 {
			t.Errorf("%q: got %d:%d %s: %s, want 2:5 argument", code, e.Line, e.Col, e.Kind, e.Msg)
		}
	}
}

// Refusing a string quotes only the runes the message shows, and the message is the one
// quoting the whole string and cutting it would give, escapes included.
func TestContractGotQuotesOnlyWhatShows(t *testing.T) {
	for _, s := range []string{"", "short", strings.Repeat("a", 24), strings.Repeat("a", 25),
		strings.Repeat("\n", 30), strings.Repeat("я", 40) + "\"", strings.Repeat("ab\t", 9)} {
		want := "string (" + ellipsis(Str(s).Inspect()) + ")"
		if got := contractGot(Str(s)); got != want {
			t.Errorf("contractGot(%q) = %q, want %q", s, got, want)
		}
	}
	big := Str(strings.Repeat("x", 8<<20))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_ = contractGot(big)
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Errorf("contractGot of an 8 MB string allocated %d bytes", grew)
	}
	if got := contractGot(big); len(got) > 64 {
		t.Errorf("contractGot of an 8 MB string = %d bytes", len(got))
	}
}
