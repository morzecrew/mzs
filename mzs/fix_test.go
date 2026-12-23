package mzs

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// applyFix applies a fix-it to src the way the documentation of Fix tells a tool to:
// last edit first, each checked against the text it says it replaces.
func applyFix(t *testing.T, src string, f *Fix) string {
	t.Helper()
	lines := strings.Split(src, "\n")
	for i := len(f.Edits) - 1; i >= 0; i-- {
		e := f.Edits[i]
		if e.Line < 1 || e.Line > len(lines) {
			t.Fatalf("edit %+v is off the source", e)
		}
		rs := []rune(lines[e.Line-1])
		n := len([]rune(e.Old))
		if e.Col < 1 || e.Col-1+n > len(rs) || string(rs[e.Col-1:e.Col-1+n]) != e.Old {
			t.Fatalf("edit %+v does not replace what is there: %q", e, lines[e.Line-1])
		}
		lines[e.Line-1] = string(rs[:e.Col-1]) + e.New + string(rs[e.Col-1+n:])
	}
	return strings.Join(lines, "\n")
}

// diagnostics returns every compile error and warning of src.
func diagnostics(t *testing.T, src string) ([]*Error, []Warning) {
	t.Helper()
	in := New(DefaultOptions())
	p, err := in.Compile("t.mzs", src)
	var errs []*Error
	var parts []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		parts = j.Unwrap()
	} else if err != nil {
		parts = []error{err}
	}
	for _, e := range parts {
		var me *Error
		if !errors.As(e, &me) {
			t.Fatalf("not an *Error: %v", e)
		}
		errs = append(errs, me)
	}
	var warns []Warning
	if p != nil {
		warns = p.Warnings()
	}
	return errs, warns
}

