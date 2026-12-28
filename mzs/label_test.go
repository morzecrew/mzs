package mzs

import (
	"strings"
	"testing"
)

// RFC 0007: a `while` or `for` may carry a label, and `break@l` / `next@l` leave or
// continue that loop, past the loops inside it.

func TestLabelledLoops(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"break@l leaves the outer loop with a value",
			`for@rows r in [[1, 2], [3, 0, 9], [4]] { for c in r { break@rows c - 1 if c == 0 } }`, "-1"},
		{"break@l skips what follows the inner loop",
			`seen = []; for@rows r in [[1, 2], [3, 0, 9], [4]] { for c in r { break@rows if c == 0; seen.push(c) }; seen.push("|") }; seen.json`,
			`[1,2,"|",3]`},
		{"next@l abandons the inner loop",
			`out = []; for@a i in 1..3 { for j in 1..3 { next@a if j > i; out.push([i, j]) }; out.push("end") }; out.json`,
			`[[1,1],[2,1],[2,2],[3,1],[3,2],[3,3],"end"]`},
		{"a labelled while",
			`i = 0; n = 0; while@w i < 4 { i += 1; for j in 1..9 { next@w if j > i; n += 1 } }; n`, "10"},
		{"break@l on the innermost loop is a plain break",
			`for@x i in 1..3 { break@x i * 10 }`, "10"},
		{"an unlabelled break still ends the innermost loop",
			`n = 0; for@a i in 1..3 { for j in 1..3 { break; n += 100 }; n += 1 }; n`, "3"},
		{"a loop that finishes still has its own value",
			`for@a i in [1, 2] { next@a }`, "[1,2]"},
		{"a while that breaks@ from three levels down",
			`k = 0; while@top true { for a in 1..3 { for b in 1..3 { k += 1; break@top "done" if a == 2 } } }`, "done"},
		{"if, match and try are transparent",
			`for@a i in 1..5 { match i { 3 -> { try { if true { break@a i } } else 0 } else -> nil } }`, "3"},
		{"ensure runs on the way out",
			`n = 0; for@a x in 1..3 { for y in 1..3 { try { next@a if y == 2 } ensure { n += 1 } } }; n`, "6"},
		{"try does not catch a labelled break",
			`r = for@a x in 1..3 { try { break@a "out" } else (e) -> "caught" }; r`, "out"},
		{"a seq loop", `for@s x in (1..1_000_000_000).seq { for y in [0] { break@s x if x == 4 } }`, "4"},
		{"a closure may reuse a label its function cannot reach",
			`for@x i in 1..2 { r = [1].map { for@x j in 1..3 { break@x j * 7 } }; break@x r.json }`, "[7]"},
		{"a labelled header may break across lines",
			"v = for@x\ni in [1, 2] { break@x i * 5 }\nw = while@y\ntrue { break@y 7 }\n[v, w]", "[5,7]"},
		{"a labelled break ends its statement at a line break",
			"r = for@x i in [1, 2] {\n  break@x\n  i\n}\ninspect(r)", "nil"},
		{"break inside a closure still ends the call it was passed to",
			`for@x i in 1..3 { v = [5, 6].each { break it }; break@x v }`, "5"},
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

// TestLabelErrors is RFC 0007's diagnostics table: every misuse is refused before the
// program runs, at the label.
func TestLabelErrors(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"no enclosing loop", "break@x", "1:6: syntax: no enclosing loop is labelled '@x'"},
		{"a loop without that label", "for i in 1..2 { next@x }", "1:21: syntax: no enclosing loop is labelled '@x'"},
		{"a loop that is over", "for@x i in 1..2 { 1; break@x }\nbreak@x", "2:6: syntax: no enclosing loop is labelled '@x'"},
		{"a while condition is outside the body", "while@x (break@x) { }", "1:15: syntax: no enclosing loop is labelled '@x'"},
		{"a for iterable is outside the body", "for@x i in (break@x) { }", "1:18: syntax: no enclosing loop is labelled '@x'"},
		{"a label reused in a nested loop",
			"for@x i in 1..2 {\n  while@x true { break@x }\n}", "2:8: syntax: label '@x' is already in use at 1:4"},
		{"a closure cannot break the loop",
			"for@x i in 1..2 { [1].each { break@x } }", "1:35: syntax: '@x' labels a loop outside this function; a closure or 'fn' cannot break it"},
		{"a closure cannot continue the loop",
			"for@x i in 1..2 { [1].each { next@x } }", "'@x' labels a loop outside this function; a closure or 'fn' cannot start its next iteration"},
		{"a fn cannot break the loop",
			"for@x i in 1..2 { fn f() { break@x }; f() }", "'@x' labels a loop outside this function"},
		{"a parameter default belongs to its function",
			"for@x i in 1..2 { fn f(a = (break@x)) { a }; f() }", "'@x' labels a loop outside this function"},
		{"an arrow function", "while@x true { g = (a) -> { break@x }; g(1) }", "'@x' labels a loop outside this function"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := evInterp().Compile("eval", tt.src)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s: Compile = %v, want it to say %q", tt.src, err, tt.want)
			}
		})
	}
}
