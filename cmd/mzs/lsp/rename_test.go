package lsp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// spot finds the n-th (from 0) occurrence of word, as a whole word, in text and returns its line and the
// character just inside it, which is where a cursor asking about it stands.
func spot(t *testing.T, text, word string, n int) (int, int) {
	t.Helper()
	for i, line := range strings.Split(text, "\n") {
		rest, off := line, 0
		for {
			j := strings.Index(rest, word)
			if j < 0 {
				break
			}
			start, end := off+j, off+j+len(word)
			whole := (start == 0 || !isWordByte(line[start-1])) && (end == len(line) || !isWordByte(line[end]))
			if whole && n == 0 {
				return i, utf16Len(line[:start]) + 1
			}
			if whole {
				n--
			}
			rest, off = rest[j+len(word):], end
		}
	}
	t.Fatalf("%q has no occurrence %d of %q", text, n, word)
	return 0, 0
}

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

func refsFor(t *testing.T, text, word string, n int, withDecl bool) []string {
	t.Helper()
	line, char := spot(t, text, word, n)
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		msg("textDocument/references", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": line, "character": char},
			"context":      map[string]any{"includeDeclaration": withDecl},
		}),
		msg("exit", nil, nil),
	)
	var locs []location
	into(t, s.reply(2)["result"], &locs)
	var out []string
	for _, l := range locs {
		out = append(out, fmt.Sprintf("%d:%d-%d", l.Range.Start.Line, l.Range.Start.Character, l.Range.End.Character))
	}
	return out
}

func TestReferencesFollowTheScopes(t *testing.T) {
	text := "x = 1\nfn f(x) { x + 1 }\nif true { x := 5; print(x) }\nprint(x, f(2))\n"
	// The file's x: line 0 and line 3, never the parameter or the block's own.
	if got, want := refsFor(t, text, "x", 0, true), []string{"0:0-1", "3:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the file's x: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 0, false), []string{"3:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("without the declaration: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 2, true), []string{"1:5-6", "1:10-11"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the parameter: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 3, true), []string{"2:10-11", "2:24-25"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the block's x: %v, want %v", got, want)
	}
}

func TestReferencesReachMethodCallsAndNamedArguments(t *testing.T) {
	text := "fn area(w, h = 2) { w * h }\nprint(area(3, h = 5), 3.area)\n"
	if got, want := refsFor(t, text, "area", 0, true), []string{"0:3-7", "1:6-10", "1:24-28"}; !reflect.DeepEqual(got, want) {
		t.Errorf("area: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "h", 0, true), []string{"0:11-12", "0:24-25", "1:14-15"}; !reflect.DeepEqual(got, want) {
		t.Errorf("h: %v, want %v", got, want)
	}
	// Asked from the named argument, the answer is the same.
	if got, want := refsFor(t, text, "h", 2, true), []string{"0:11-12", "0:24-25", "1:14-15"}; !reflect.DeepEqual(got, want) {
		t.Errorf("h from the call: %v, want %v", got, want)
	}
}

func TestReferencesReachTheNamedArgumentsOfAReusedParameter(t *testing.T) {
	// The parameter b takes over the binding the default's `b = 1` created.
	text := "fn f(a = (b = 1), b = 0) { b }\nprint(f(b = 5))\n"
	if got, want := refsFor(t, text, "b", 1, true), []string{"0:10-11", "0:18-19", "0:27-28", "1:8-9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("b: %v, want %v", got, want)
	}
	// Without declarations, neither the default's b nor the parameter's is listed.
	if got, want := refsFor(t, text, "b", 1, false), []string{"0:27-28", "1:8-9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("b without declarations: %v, want %v", got, want)
	}
	// An ordinary write in the body is still listed.
	text = "fn f(a = (b = 1), b = 0) { b = 2; b }\nprint(f(b = 5))\n"
	if got, want := refsFor(t, text, "b", 1, false), []string{"0:27-28", "0:34-35", "1:8-9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("b with a write, without declarations: %v, want %v", got, want)
	}
}

func TestReferencesJoinAFunctionsAssignmentToTheLaterBinding(t *testing.T) {
	// f's `x = 1` runs after the file's `x = 0` exists, and writes it (§8.2).
	text := "fn f() { x = 1 }\nx = 0\nf()\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 2, true), []string{"0:9-10", "1:0-1", "3:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("x: %v, want %v", got, want)
	}
}

func TestReferencesKeepABlocksOwnVariableFromTheOneAnIncludeWrote(t *testing.T) {
	// The include writes the file's x (Env.Set); the `:=` after it creates the block's
	// own (Env.Define), which the include's x and the file's do not reach.
	text := "x = 0\nif true {\n  include x from \"./empty.mzs\"\n  x := 1\n  print(x)\n}\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 3, true), []string{"3:2-3", "4:8-9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the block's x: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 1, true), []string{"0:0-1", "2:10-11", "6:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the include's x: %v, want %v", got, want)
	}
}