// §17: a diagnostic whose message names one mechanical change carries it as edits, and
// applying them gives a program the diagnostic no longer fires on.
func TestFixItsRepairTheProgram(t *testing.T) {
	cases := []struct {
		name, src, title, want string
	}{
		{"def", "def f(x) { x }\nf(1)", "Replace with 'fn'", "fn f(x) { x }\nf(1)"},
		{"and", "a = 1\nb = a and 2", "Replace with '&&'", "a = 1\nb = a && 2"},
		{"and after a next value", "for x in [1] { next x and true }", "Replace with '&&'", "for x in [1] { next x && true }"},
		{"or after a return value", "fn f(a) { return a or 2 }\nf(1)", "Replace with '||'", "fn f(a) { return a || 2 }\nf(1)"},
		{"or", "a = nil\nb = a or 2", "Replace with '||'", "a = nil\nb = a || 2"},
		{"not", "a = true\nb = not a", "Replace with '!'", "a = true\nb = ! a"},
		{"elsif", "a = 1\nif a > 2 { 1 } elsif a > 0 { 2 }", "Replace with 'else if'",
			"a = 1\nif a > 2 { 1 } else if a > 0 { 2 }"},
		{"loop", "loop { break }", "Replace with 'while true'", "while true { break }"},
		{"unless", "a = 1\nunless a > 2 { 3 }", "Replace with 'if !(…)'", "a = 1\nif !(a > 2) { 3 }"},
		{"until", "a = 1\nuntil a > 2 { a += 1 }", "Replace with 'while !(…)'", "a = 1\nwhile !(a > 2) { a += 1 }"},
		{"three dots", "r = 1...3", "Replace with '..<'", "r = 1..<3"},
		{"double colon", "include math\nx = math::pi", "Replace with '.'", "include math\nx = math.pi"},
		{"question mark", "xs = []\nb = xs.empty?", "Remove the '?'", "xs = []\nb = xs.empty"},
		{"rename table", "s = \"A\"\nt = s.downcase", "Replace with 'lower'", "s = \"A\"\nt = s.lower"},
		{"near miss method", "n = \"abc\".lenght", "Replace with 'len'", "n = \"abc\".len"},
		{"near miss function", "printn(1)", "Replace with 'print'", "print(1)"},
		{"near miss variable", "total = 1\ny = totl + 1", "Replace with 'total'", "total = 1\ny = total + 1"},
		{"record field", "record P(x)\np = P(1)\np.y = 2", "Replace with 'x'", "record P(x)\np = P(1)\np.x = 2"},
		{"module without include", "x = json.parse(\"1\")", "Add 'include json'", "include json\nx = json.parse(\"1\")"},
		{"undefined module name", "x = math", "Add 'include math'", "include math\nx = math"},
		{"include after includes", "include math\nx = json.parse(\"1\")", "Add 'include json'",
			"include math\ninclude json\nx = json.parse(\"1\")"},
		{"include below a header", "#!/usr/bin/env mzs\n# A tool.\n\nx = json.parse(\"1\")", "Add 'include json'",
			"#!/usr/bin/env mzs\n# A tool.\n\ninclude json\nx = json.parse(\"1\")"},
		// A `##` run directly above is the statement's documentation: the include goes
		// above it, so the comment stays attached.
		{"include above a doc comment", "## Parsed.\nx = json.parse(\"1\")", "Add 'include json'",
			"include json\n## Parsed.\nx = json.parse(\"1\")"},
		// A statement starts at its first token, not at its modifier.
		{"include before a modified statement", "println(\n  1\n) if math.pi > 3", "Add 'include math'",
			"include math\nprintln(\n  1\n) if math.pi > 3"},
		{"elsif on the next line", "a = 1\nif a > 2 { 1 }\nelsif a > 0 { 2 }", "Replace with 'else if'",
			"a = 1\nif a > 2 { 1 }\nelse if a > 0 { 2 }"},
		{"unless around a braced condition", "unless if true { false } else { true } { 1 }", "Replace with 'if !(…)'",
			"if !(if true { false } else { true }) { 1 }"},
		{"after an emoji", "s = \"😀\"; t = s.downcase", "Replace with 'lower'", "s = \"😀\"; t = s.lower"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs, _ := diagnostics(t, c.src)
			if len(errs) == 0 || errs[0].Fix == nil {
				t.Fatalf("errors = %v, want one with a fix", errs)
			}
			f := errs[0].Fix
			if f.Title != c.title {
				t.Errorf("title = %q, want %q", f.Title, c.title)
			}
			got := applyFix(t, c.src, f)
			if got != c.want {
				t.Fatalf("fixed = %q, want %q", got, c.want)
			}
			if errs, _ := diagnostics(t, got); len(errs) != 0 {
				t.Errorf("the fixed program still fails: %v", errs)
			}
		})
	}
}

// A heredoc include path ends lines below its opener, and the include a fix adds goes
// after all of it. The host here loads no modules, so the include of lib is an error of
// its own; the fix rides on the error about json.
func TestIncludeFixAfterAHeredocPath(t *testing.T) {
	src := "include lib from <<~PATH\n  ./lib.mzs\n  PATH\nx = json.parse(\"1\")"
	errs, _ := diagnostics(t, src)
	for _, e := range errs {
		if e.Fix != nil {
			want := "include lib from <<~PATH\n  ./lib.mzs\n  PATH\ninclude json\nx = json.parse(\"1\")"
			if got := applyFix(t, src, e.Fix); got != want {
				t.Fatalf("fixed = %q, want %q", got, want)
			}
			return
		}
	}
	t.Fatalf("no fix in %v", errs)
}

func TestWarningFixIt(t *testing.T) {
	src := "a = 0\nif a = 1 { 2 }"
	_, warns := diagnostics(t, src)
	if len(warns) != 1 || warns[0].Fix == nil {
		t.Fatalf("warnings = %+v", warns)
	}
	got := applyFix(t, src, warns[0].Fix)
	if got != "a = 0\nif a == 1 { 2 }" {
		t.Fatalf("fixed = %q", got)
	}
	if _, warns := diagnostics(t, got); len(warns) != 0 {
		t.Errorf("still warns: %+v", warns)
	}

	// StrictWarnings turns the warning into the compile error, and the fix goes with it.
	opts := DefaultOptions()
	opts.StrictWarnings = true
	_, err := New(opts).Compile("t.mzs", src)
	var me *Error
	if !errors.As(err, &me) || me.Fix == nil || applyFix(t, src, me.Fix) != got {
		t.Errorf("strict: %v, fix %+v", err, me)
	}
}

