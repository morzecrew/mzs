package mzs

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mzs/internal/resolve"
	"mzs/internal/token"
)

// resolveFor runs the hook the language server uses, with every capability installed
// and a loader that reads nothing, as the server compiles.
func resolveFor(t *testing.T, src string) *resolve.Result {
	t.Helper()
	o := DefaultOptions()
	o.EnableTime = true
	o.ModuleLoader = func(from, path string) (string, string, error) { return path, "", nil }
	o.FS = newMemFS(nil)
	return resolve.Hook(New(o), "t.mzs", src)
}

// textAt is the text of src at pos, n runes long.
func textAt(src string, pos token.Pos, n int) string {
	lines := sourceLines(src)
	if pos.Line < 1 || pos.Line > len(lines) {
		return ""
	}
	rs := []rune(lines[pos.Line-1])
	if pos.Col < 1 || pos.Col-1+n > len(rs) {
		return ""
	}
	return string(rs[pos.Col-1 : pos.Col-1+n])
}

// TestResolveRecordsEveryNameWhereItIs runs the recorder over every example and checks
// what it says against the source: every occurrence spells its name at its position,
// and a name no binding answers is a builtin, never a binding a path forgot to record.
func TestResolveRecordsEveryNameWhereItIs(t *testing.T) {
	files, _ := filepath.Glob("../examples/*.mzs")
	if len(files) == 0 {
		t.Fatal("no examples")
	}
	in := New(DefaultOptions())
	c := &compiler{in: in}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		res := resolveFor(t, string(src))
		if res == nil {
			t.Errorf("%s: no result", f)
			continue
		}
		// A record pattern on a module's record needs the module read (RFC 0003), which
		// the server does not do, and io.rm needs a filesystem that removes, which the
		// test's does not: those examples are the ones allowed errors. Their names are
		// still checked below.
		if res.Errors != 0 && !strings.Contains(f, "across_files") && !strings.Contains(f, "file_tree") &&
			!strings.Contains(f, "io_files") {
			t.Errorf("%s: %d compile errors", f, res.Errors)
		}
		if len(res.Uses) == 0 {
			t.Errorf("%s: nothing recorded", f)
		}
		for _, u := range res.Uses {
			if got := textAt(string(src), u.Pos, len([]rune(u.Name))); got != u.Name {
				t.Errorf("%s:%d:%d: recorded %q, the source has %q", f, u.Pos.Line, u.Pos.Col, u.Name, got)
			}
			if u.B == nil && (u.Kind == resolve.Name || u.Kind == resolve.Short) && !u.Builtin && !c.hasFunc(u.Name) {
				t.Errorf("%s:%d:%d: %q reaches no binding and is not a builtin", f, u.Pos.Line, u.Pos.Col, u.Name)
			}
			if u.B != nil && u.B.Name != u.Name {
				t.Errorf("%s:%d:%d: %q recorded against a binding of %q", f, u.Pos.Line, u.Pos.Col, u.Name, u.B.Name)
			}
		}
	}
}

// usesOf lists, for each occurrence of name in source order, the line of the binding it
// reaches, 0 for none.
func usesOf(res *resolve.Result, name string) []int {
	var out []int
	for _, u := range sortedUses(res) {
		if u.Name != name {
			continue
		}
		if u.B == nil {
			out = append(out, 0)
		} else {
			out = append(out, u.B.Pos.Line)
		}
	}
	return out
}

func sortedUses(res *resolve.Result) []resolve.Use {
	us := append([]resolve.Use(nil), res.Uses...)
	for i := 1; i < len(us); i++ {
		for j := i; j > 0 && posBefore(us[j].Pos, us[j-1].Pos); j-- {
			us[j], us[j-1] = us[j-1], us[j]
		}
	}
	return us
}

func posBefore(a, b token.Pos) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Col < b.Col
}

func TestResolveFollowsTheScopeRules(t *testing.T) {
	cases := []struct {
		name, src, of string
		want          []int
	}{
		{"= writes the outer binding", "x = 1\nif true { x = 2 }\nprint(x)\n", "x", []int{1, 1, 1}},
		{"a block's own binding ends with it", "if true { y = 1; print(y) }\ny = 2\nprint(y)\n", "y", []int{1, 1, 2, 2}},
		{":= shadows", "x = 1\nif true { x := 2; print(x) }\nprint(x)\n", "x", []int{1, 2, 2, 1}},
		{"a hoisted fn is reached above it", "print(f())\nfn f() { 1 }\n", "f", []int{2, 2}},
		{"a parameter shadows the file's name", "x = 1\nfn f(x) { x }\nprint(x)\n", "x", []int{1, 2, 2, 1}},
		{"loop variables", "for k, v in {a: 1} { print(k, v) }\n", "v", []int{1, 1}},
		{"a pattern's shorthand", "{a} = {a: 1}\nprint(a)\n", "a", []int{1, 1}},
		{"an arm binds for its body", "match [1] { [a] -> print(a) }\n", "a", []int{1, 1}},
		{"rescue binds the error", "try raise(\"x\") else (e) -> print(e)\n", "e", []int{1, 1}},
		{"export names the binding", "x = 1\nexport x\n", "x", []int{1, 1}},
		{"defined asks about the binding", "z = 1\nprint(defined(z))\n", "z", []int{1, 1}},
		{"interpolation", "n = 1\nprint(\"${n}\")\n", "n", []int{1, 1}},
		{"a builtin reaches nothing", "print(len([1]))\n", "len", []int{0}},
		{"a method call of a script fn", "fn shout(s) { s }\nprint(\"a\".shout)\n", "shout", []int{1, 1}},
		{"a record and its pattern", "record M(a)\nmatch M(1) { M {a} -> print(a) }\n", "M", []int{1, 1, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := resolveFor(t, tc.src)
			if res == nil {
				t.Fatal("no result")
			}
			if got := usesOf(res, tc.of); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s: the occurrences of %q reach the bindings on lines %v, want %v", tc.src, tc.of, got, tc.want)
			}
		})
	}
}

func TestResolveKindsOfMethodCalls(t *testing.T) {
	src := "count = 0\nfn twice(x) { x * 2 }\nprint([1].count, 3.twice, \"a\".upper)\n"
	res := resolveFor(t, src)
	kinds := map[string]resolve.UseKind{}
	for _, u := range res.Uses {
		if u.Pos.Line == 3 && u.Name != "print" {
			kinds[u.Name] = u.Kind
		}
	}
	if kinds["count"] != resolve.MethodLocal || kinds["twice"] != resolve.Method || kinds["upper"] != resolve.MethodFree {
		t.Errorf("kinds = %v", kinds)
	}
}

func TestResolveRefusesWhatDoesNotParse(t *testing.T) {
	if res := resolveFor(t, "x = (\n"); res != nil {
		t.Errorf("a source that does not parse gave %+v", res)
	}
	res := resolveFor(t, "print(nope)\n")
	if res == nil || res.Errors != 1 {
		t.Errorf("an undefined name: %+v", res)
	}
}