func TestReferencesListWhatADeclarationThatMayNotRunLeavesToTheOuterVariable(t *testing.T) {
	// The include writes the block's x if the `:=` ran and the file's x if it did not:
	// both are possible references of either.
	text := "x = 0\nif true {\n  false && (x := 1)\n  include x from \"./empty.mzs\"\n}\nprint(x)\n"
	want := []string{"0:0-1", "2:12-13", "3:10-11", "5:6-7"}
	if got := refsFor(t, text, "x", 0, true); !reflect.DeepEqual(got, want) {
		t.Errorf("the file's x: %v, want %v", got, want)
	}
	if got := refsFor(t, text, "x", 2, true); !reflect.DeepEqual(got, want) {
		t.Errorf("the include's x: %v, want %v", got, want)
	}
	// A declaration that may not run and that nothing else uses leaves the file's x alone.
	if got, want := refsFor(t, "x = 0\nif false { false && (x := 1) }\nprint(x)\n", "x", 0, true), []string{"0:0-1", "2:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("past an unused declaration: %v, want %v", got, want)
	}
	if got, want := refsFor(t, "x = 0\nif true { false && (x := 1) }\nprint(x)\n", "x", 1, true), []string{"1:20-21"}; !reflect.DeepEqual(got, want) {
		t.Errorf("an unused declaration itself: %v, want %v", got, want)
	}
	// A block's own x, always declared first, stands between: skipping the inner `:=`
	// leaves the block's x, never the file's.
	shadow := "x = 0\nif true {\n  x := 1\n  if true {\n    false && (x := 2)\n    print(x)\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, shadow, "x", 0, true), []string{"0:0-1", "8:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("past a block's own x: %v, want %v", got, want)
	}
	if got, want := refsFor(t, shadow, "x", 3, true), []string{"2:2-3", "4:14-15", "5:10-11"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the inner x past a block's own x: %v, want %v", got, want)
	}
	// Inside its own value the block's x does not exist yet, so the file's x is reached.
	own := "x = 0\nif true {\n  x := if true {\n    false && (x := 2)\n    print(x)\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, own, "x", 0, true), []string{"0:0-1", "3:14-15", "4:10-11", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("inside a block's own x's value: %v, want %v", got, want)
	}
	// A `:=` in an assignment's index binds before the outer value runs, so it stands
	// between the outer value's conditional x and the file's x.
	index := "x = 0\nxs = [0]\nif true {\n  xs[x := 0] = if true {\n    false && (x := 2)\n    print(x)\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, index, "x", 0, true), []string{"0:0-1", "8:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("past a := in an assignment's index: %v, want %v", got, want)
	}
	// The index's `:=` runs before the value's, so the block's x surely exists from there.
	both := "x = 0\nxs = [0]\nif true {\n  xs[x := 0] = (x := if true {\n    false && (x := 2)\n    print(x)\n  })\n}\nprint(x)\n"
	if got, want := refsFor(t, both, "x", 0, true), []string{"0:0-1", "8:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("past an index's := before the value's: %v, want %v", got, want)
	}
	// A destructuring's value runs before its pattern, so `[x]` reads the file's x.
	destr := "x = 0\nxs = [0]\nif true {\n  false && (x := 1)\n  print(x)\n  [xs[x := 0]] = [x]\n}\nprint(x)\n"
	if got, want := refsFor(t, destr, "x", 0, true), []string{"0:0-1", "3:12-13", "4:8-9", "5:18-19", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a destructuring's value before its pattern: %v, want %v", got, want)
	}
	// A destructuring writes its targets in order: the second index reads the first's x.
	pattern := "x = 0\nxs = [0]\nif true {\n  false && (x := 5)\n  print(x)\n  [xs[x := 0], xs[x]] = [1, 2]\n}\nprint(x)\n"
	if got, want := refsFor(t, pattern, "x", 0, true), []string{"0:0-1", "3:12-13", "4:8-9", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a destructuring's targets in order: %v, want %v", got, want)
	}
	// The inner `x := 1` runs before the outer one and before `+ x`: nothing in the
	// block reads the file's x.
	completes := "x = 0\nif true {\n  false && (x := 5)\n  x := (x := 1) + x\n}\nprint(x)\n"
	if got, want := refsFor(t, completes, "x", 0, true), []string{"0:0-1", "5:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a declaration completed inside an initializer: %v, want %v", got, want)
	}
	// The index's `:=` runs before the value, so the include writes the block's x.
	incl := "x = 0\nxs = [0]\nif true {\n  xs[x := 0] = if true {\n    include x from \"./empty.mzs\"\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, incl, "x", 0, true), []string{"0:0-1", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("an include in the value after an index's :=: %v, want %v", got, want)
	}
	// A nested block after the block's sure `x := 2` runs where it is written.
	nested := "x = 0\nif true {\n  false && (x := 1)\n  print(x)\n  x := 2\n  if true {\n    print(x)\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, nested, "x", 0, true), []string{"0:0-1", "2:12-13", "3:8-9", "9:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a nested block after a block's sure x: %v, want %v", got, want)
	}
	// Once the block's own `x := 2` has run, its occurrences reach the block's x only.
	after := "x = 0\nif true {\n  false && (x := 1)\n  print(x)\n  x := 2\n  print(x)\n}\nprint(x)\n"
	if got, want := refsFor(t, after, "x", 0, true), []string{"0:0-1", "2:12-13", "3:8-9", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("before and after a block's sure x: %v, want %v", got, want)
	}
	// Declared first where it might not run, the block's x surely exists once a later
	// `:=` of it in the block has run, and stands between from there.
	later := "x = 0\nif true {\n  false && (x := 1)\n  x := 2\n  if true {\n    false && (x := 3)\n    print(x)\n  }\n}\nprint(x)\n"
	if got, want := refsFor(t, later, "x", 0, true), []string{"0:0-1", "9:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("past a block's x surely declared later: %v, want %v", got, want)
	}
	// Declared after the inner block, the block's x does not yet stand between.
	late := "x = 0\nif true {\n  if true {\n    false && (x := 2)\n    print(x)\n  }\n  x := 1\n}\nprint(x)\n"
	if got, want := refsFor(t, late, "x", 0, true), []string{"0:0-1", "3:14-15", "4:10-11", "8:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("before a block's own x: %v, want %v", got, want)
	}
}

func TestReferencesListACompoundTargetUnderTheVariableItReads(t *testing.T) {
	// The target of += is read before its value declares the block's x, so that read is
	// the file's x; the write is the block's.
	text := "x = 2\nif true { x += (x := 1) }\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 0, false), []string{"1:10-11", "2:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the file's x: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 1, true), []string{"1:10-11", "1:16-17"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the block's x: %v, want %v", got, want)
	}
	// A variable the block surely declares first stands in front of the file's.
	text = "x = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 0, false), []string{"6:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the file's x behind a block's: %v, want %v", got, want)
	}
	if got, want := refsFor(t, text, "x", 1, false), []string{"3:12-13", "4:8-9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the block's x: %v, want %v", got, want)
	}
}

func TestReferencesLeaveAnUndefinedMethodOfTheModulesName(t *testing.T) {
	// `.math()` names no function, method or field: it is not the included module.
	text := "include math\nprint(math.pi)\nprint(1.math())\n"
	if got, want := refsFor(t, text, "math", 0, true), []string{"0:8-12", "1:6-10"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the module: %v, want %v", got, want)
	}
}

func TestReferencesOfACompoundTargetFollowWhenItRuns(t *testing.T) {
	// The file's x is declared after the block has run: the target never reads it.
	text := "if true { x += (x := 1) }\nx = 5\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 2, false), []string{"2:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a later x: %v, want %v", got, want)
	}
	// inner may run before outer's x exists, so its target may read the file's x.
	text = "fn outer() {\n  fn inner() { if true { x += (x := 1) } }\n  inner()\n  x := 5\n}\nx = 2\nouter()\nprint(x)\n"
	if got, want := refsFor(t, text, "x", 4, false), []string{"1:25-26", "7:6-7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the file's x: %v, want %v", got, want)
	}
}

func TestReferencesOfAHoistedFnListACompoundTargetThatReadsIt(t *testing.T) {
	// The file hoists fn x, so `x = 2` writes it and the target reads it.
	text := "x = 2\nif true { x += (x := 1) }\nfn x() { 0 }\nprint(\"ok\")\n"
	if got, want := refsFor(t, text, "x", 0, true), []string{"0:0-1", "1:10-11", "2:3-4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the hoisted x: %v, want %v", got, want)
	}
}