// A message that asks a person to change the shape of the code carries no edits: there
// is no one mechanical answer to `do … end` or `rescue`, and a guess would be wrong.
func TestNoFixWhereAPersonDecides(t *testing.T) {
	for _, src := range []string{
		"if true do\n  1\nend",
		"x = 1 rescue 2",
		"import json",
		"n = \"1\".to_s",
		"x = nothing_like_anything_zz",
		"unless (1 + { 2 }",
		// After a complete statement only an infix word becomes valid code: `a ! true`
		// or a trailing `fn` would still not parse.
		"a = 1\nb = a not true",
		"a = 1\nb = a def",
		"a = 1\nb = a loop",
		"a = 1\nwhile a > 2 { a = 0 } elsif a > 0 { 2 }",
		// Nothing starts with `&&`, and an `elsif` with no `if` before it continues nothing.
		"x = 1\nand true",
		"elsif true { 1 }",
		"a = 1\nif a > 2 { 1 }\nb = 2\nelsif a > 0 { 2 }",
		// A statement that takes no operand after it: `include math && true` still fails.
		"include math and true",
		"fn f() { 1 } and true",
		"record P(x) and true",
		"export fn g() { 1 } and true",
		"fn h() { return and true }",
		"for x in [1] { next or true }",
	} {
		errs, _ := diagnostics(t, src)
		if len(errs) == 0 {
			t.Fatalf("%q compiled", src)
		}
		if errs[0].Fix != nil {
			t.Errorf("%q: %s offers %+v", src, errs[0].Msg, errs[0].Fix)
		}
	}
}

// A runtime error has no fix-it: it points at an expression that ran, not at text the
// reader typed, and the name it complains about may not be spelled there at all.
func TestRuntimeErrorsCarryNoFix(t *testing.T) {
	in := New(DefaultOptions())
	_, err := in.Eval(context.Background(), "fn f(x) { x.pop }\nf(2)", nil)
	var me *Error
	if !errors.As(err, &me) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(me.Msg, "did you mean") || me.Fix != nil {
		t.Errorf("runtime error %q carries %+v", me.Msg, me.Fix)
	}
}

func TestRenameFixRefusesNothing(t *testing.T) {
	for _, c := range [][4]any{{1, 1, "", "x"}, {1, 1, "x", ""}, {1, 1, "x", "x"}, {0, 1, "x", "y"}} {
		if f := renameFix(c[0].(int), c[1].(int), c[2].(string), c[3].(string)); f != nil {
			t.Errorf("renameFix%v = %+v", c, f)
		}
	}
}

// Warnings hands out copies: a caller editing a fix leaves the Program's own intact.
func TestWarningsAreCopies(t *testing.T) {
	in := New(DefaultOptions())
	prog, err := in.Compile("w", "a = 0\nif a = 1 { 2 }")
	if err != nil {
		t.Fatal(err)
	}
	ws := prog.Warnings()
	var at int = -1
	for i, w := range ws {
		if w.Fix != nil && len(w.Fix.Edits) > 0 {
			at = i
			break
		}
	}
	if at < 0 {
		t.Fatalf("warnings = %+v, want one with a fix", ws)
	}
	want := ws[at].Fix.Edits[0].New
	ws[at].Fix.Edits[0].New = "changed"
	ws[at].Fix.Title = "changed"
	if got := prog.Warnings()[at].Fix.Edits[0].New; got != want {
		t.Errorf("edit = %q after a caller changed its copy, want %q", got, want)
	}
}