func TestReferencesOfAHoistedEnumListACompoundTargetThatReadsIt(t *testing.T) {
	// The file hoists the enum and its variants, so the target reads them.
	text := "if true { E += (E := 1) }\nenum E { A }\nprint(\"ok\")\n"
	if got, want := refsFor(t, text, "E", 2, true), []string{"0:10-11", "1:5-6"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the hoisted enum: %v, want %v", got, want)
	}
	text = "if true { A += (A := 1) }\nenum E { A }\nprint(\"ok\")\n"
	if got, want := refsFor(t, text, "A", 2, true), []string{"0:10-11", "1:9-10"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the hoisted variant: %v, want %v", got, want)
	}
}

func TestReferencesOfABuiltinAreNull(t *testing.T) {
	line, char := spot(t, "print(len([1]))\n", "len", 0)
	s := run(t, msg("initialize", 1, map[string]any{}), open(uri, "print(len([1]))\n"),
		at("textDocument/references", uri, 2, line, char), msg("exit", nil, nil))
	if got := string(s.reply(2)["result"]); got != "null" {
		t.Errorf("result = %s, want null", got)
	}
}

// renameFor asks for a rename and returns the text after its edits, or the error.
func renameFor(t *testing.T, text, word string, n int, newName string) (string, string) {
	t.Helper()
	line, char := spot(t, text, word, n)
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		msg("textDocument/rename", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": line, "character": char},
			"newName":      newName,
		}),
		msg("exit", nil, nil),
	)
	r := s.reply(2)
	if raw, ok := r["error"]; ok {
		var e struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		into(t, raw, &e)
		if e.Code != codeRequestFailed {
			t.Errorf("error code %d, want %d", e.Code, codeRequestFailed)
		}
		return "", e.Message
	}
	var edit workspaceEdit
	into(t, r["result"], &edit)
	d := newDocument(uri, text, 1)
	return applyEdits(d, edit.Changes[uri]), ""
}

func TestRenameRewritesEveryOccurrence(t *testing.T) {
	cases := []struct {
		name, text, word string
		n                int
		to, want         string
	}{
		{"a local and not its shadow",
			"x = 1\nfn f(x) { x }\nprint(x)\n", "x", 0, "total",
			"total = 1\nfn f(x) { x }\nprint(total)\n"},
		{"a record and the contracts that name it",
			"record Money(a)\nfn take(m: Money) { m.a }\nprint(take(Money(1)))\n", "Money", 0, "Cash",
			"record Cash(a)\nfn take(m: Cash) { m.a }\nprint(take(Cash(1)))\n"},
		{"a record, renamed from its contract",
			"record Money(a)\nf = { (m: Money?) -> m }\nprint(f(nil))\n", "Money", 1, "Cash",
			"record Cash(a)\nf = { (m: Cash?) -> m }\nprint(f(nil))\n"},
		{"a record whose name a parameter hides, and the contract inside that still names it",
			"record Money(a)\nfn take(Money) {\n  f = { (m: Money) -> m }\n  f(Money)\n}\nprint(take(Money(1)))\n", "Money", 0, "Cash",
			"record Cash(a)\nfn take(Money) {\n  f = { (m: Cash) -> m }\n  f(Money)\n}\nprint(take(Cash(1)))\n"},
		{"a contract written before the record it names, in one function",
			"fn outer() {\n  f = { (m: Money) -> m }\n  record Money(a)\n  f(Money(1))\n}\nprint(outer())\n", "Money", 1, "Cash",
			"fn outer() {\n  f = { (m: Cash) -> m }\n  record Cash(a)\n  f(Cash(1))\n}\nprint(outer())\n"},
		{"a contract out of the record's scope",
			"fn make() {\n  record Cash(x)\n  Cash(1)\n}\nfn take(c: Cash) { c.x }\nprint(take(make()))\n", "Cash", 0, "Money",
			"fn make() {\n  record Money(x)\n  Money(1)\n}\nfn take(c: Money) { c.x }\nprint(take(make()))\n"},
		{"every record a contract's spelling matches",
			"fn make() {\n  record Money(a)\n  Money(1)\n}\nfn checker() {\n  record Money(a)\n  { (m: Money) -> m }\n}\nf = checker()\nprint(f(make()))\n", "Money", 0, "Cash",
			"fn make() {\n  record Cash(a)\n  Cash(1)\n}\nfn checker() {\n  record Cash(a)\n  { (m: Cash) -> m }\n}\nf = checker()\nprint(f(make()))\n"},
		{"a parameter spelled like a contract's record",
			"record Money(a)\nfn take(Money) {\n  g = { (x) -> { (m: Money) -> m } }\n  g(0)(Money)\n}\nprint(take(Money(1)))\n", "Money", 1, "Coin",
			"record Money(a)\nfn take(Coin) {\n  g = { (x) -> { (m: Money) -> m } }\n  g(0)(Coin)\n}\nprint(take(Money(1)))\n"},
		{"an enum named in a contract",
			"enum E { A }\nfn f(e: E) { 1 }\nprint(f(A()))\n", "E", 0, "Kind",
			"enum Kind { A }\nfn f(e: Kind) { 1 }\nprint(f(A()))\n"},
		{"a parameter",
			"x = 1\nfn f(x) { x }\nprint(x)\n", "x", 1, "n",
			"x = 1\nfn f(n) { n }\nprint(x)\n"},
		{"a hoisted fn and its method call",
			"print(3.twice)\nfn twice(n) { n * 2 }\n", "twice", 1, "double",
			"print(3.double)\nfn double(n) { n * 2 }\n"},
		{"a pattern's shorthand keeps its key",
			"{a} = {a: 1}\nprint(a)\n", "a", 2, "b",
			"{a: b} = {a: 1}\nprint(b)\n"},
		{"a parameter passed by name",
			"fn area(w, h = 2) { w * h }\nprint(area(3, h = 5))\n", "h", 0, "height",
			"fn area(w, height = 2) { w * height }\nprint(area(3, height = 5))\n"},
		{"a parameter of a function used as a value, to a name another tied call passes",
			"fn f(a) { a }\nfn g(x) { x }\nh = f\nprint(h(1))\nfn k() { g(c = 1) }\n", "a", 0, "c",
			"fn f(c) { c }\nfn g(x) { x }\nh = f\nprint(h(1))\nfn k() { g(c = 1) }\n"},
		{"a parameter a later path include rebinds, with its named argument",
			"fn f(lib) { include lib from \"./empty.mzs\"; 1 }\nprint(f(lib = 0))\n", "lib", 0, "dep",
			"fn f(dep) { include dep from \"./empty.mzs\"; 1 }\nprint(f(dep = 0))\n"},
		{"a function's assignment and path include, and the later binding they write",
			"fn f() {\n  x = 5\n  include x from \"./empty.mzs\"\n}\nx = 0\nf()\nprint(x)\n", "x", 2, "y",
			"fn f() {\n  y = 5\n  include y from \"./empty.mzs\"\n}\ny = 0\nf()\nprint(y)\n"},
		{"a block's path include and the file binding it writes",
			"x = 0\nif true { include x from \"./empty.mzs\" }\nprint(x)\n", "x", 0, "y",
			"y = 0\nif true { include y from \"./empty.mzs\" }\nprint(y)\n"},
		{"a block's path include, a read after it in the block, and the file binding",
			"x = 0\nif true { include x from \"./empty.mzs\"; print(x) }\nprint(x)\n", "x", 0, "y",
			"y = 0\nif true { include y from \"./empty.mzs\"; print(y) }\nprint(y)\n"},
		{"a block's own variable declared after an include wrote the file's",
			"x = 0\nif true {\n  include x from \"./empty.mzs\"\n  x := 1\n  print(x)\n}\nprint(x)\n", "x", 2, "z",
			"x = 0\nif true {\n  include x from \"./empty.mzs\"\n  z := 1\n  print(z)\n}\nprint(x)\n"},
		{"the file binding a block's include wrote, with the block's own variable after it",
			"x = 0\nif true {\n  include x from \"./empty.mzs\"\n  x := 1\n  print(x)\n}\nprint(x)\n", "x", 0, "y",
			"y = 0\nif true {\n  include y from \"./empty.mzs\"\n  x := 1\n  print(x)\n}\nprint(y)\n"},
		{"a block's own variable destructured after an include wrote the file's",
			"x = 0\nif true {\n  include x from \"./empty.mzs\"\n  [x] := [1]\n  print(x)\n}\nprint(x)\n", "x", 2, "z",
			"x = 0\nif true {\n  include x from \"./empty.mzs\"\n  [z] := [1]\n  print(z)\n}\nprint(x)\n"},
		{"the file binding, past a declaration that may not run in a block that uses nothing after it",
			"x = 0\nif false { false && (x := 1) }\nprint(x)\n", "x", 0, "y",
			"y = 0\nif false { false && (x := 1) }\nprint(y)\n"},
		{"a variable whose name a block declares where it might not run, then surely, before any read",
			"x = 0\nif true {\n  false && (x := 1)\n  x := 2\n  print(x)\n}\nprint(x)\n", "x", 0, "y",
			"y = 0\nif true {\n  false && (x := 1)\n  x := 2\n  print(x)\n}\nprint(y)\n"},
		{"a nested block's path include and the parameter it writes",
			"fn f(x) {\n  if true { include x from \"./empty.mzs\" }\n  x\n}\nprint(f(x = 0))\n", "x", 0, "y",
			"fn f(y) {\n  if true { include y from \"./empty.mzs\" }\n  y\n}\nprint(f(y = 0))\n"},
		{"a function's path include and the later binding it writes",
			"fn f() {\n  include x from \"./empty.mzs\"\n}\nx = 0\nf()\nprint(x)\n", "x", 1, "y",
			"fn f() {\n  include y from \"./empty.mzs\"\n}\ny = 0\nf()\nprint(y)\n"},
		{"a function's assignment and the later binding it writes",
			"fn f() { x = 1 }\nx = 0\nf()\nprint(x)\n", "x", 1, "y",
			"fn f() { y = 1 }\ny = 0\nf()\nprint(y)\n"},
		{"an include of a path",
			"include lib from \"./lib.mzs\"\nprint(lib.f())\n", "lib", 0, "l",
			"include l from \"./lib.mzs\"\nprint(l.f())\n"},
		{"a loop variable",
			"for k, v in {a: 1} { print(k, v) }\n", "v", 0, "value",
			"for k, value in {a: 1} { print(k, value) }\n"},
		{"a rescue variable",
			"r = try raise(\"x\") else (e) -> e[\"message\"]\nprint(r)\n", "e", 1, "err",
			"r = try raise(\"x\") else (err) -> err[\"message\"]\nprint(r)\n"},
		{"an arm's binding and its guard",
			"match [1] { [a] if a > 0 -> print(a) }\n", "a", 1, "first",
			"match [1] { [first] if first > 0 -> print(first) }\n"},
		{"inside an interpolation",
			"n = 1\nprint(\"${n} and ${n}\")\n", "n", 0, "count2",
			"count2 = 1\nprint(\"${count2} and ${count2}\")\n"},
		{"an enum, its variant and their arms",
			"enum Shape { Circle(r), Empty }\nmatch Circle(1) { Circle -> print(Shape.variants); Empty -> 0 }\n", "Circle", 0, "Round",
			"enum Shape { Round(r), Empty }\nmatch Round(1) { Round -> print(Shape.variants); Empty -> 0 }\n"},
		{"an enum's name",
			"enum Shape { Circle(r) }\nmatch Circle(1) { Shape -> print(Shape.variants) }\n", "Shape", 0, "Form",
			"enum Form { Circle(r) }\nmatch Circle(1) { Form -> print(Form.variants) }\n"},
		{"a record and its pattern",
			"record Money(amount)\nmatch Money(1) { Money {amount} -> print(amount) }\n", "Money", 0, "Cash",
			"record Cash(amount)\nmatch Cash(1) { Cash {amount} -> print(amount) }\n"},
		{"a deferred defined() and the later binding it asks about",
			"fn f() { defined(x) }\nx = 1\nprint(f())\n", "x", 1, "y",
			"fn f() { defined(y) }\ny = 1\nprint(f())\n"},
		{"from the deferred defined() itself",
			"fn f() { defined(x) }\nx = 1\nprint(f())\n", "x", 0, "y",
			"fn f() { defined(y) }\ny = 1\nprint(f())\n"},
		{"a parameter passed by name through a method call that surely reaches the fn",
			"fn count(xs, w) { w }\nprint([1].count(w = 1))\n", "w", 0, "v",
			"fn count(xs, v) { v }\nprint([1].count(v = 1))\n"},
		{"a parameter that shares its name with a compound target its value declares elsewhere",
			"fn f(x) { x }\nprint(f(1))\nfn g() { x = 2; if true { x += (x := 1) }; x }\nprint(g())\n", "x", 0, "n",
			"fn f(n) { n }\nprint(f(1))\nfn g() { x = 2; if true { x += (x := 1) }; x }\nprint(g())\n"},
		{"a parameter to the name of a compound target its value declares elsewhere",
			"fn f(z) { z }\nprint(f(1))\nfn g() { x = 2; if true { x += (x := 1) }; x }\nprint(g())\n", "z", 0, "x",
			"fn f(x) { x }\nprint(f(1))\nfn g() { x = 2; if true { x += (x := 1) }; x }\nprint(g())\n"},
		{"a variable a block's surely declared one hides from a compound target",
			"x = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(x)\n", "x", 0, "y",
			"y = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(y)\n"},
		{"to a name a block's surely declared one hides from a compound target",
			"z = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(z)\n", "z", 0, "x",
			"x = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(x)\n"},
		{"a variable declared after a compound target that reads before its value declares",
			"if true { x += (x := 1) }\nx = 5\nprint(x)\n", "x", 2, "y",
			"if true { x += (x := 1) }\ny = 5\nprint(y)\n"},
		{"the same name is no change",
			"x = 1\nprint(x)\n", "x", 0, "x",
			"x = 1\nprint(x)\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renameFor(t, tc.text, tc.word, tc.n, tc.to)
			if err != "" {
				t.Fatalf("refused: %s", err)
			}
			if got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

func TestRenameRefusesWhatWouldChangeTheProgram(t *testing.T) {
	cases := []struct {
		name, text, word string
		n                int
		to, want         string
	}{
		{"a builtin", "print(len([1]))\n", "len", 0, "size", "not a name this file binds"},
		{"a record to a kind its contract would then mean", "record Money(a)\nfn take(m: Money) { m }\nprint(take(Money(1)))\n", "Money", 0, "int", "would change how the file reads"},
		{"a contract that names no shape of the file", "fn f(m: Money?) { m }\nprint(f(nil))\n", "Money", 0, "Cash", "names no record, variant or enum of this file"},
		{"a record to a name another contract gives", "record Coin(a)\nfn f(m: Money?) { m }\nprint(f(nil), Coin(1))\n", "Coin", 0, "Money", "would change"},
		{"a record named number that a contract names", "enum E { A }\nrecord number(x)\nfn f(e: E, n: number) { n.x }\nprint(f(A(), number(2)))\n", "number", 0, "Num", "'number' means its kind until"},
		{"a record nested where it may never be declared, named number", "fn declare() {\n  record number(x)\n}\nfn take(n: number) { n }\nprint(take(1))\n", "number", 0, "Cash", "'number' means its kind until"},
		{"a record to number while a contract names it", "record Money(a)\nfn take(m: Money) { m.a }\nprint(take(Money(1)))\n", "Money", 0, "number", "'number' means its kind until"},
		{"a record to task while a contract names it", "record Money(a)\nfn take(m: Money) { m.a }\nprint(take(Money(1)))\n", "Money", 0, "task", "'task' means its kind until"},
		{"a record a contract names, in a file that includes a script", "include lib from \"lib\"\nrecord Money(x)\nfn take(m: Money) { m.x }\nprint(take(Money(1)))\n", "Money", 0, "Cash", "includes another script"},
		{"a record an exported function's contract names", "record Money(x)\nexport fn take(m: Money) { m.x }\n", "Money", 0, "Cash", "this file exports names"},
		{"a contract's record to a name a record writing another binding has", "fn make() {\n  Cash = 0\n  record Cash(x)\n  Cash(1)\n}\nfn checker() {\n  record Money(x)\n  { (m: Money) -> m.x }\n}\nf = checker()\nprint(try f(make()) else 99)\n", "Money", 0, "Cash", "would match it once renamed to 'Cash'"},
		{"a record writing another binding, to a name a contract gives", "fn make() {\n  Cash = 0\n  record Cash(x)\n  Cash(1)\n}\nfn checker() {\n  record Money(x)\n  { (m: Money) -> m.x }\n}\nf = checker()\nprint(try f(make()) else 99)\n", "Cash", 1, "Money", "would match the record or enum declared here once renamed"},
		{"a record no contract names, in a file that includes a script", "include lib from \"lib.mzs\"\nrecord Money(x)\nfn take(m) { m.x }\nprint(take(Money(1)))\n", "Money", 0, "Cash", "the script this file includes"},
		{"a private record no contract names, in a file that exports names", "record Money(x)\nexport fn make() { Money(9) }\n", "Money", 0, "Cash", "this file exports names: its values"},
		{"a record a contract names, in a file that reads host values", "record Money(x)\nfn take(m: Money) { m.x }\nprint(take($m ?? Money(1)))\n", "Money", 0, "Cash", "this file reads host values"},
		{"a record no contract names, in a file that reads host values", "record Money(x)\nfn take(m) { m.x }\nprint(take(Money(1)), \"$who\")\n", "Money", 0, "Cash", "a value the host keeps"},
		{"a contract's record to a name another contract gives", "record Money(x)\nfn take(m: Money) { m.x }\nfn g(c: Cash?) { c }\nprint(take(Money(1)))\n", "Money", 0, "Cash", "would match 'Money' once renamed"},
		{"a record that writes another binding, which a contract names", "fn outer() {\n  Money = 0\n  record Money(x)\n  f = { (m: Money) -> m.x }\n  f(Money(1))\n}\nprint(outer())\n", "Money", 1, "Cash", "the declaration writes a binding that is not a shape"},
		{"a contract's record while another record of its spelling writes another binding", "fn make() {\n  Money = 0\n  record Money(x)\n  Money(1)\n}\nfn checker() {\n  record Money(x)\n  { (m: Money) -> m.x }\n}\nf = checker()\nprint(f(make()))\n", "Money", 3, "Cash", "also matches the record or enum declared on line 3"},
		{"a contract that names a kind", "record int(x)\nfn f(n: int) { n }\nprint(f(1))\n", "int", 1, "Num", "no name here that this file binds"},
		{"a keyword", "x = 1\nprint(x)\n", "x", 0, "if", "is a keyword"},
		{"two words", "x = 1\nprint(x)\n", "x", 0, "a b", "not a name"},
		{"a global", "x = 1\nprint(x)\n", "x", 0, "$x", "not a name"},
		{"another binding takes it", "x = 1\ny = 2\nprint(x, y)\n", "x", 0, "y", "would change what the 'y' on line 2"},
		{"a builtin takes it", "n = [1]\nprint(len(n))\n", "n", 0, "len", "would change what the 'len' on line 2"},
		{"a shadow would capture", "x = 1\nfn f(y) { x + y }\nprint(f(1))\n", "x", 0, "y", "refers to"},
		{"exported", "export fn f() { 1 }\nprint(f())\n", "f", 1, "g", "exported"},
		{"a parameter of an export", "export fn f(w) { w }\n", "w", 0, "v", "parameter of the exported 'f'"},
		{"a built-in module", "include json\nprint(json.encode(1))\n", "json", 0, "j", "built-in module"},
		{"the implicit it", "print([1].map { it + 1 })\n", "it", 0, "x", "no parameter list"},
		{"a record field", "record M(amount)\nprint(M(1).amount)\n", "amount", 0, "total", "record field"},
		{"a name an enum answers", "fn names(x) { 1 }\nenum E { A }\nprint(E.names)\n", "names", 0, "variants", "an enum answers '.variants'"},
		{"the name an included enum may answer", "include lib from \"lib.mzs\"\nfn variants(x) { 1 }\nprint(lib.E.variants)\n", "variants", 0, "names", "renaming 'variants' to 'names' would change what the '.variants' on line 3 does"},
		{"a name an included enum would answer", "include lib from \"lib.mzs\"\nfn names(x) { 1 }\nprint(lib.E.names)\n", "names", 0, "variants", "renaming 'names' to 'variants' would change what the '.names' on line 3 does"},
		{"the name an enum answers", "fn variants(x) { 1 }\nenum E { A }\nprint(E.variants)\n", "variants", 0, "names", "an enum answers"},
		// The parameter would shadow the variant B, and the match would stop being checked.
		{"a shadow that unchecks a match", "enum E { A, B }\nfn f(x) { match 0 { E -> x } }\nprint(f(2))\n", "x", 0, "B", "whether a match is checked"},
		{"a shadow that unchecks a match by its variants", "enum E { A, B }\nfn f(x) { match x { A -> 1; B -> 2 } }\nfn g(y) { y }\nprint(f(A()), g(1))\n", "g", 0, "A", "whether a match is checked"},
		{"a field read", "record M(amount)\nprint(M(1).amount)\n", "amount", 1, "total", "not a name this file binds"},
		{"a file with errors", "x = 1\nprint(nope)\n", "x", 0, "y", "has errors"},
		{"a method that may be the binding", "count = 0\nprint([1].count)\n", "count", 0, "n", "may call 'count'"},
		{"a parameter passed by name to an unknown callee", "fn f(w) { w }\ng = f\nprint(g(w = 1))\n", "w", 0, "v", "passes 'w' by name"},
		{"a method name becomes a binding", "n = 1\nprint(n, [1].count)\n", "n", 0, "count", "refers to"},
		{"a named argument of a function value written again", "f = fn(w) { w }\ng = fn(w) { w + 1 }\nf = g\nprint(f(w = 1))\n", "w", 0, "v", "passes 'w' by name"},
		{"a named argument of a method call that may not reach the fn", "count = fn(xs, w) { w }\nprint([1].count(w = 1))\n", "w", 0, "v", "passes 'w' by name"},
		{"a parameter passed through **", "fn f(w) { w }\nprint(f(**{w: 1}))\n", "w", 0, "v", "'**'"},
		{"** to an unknown callee", "fn f(w) { w }\ng = f\nprint(g(**{w: 1}))\n", "w", 0, "v", "'**'"},
		{"a parameter of an exported fn value", "export f = fn(w) { w }\n", "w", 0, "v", "exports names"},
		{"two names the run time kept apart would become one", "fn f() { x = 1 }\ny = 0\nf()\nprint(y)\n", "x", 0, "y", "refers to"},
		{"a builtin a function body calls would become the binding", "fn f(xs) { len(xs) }\nsize = fn(xs) { 0 }\nprint(f([1]))\n", "size", 0, "len", "refers to"},
		{"a builtin a function body may call before the binding exists", "fn f() { len([1, 2]) }\nprint(f())\nlen = fn(xs) { 0 }\n", "len", 1, "total", "builtin 'len' answers it"},
		{"a function body's free name would become a builtin's", "fn f() { defined(x) }\nprint(f())\nx = 1\n", "x", 1, "sum", "builtin 'sum' would answer it"},
		{"a field an included script's record may have", "include lib from \"./lib.mzs\"\nfn len(p) { 99 }\np = lib.Page(7)\nprint(p.len)\n", "len", 0, "first", "rename cannot tell which"},
		{"a named argument that names no parameter of a grouped parameter's function yet", "fn outer(run = fn() { b = 1 }, b = 0) { run(); b }\nprint(outer(c = 5))\n", "b", 0, "c", "would name this one"},
		{"a nil-safe call a record from a file that includes this one may answer", "export fn wrap(p) { p?.foo() }\nfn foo(p) { 99 }\n", "foo", 1, "bar", "rename cannot tell which"},
		{"a nil-safe call an included script's record field may answer", "include lib from \"./lib.mzs\"\nfn foo(p) { 99 }\np = lib.Page(7)\nprint(p?.foo())\n", "foo", 0, "bar", "rename cannot tell which"},
		{"a parameter that takes over a binding, named by the default's line", "fn f(a = (b = 1),\n  b = 0) { b }\nprint(f(b = 5))\n", "b", 1, "c", "default on line 1 assigns"},
		{"a name an include rebinds", "json = 1\ninclude json\nprint(json.parse(\"[1]\"))\n", "json", 0, "js", "built-in module"},
		{"a field that takes over a binding an earlier default assigns", "record R(a = (b = 1), b = 0)\nprint(R(b = 2))\n", "b", 1, "c", "earlier parameter's default"},
		{"a parameter of a callback an included script may call by name", "include lib from \"./lib.mzs\"\nfn show(item) { item * 2 }\nprint(lib.each(show))\n", "item", 0, "thing", "includes another script"},
		{"a built-in include that rebinds a shadowing name", "json := 1\ninclude json\nprint(json.parse(\"1\"))\n", "json", 0, "math", "built-in module"},
		{"a built-in include that rebinds a path include", "include json from \"./empty.mzs\"\ninclude json\nprint(json.parse(\"1\"))\n", "json", 0, "time", "built-in module"},
		{"a built-in include that rebinds a parameter", "fn f(json) { include json; json.parse(\"1\") }\nprint(f(0))\n", "json", 0, "math", "built-in module"},
		{"a file binding a block's built-in include writes", "json = 0\nif true { include json }\nprint(json)\n", "json", 0, "data", "built-in module"},
		{"a parameter a nested block's built-in include writes", "fn f(json) {\n  if true { include json }\n  json\n}\nprint(f(0))\n", "json", 0, "data", "built-in module"},
		{"a later binding a function's built-in include writes", "fn f() {\n  include json\n}\njson = 0\nf()\nprint(json)\n", "json", 1, "data", "built-in module"},
		{"a declaration that may not run before a block's include", "x = 0\nif true {\n  false && (x := 1)\n  include x from \"./empty.mzs\"\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a declaration that may not run before a block's write", "x = 0\nif true {\n  false && (x := 1)\n  x = 2\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"the declaration that may not run itself", "x = 0\nif true {\n  false && (x := 1)\n  x = 2\n}\nprint(x)\n", "x", 1, "y", "might not run"},
		{"a declaration in a ternary's arm", "x = 0\nif true {\n  r = true ? 1 : (x := 2)\n  x = 3\n  print(r)\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a declaration in a parameter's default", "fn f(a = (x := 1)) { x }\nx = 0\nprint(f(0))\n", "x", 2, "y", "might not run"},
		{"a declaration in a try's body", "x = 0\nif true {\n  r = try (x := raise(\"no\")) else 0\n  x = 2\n  print(r)\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a declaration in the arguments of ?.", "a = nil\nx = 0\nif true {\n  r = a?.push(x := 1)\n  x = 2\n  print(r)\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a rename to a name declared where the declaration may not run", "y = 0\nif true {\n  false && (x := 1)\n  x = 2\n}\nprint(y)\n", "y", 0, "x", "might not run"},
		{"a read in the value of the `:=` that surely declares a variable first declared where it might not run", "x = 0\nif true {\n  false && (x := 1)\n  x := x + 1\n  print(x)\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a record field's default that reads the name before the field exists", "x = 0\nrecord R(a = (false && (x := 1)), x = x + 1)\nprint(R().x)\n", "x", 0, "y", "might not run"},
		{"a parameter's default that reads the name before the parameter exists", "x = 0\nfn f(a = (false && (x := 1)), x = x + 1) { x }\nprint(f())\n", "x", 0, "y", "might not run"},
		{"a declaration in the value of ||= whose target a later file binding supplies", "fn f() { a ||= (x := 1); x = 2 }\na = true\nx = 0\nf()\nprint(x)\n", "x", 3, "y", "might not run"},
		{"a declaration in the value of ??= whose target a later file binding supplies", "fn f() { a ??= (x := 1); x = 2 }\na = 1\nx = 0\nf()\nprint(x)\n", "x", 3, "y", "might not run"},
		{"a declaration in the value of ||=", "x = 0\nif true {\n  a = true\n  a ||= (x := 1)\n  x = 2\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a declaration in the value of &&=", "x = 0\nif true {\n  a = false\n  a &&= (x := 1)\n  x = 2\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a declaration in the value of ??=", "x = 0\nif true {\n  a = 1\n  a ??= (x := 1)\n  x = 2\n}\nprint(x)\n", "x", 0, "y", "might not run"},
		{"a built-in include a later path include rebinds", "include json\nprint(json.parse(\"1\"))\ninclude json from \"./empty.mzs\"\n", "json", 0, "math", "built-in module"},
		{"a compound assignment whose value declares the variable its target reaches", "x = 2\nif true { x += (x := 1) }\nprint(x)\n", "x", 0, "y", "before its value declares"},
		{"the variable a compound assignment's value declares for its own target", "x = 2\nif true { x += (x := 1) }\nprint(x)\n", "x", 1, "y", "before its value declares"},
		{"a rename to the name a compound assignment reads before its value declares it", "z = 2\nif true { x += (x := 1) }\nprint(z)\n", "z", 0, "x", "before its value declares"},
		{"a variable a compound target reads past a block's declaration that might not run", "x = 0\nif true {\n  false && (x := 2)\n  if true { x += (x := 1) }\n}\nprint(x)\n", "x", 0, "y", "line"},
		{"the middle variable a compound target reads before its value declares its own", "x = 0\nif true {\n  x := 2\n  if true { x += (x := 1) }\n  print(x)\n}\nprint(x)\n", "x", 1, "y", "before its value declares"},
		{"a file variable a function's compound target may read before the enclosing function's own binding exists", "fn outer() {\n  fn inner() { if true { x += (x := 1) } }\n  inner()\n  x := 5\n}\nx = 2\nouter()\nprint(x)\n", "x", 4, "y", "before its value declares"},
		{"a hoisted fn that a compound target reads", "if true { x += (x := 1) }\nfn x() { 0 }\nprint(\"ok\")\n", "x", 2, "y", "before its value declares"},
		{"a hoisted record that a compound target reads", "if true { x += (x := 1) }\nrecord x(a)\nprint(\"ok\")\n", "x", 2, "y", "before its value declares"},
		{"a rename of a hoisted fn to the name a compound target reads", "if true { x += (x := 1) }\nfn w() { 0 }\nprint(\"ok\")\n", "w", 0, "x", "before its value declares"},
		{"a parameter that takes over a binding an earlier default assigns", "fn f(a = (b = 1), b = 0) { b }\nprint(f(b = 5))\n", "b", 1, "c", "earlier parameter's default"},
		{"a parameter that takes over a binding, from the default's assignment", "fn f(a = (b = 1), b = 0) { b }\nprint(f(b = 5))\n", "b", 0, "c", "earlier parameter's default"},
		{"a named argument that names no parameter yet", "fn f(a, b = 1) { [a, b] }\nprint(f(0, c = 5))\n", "b", 0, "c", "would name this one"},
		{"a named argument passed through a value that names no parameter yet", "fn f(a, b = 1) { [a, b] }\nfn h(x) { x(0, c = 5) }\nprint(h(f))\n", "b", 0, "c", "cannot identify"},
		{"a method row a nested function's .name call may reach before a block's fn is bound", "fn outer() {\n  fn inner() { [1, 2].first() }\n  print(inner())\n  fn first(xs) { 0 }\n  print(inner())\n}\nouter()\n", "first", 1, "last", "answers it until then"},
		{"a method row a function body's prefix call may reach before the binding exists", "fn f() { first([1, 2]) }\nprint(f())\nfirst = fn(xs) { 0 }\n", "first", 1, "last", "builtin 'first' answers it"},
		{"a builtin a function body's .name call may reach before the binding exists", "fn f() { (1).band(2) }\nprint(f())\nband = fn(x, y) { 0 }\n", "band", 1, "mask", "builtin 'band' answers it"},
		{"a field would be read in place of the fn", "record P(total)\nfn count(p) { 42 }\nprint(P(1).count)\n", "count", 0, "total", "a record field is named 'total'"},
		{"a field would be read in place of a fn called as a method", "record P(total)\nfn double(p) { 42 }\nprint(P(1).double)\n", "double", 0, "total", "record field"},
		{"a deferred defined() would start to find the binding", "fn f() { defined(y) }\nx = 1\nprint(f())\n", "x", 0, "y", "refers to"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renameFor(t, tc.text, tc.word, tc.n, tc.to)
			if err == "" {
				t.Fatalf("renamed to\n%s", got)
			}
			if !strings.Contains(err, tc.want) {
				t.Errorf("error %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestPrepareRename(t *testing.T) {
	text := "total = 1\nprint(total, len([1]))\n"
	line, char := spot(t, text, "total", 1)
	bline, bchar := spot(t, text, "len", 0)
	s := run(t,
		msg("initialize", 1, map[string]any{"capabilities": map[string]any{
			"textDocument": map[string]any{"rename": map[string]any{"prepareSupport": true}},
		}}),
		open(uri, text),
		at("textDocument/prepareRename", uri, 2, line, char),
		at("textDocument/prepareRename", uri, 3, bline, bchar),
		msg("exit", nil, nil),
	)
	var caps struct {
		Capabilities struct {
			RenameProvider     json.RawMessage `json:"renameProvider"`
			ReferencesProvider bool            `json:"referencesProvider"`
		} `json:"capabilities"`
	}
	into(t, s.reply(1)["result"], &caps)
	if got := string(caps.Capabilities.RenameProvider); got != `{"prepareProvider":true}` {
		t.Errorf("renameProvider = %s", got)
	}
	if !caps.Capabilities.ReferencesProvider {
		t.Error("referencesProvider is off")
	}
	var r prepareRenameResult
	into(t, s.reply(2)["result"], &r)
	if r.Placeholder != "total" || r.Range.Start != (position{1, 6}) || r.Range.End != (position{1, 11}) {
		t.Errorf("prepareRename = %+v", r)
	}
	if _, ok := s.reply(3)["error"]; !ok {
		t.Errorf("a builtin can be renamed: %s", s.reply(3)["result"])
	}
}

func TestRenameWithoutPrepareSupportIsPlain(t *testing.T) {
	s := run(t, msg("initialize", 1, map[string]any{}), msg("exit", nil, nil))
	var caps struct {
		Capabilities struct {
			RenameProvider json.RawMessage `json:"renameProvider"`
		} `json:"capabilities"`
	}
	into(t, s.reply(1)["result"], &caps)
	if got := string(caps.Capabilities.RenameProvider); got != "true" {
		t.Errorf("renameProvider = %s, want true", got)
	}
}

func TestRenameNamesTheVersion(t *testing.T) {
	text := "x = 1\nprint(x)\n"
	s := run(t,
		msg("initialize", 1, map[string]any{"capabilities": map[string]any{
			"workspace": map[string]any{"workspaceEdit": map[string]any{"documentChanges": true}},
		}}),
		open(uri, text),
		msg("textDocument/rename", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": 0, "character": 0},
			"newName":      "y",
		}),
		msg("exit", nil, nil),
	)
	var edit workspaceEdit
	into(t, s.reply(2)["result"], &edit)
	if len(edit.DocumentChanges) != 1 || edit.DocumentChanges[0].TextDocument.Version != 1 || len(edit.DocumentChanges[0].Edits) != 2 {
		t.Errorf("edit = %+v", edit)
	}
}

func TestReferencesAfterAByteOrderMark(t *testing.T) {
	text := "\ufeffx = 1\nprint(x)\n"
	// Just past the first x: the mark is one UTF-16 unit, the name another.
	s := run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		msg("textDocument/references", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": 0, "character": 2},
			"context":      map[string]any{"includeDeclaration": true},
		}),
		msg("exit", nil, nil),
	)
	var locs []location
	into(t, s.reply(2)["result"], &locs)
	if len(locs) != 2 {
		t.Fatalf("got %d references, want 2: %+v", len(locs), locs)
	}
	if got := locs[0].Range.Start; got.Line != 0 || got.Character != 1 {
		t.Errorf("the declaration starts at %+v, want line 0 character 1", got)
	}
	// Before the mark the cursor stands on no name.
	s = run(t,
		msg("initialize", 1, map[string]any{}),
		open(uri, text),
		msg("textDocument/references", 2, map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": 0, "character": 0},
			"context":      map[string]any{"includeDeclaration": true},
		}),
		msg("exit", nil, nil),
	)
	if got := string(s.reply(2)["result"]); got != "null" {
		t.Errorf("before the mark: %s, want null", got)
	}
}

// The three requests answer what they cannot do rather than guess: bad parameters are an
// error, a file the server does not hold has no references and nothing to prepare, a
// rename of it is refused, and so is a rename that would name a version the server
// does not know.
func TestReferenceAndRenameRequestsTheServerCannotAnswer(t *testing.T) {
	other := "file:///tmp/other.mzs"
	pos := func(u string) map[string]any {
		return map[string]any{"textDocument": map[string]any{"uri": u}, "position": map[string]any{"line": 0, "character": 0}}
	}
	withName := func(u string) map[string]any {
		p := pos(u)
		p["newName"] = "y"
		return p
	}
	s := run(t,
		msg("initialize", 1, map[string]any{
			"capabilities": map[string]any{
				"workspace": map[string]any{"workspaceEdit": map[string]any{"documentChanges": true}},
			},
		}),
		open(uri, "x = 1\nprint(x)\n"),
		msg("textDocument/references", 2, "not params"),
		msg("textDocument/prepareRename", 3, "not params"),
		msg("textDocument/rename", 4, "not params"),
		msg("textDocument/references", 5, pos(other)),
		msg("textDocument/prepareRename", 6, pos(other)),
		msg("textDocument/rename", 7, withName(other)),
		// A change the server cannot apply loses the text; a save with text brings it
		// back without the version the edits would have to name.
		msg("textDocument/didChange", nil, map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": "not a list",
		}),
		msg("textDocument/didSave", nil, map[string]any{"textDocument": map[string]any{"uri": uri}, "text": "x = 1\nprint(x)\n"}),
		msg("textDocument/rename", 8, withName(uri)),
		msg("textDocument/references", 9, pos(uri)),
		msg("exit", nil, nil),
	)
	for _, id := range []float64{2, 3, 4} {
		var e struct{ Code int }
		into(t, s.reply(id)["error"], &e)
		if e.Code != codeParseError {
			t.Errorf("request %v: error code %d, want %d", id, e.Code, codeParseError)
		}
	}
	for _, id := range []float64{5, 6} {
		if r := s.reply(id); string(r["result"]) != "null" {
			t.Errorf("request %v: got %s, want null", id, r["result"])
		}
	}
	for id, want := range map[float64]string{7: "does not have this file's text", 8: "which version"} {
		var e struct {
			Code    int
			Message string
		}
		into(t, s.reply(id)["error"], &e)
		if e.Code != codeRequestFailed || !strings.Contains(e.Message, want) {
			t.Errorf("request %v: error %d %q, want %d mentioning %q", id, e.Code, e.Message, codeRequestFailed, want)
		}
	}
	// References need no version: they are answered from the text the save brought,
	// without the declaration, which the request did not ask for.
	var locs []location
	into(t, s.reply(9)["result"], &locs)
	if len(locs) != 1 || locs[0].Range.Start.Line != 1 {
		t.Errorf("references after the save: got %+v, want the one on line 1", locs)
	}
}
