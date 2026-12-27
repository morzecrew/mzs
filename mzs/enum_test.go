package mzs

import (
	"context"
	"strings"
	"testing"

	"mzs/internal/ast"
)

// shapeDecl is the enum most rows below are written against (RFC 0005).
const shapeDecl = "enum Shape {\n  Circle(r)\n  Rect(w, h = w)\n  Empty\n}\n"

// TestEnums is what an enum declares: variants that are records in every respect of §7.8,
// and a name that answers `is`, a `match` arm and `.variants`.
func TestEnums(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"a variant is built by its constructor", `Circle(2).r`, "2"},
		{"a default fills a variant's field", `Rect(3).h`, "3"},
		{"a fieldless variant is built with parentheses", `type(Empty())`, "Empty"},
		{"and is an empty dict", `Empty().json`, "{}"},
		{"type names the variant", `type(Rect(1, 2))`, "Rect"},
		{"is answers the variant", `Circle(1).is("Circle")`, "true"},
		{"is answers the enum for every variant", `[Circle(1), Rect(1), Empty()].all { it.is("Shape") }`, "true"},
		{"and false for another variant's name", `Circle(1).is("Rect")`, "false"},
		{"and false for a plain dict", `{r: 1}.is("Shape")`, "false"},
		{"and false for another kind", `"circle".is("Shape")`, "false"},
		{"a variant is still a dict", `Circle(1).is("dict")`, "true"},
		{"equality ignores the label", `Circle(1) == {r: 1}`, "true"},
		{"JSON is the fields", `Rect(2, 3).json`, `{"w":2,"h":3}`},
		{"the enum prints as itself", `Shape.str`, "#<enum Shape>"},
		{"variants lists the names in order", `Shape.variants.json`, `["Circle","Rect","Empty"]`},
		{"variants is a fresh array each time", `a = Shape.variants; a.push("X"); Shape.variants.len`, "3"},
		{"an arm naming the enum matches any variant", `match Rect(1) { Circle -> "c"; Shape -> "shape" }`, "shape"},
		{"and only a variant of it", `d = {r: 1}; match d { Shape -> "shape"; else -> "no" }`, "no"},
		{"a bare variant arm asks the shape", `match Empty() { Circle -> 1; Rect -> 2; Empty -> 3 }`, "3"},
		{"several variants share an arm", `match Rect(1) { Circle, Rect -> "round or square"; Empty -> "none" }`, "round or square"},
		{"a record pattern binds a variant's fields", `match Circle(4) { Circle {r} -> r; Rect -> 0; Empty -> 0; Circle -> -1 }`, "4"},
		{"the declaration's value is the enum", `e = (enum Color { Red, Green }); e.variants.json`, `["Red","Green"]`},
		{"the enum is a value to pass around", `f = Shape; match Circle(1) { f -> "yes"; else -> "no" }`, "yes"},
		{"a variant is a record constructor to pass around", `f = Circle; f(5).r`, "5"},
		{"a variant may be named in the call form", `Rect(h = 2, w = 1).json`, `{"w":1,"h":2}`},
		{"commas and line breaks both separate variants", "enum Dir { N, S\n  E\n  W, }\nDir.variants.len", "4"},
		{"a variable may still be called enum", `enum = 2; enum + 1`, "3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := evStr(t, evInterp(), shapeDecl+tt.src); got != tt.want {
				t.Errorf("%s = %q, want %q", tt.src, got, tt.want)
			}
		})
	}
}

// TestEnumHoisting is §8.2 for enums: a top-level enum and its variants are bound before
// the first statement runs; one an `export` wraps is not, like everything `export` wraps.
func TestEnumHoisting(t *testing.T) {
	t.Parallel()
	got := evStr(t, evInterp(), "first = Circle(1)\nnames = Shape.variants\n"+shapeDecl+"\"${type(first)} ${first.is(\"Shape\")} ${names.len}\"")
	if got != "Circle true 3" {
		t.Errorf("a use above the declaration = %q, want %q", got, "Circle true 3")
	}
	e := evErr(t, evInterp(), "Red()\nexport enum Color { Red }", nil)
	if e.Kind != ErrKindName {
		t.Errorf("an exported enum used above it raised %s: %s, want a name error", e.Kind, e.Msg)
	}
	// An enum in a function body is bound when its statement runs, as a record is.
	if got := evStr(t, evInterp(), "fn f() { enum In { A(x), B }\n match A(1) { A -> In.variants.len; B -> 0 } }\nf()"); got != "2" {
		t.Errorf("an enum in a function body = %q, want %q", got, "2")
	}
}

// TestEnumCoverage is the checked match of RFC 0005: arms that all name variants of one
// enum, with a subject and no `else`, must cover every variant with a bare, unguarded arm.
func TestEnumCoverage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  string
		want string // the error, or "" for a match that compiles
	}{
		{"a missing variant is an error", `fn f(s) { match s { Circle -> 1; Rect -> 2 } }`,
			"7:11: syntax: match over Shape does not cover Empty: add an arm, or 'else ->' to say the rest is deliberate"},
		{"every missing variant is named", `fn f(s) { match s { Rect -> 2 } }`, "does not cover Circle, Empty"},
		{"a record pattern does not cover its variant", `fn f(s) { match s { Circle {r} -> r; Rect -> 2; Empty -> 0 } }`, "does not cover Circle"},
		{"nor does an all-binder one", `fn f(s) { match s { Rect {w, h} -> w; Circle -> 1; Empty -> 0 } }`, "does not cover Rect"},
		{"a guarded arm does not cover its variant", `fn f(s) { match s { Circle if s.r > 0 -> 1; Rect -> 2; Empty -> 0 } }`, "does not cover Circle"},
		{"a guarded enum arm covers nothing", `fn f(s) { match s { Shape if true -> 1 } }`, "does not cover Circle, Rect, Empty"},
		{"a bare arm after the pattern covers it", `fn f(s) { match s { Circle {r} -> r; Circle -> 0; Rect -> 2; Empty -> 0 } }`, ""},
		{"an arm naming the enum covers the rest", `fn f(s) { match s { Circle -> 1; Shape -> 2 } }`, ""},
		{"else makes the match unchecked", `fn f(s) { match s { Circle -> 1; else -> 2 } }`, ""},
		{"a literal arm makes it unchecked", `fn f(s) { match s { Circle -> 1; "x" -> 2 } }`, ""},
		{"an in arm makes it unchecked", `fn f(s) { match s { Circle -> 1; in [1] -> 2 } }`, ""},
		{"a plain dict pattern makes it unchecked", `fn f(s) { match s { Circle -> 1; {w} -> w } }`, ""},
		{"an array pattern makes it unchecked", `fn f(s) { match s { Circle -> 1; [a] -> a } }`, ""},
		{"two enums make it unchecked", "enum Color { Red, Green }\nfn f(s) { match s { Circle -> 1; Red -> 2 } }", ""},
		{"a plain record makes it unchecked", "record P(x)\nfn f(s) { match s { Circle -> 1; P -> 2 } }", ""},
		{"a subject-less match is unchecked", `fn f(s) { match { s.is("Circle") -> 1 } }`, ""},
		{"a local that shadows a variant makes it unchecked", `fn f(s) { Circle := 1; match s { Circle -> 1; Rect -> 2 } }`, ""},
		{"a local that shadows a variant no arm names makes it unchecked", `fn f(s) { Circle := 1; match s { Rect -> 1; Empty -> 2 } }`, ""},
		{"a local that shadows the enum makes it unchecked", `fn f(s) { Shape := 1; match s { Circle -> 1; Shape -> 2 } }`, ""},
		{"a variant declared twice in a scope makes it unchecked", "enum Two { Circle(x), Rect }\nfn f(s) { match s { Circle -> 1; Rect -> 2 } }", ""},
		{"an enum declared twice in a scope makes it unchecked", "fn f(s) {\n  enum A { X }\n  enum A { Y }\n  match s { X -> 1; A -> 2 }\n}", ""},
		{"a record replacing the enum makes it unchecked", "record Shape(x)\nfn f(s) { match s { Shape -> 1 } }", ""},
		{"an enum replacing a record of its name makes it unchecked", "fn f(s) { match s { Two -> 1 } }\nrecord Two(x)\nenum Two { X }", ""},
		{"a fn replacing a variant makes it unchecked", "fn f(s) { match s { Circle -> 1; Rect -> 2 } }\nfn Circle() { 1 }", ""},
		{"a fn replacing the enum makes it unchecked", "fn Shape() { 1 }\nfn f(s) { match s { Shape -> 1 } }", ""},
		{"a later body's declaration of a variant makes it unchecked", "fn f(s) { match s { Circle -> 1 } }\nfn h() { fn Rect() { 0 } }", ""},
		{"a nested fn replacing a variant makes it unchecked", "fn f(s) {\n  enum In { A, B }\n  fn A() { 1 }\n  match s { B -> 1 }\n}", ""},
		{"an enum replacing a variant makes it unchecked", "enum Circle { Round }\nfn f(s) { match s { Rect -> 1; Empty -> 2 } }\nfn g(s) { match s { Circle -> 1 } }", ""},
		{"a nested enum is checked in its scope", "fn f(s) {\n  enum In { A, B }\n  match s { A -> 1 }\n}", "9:3: syntax: match over In does not cover B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := evInterp().Compile("t.mzs", shapeDecl+"\n"+tt.src)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("Compile: %v, want no error", err)
			case tt.want != "" && err == nil:
				t.Errorf("Compile succeeded, want %q", tt.want)
			case tt.want != "" && !strings.Contains(err.Error(), tt.want):
				t.Errorf("Compile: %v, want %q", err, tt.want)
			}
		})
	}
}

// TestEnumCheckedMatchRaises is the run-time half: a checked match no arm takes raises,
// because its arms claimed to be every variant, and an unchecked one is nil as ever.
func TestEnumCheckedMatchRaises(t *testing.T) {
	t.Parallel()
	const fn = "enum Color { Red, Green }\nfn f(s) { match s { Circle -> 1; Rect -> 2; Empty -> 3 } }\n"
	for _, tt := range []struct{ arg, want string }{
		{`"circle"`, "match over Shape got string"},
		{`{r: 1}`, "match over Shape got dict"},
		{`nil`, "match over Shape got nil"},
		{`Red()`, "match over Shape got Color.Red"},
	} {
		e := evErr(t, evInterp(), shapeDecl+fn+"f("+tt.arg+")", nil)
		if e.Kind != ErrKindType || e.Msg != tt.want {
			t.Errorf("f(%s) raised %s: %s, want type: %s", tt.arg, e.Kind, e.Msg, tt.want)
		}
		if e.Line != 7 || e.Col != 11 {
			t.Errorf("f(%s) raised at %d:%d, want the match at 7:11", tt.arg, e.Line, e.Col)
		}
	}
	// A record of a variant's name declared anywhere else in the file is not that
	// variant, and it makes the match an ordinary one: no arm takes it, and it is nil.
	src := shapeDecl + "fn f(s) { match s { Circle -> 1; Rect -> 2; Empty -> 3 } }\nfn g() { Circle := 0; record Circle(r); Circle(1) }\nf(g())"
	if got := evOK(t, evInterp(), src, nil); !got.IsNil() {
		t.Errorf("a look-alike record = %s, want nil", got.Inspect())
	}
	// A name another declaration replaced is an ordinary match's arm again, at the top
	// level and in a block, in either order, whatever replaced it.
	for _, src := range []string{
		"enum Shape { A, B }\nrecord Shape(x)\nmatch A() { Shape -> 1 }",
		"fn g() {\n  enum In { A }\n  record In(x)\n  match A() { In -> 1 }\n}\ng()",
		// A body that runs before the match replaces a variant, though compiled after it.
		"enum E { A, B }\nfn f(s) { match s { A -> 1; B -> 2 } }\nfn replace() { fn A() { 0 } }\nreplace()\nf(\"x\")",
		"enum E { A, B }\nfn f(s) { match s { A -> 1; B -> 2 } }\nfn replace() { record B(y) }\nreplace()\nf(\"x\")",
		"enum E { A, B }\nfn f(s) { match s { E -> 1 } }\nfn replace() { fn E() { 0 } }\nreplace()\nf(\"x\")",
		"fn g() {\n  record In(x)\n  enum In { A }\n  match 5 { In -> 1 }\n}\ng()",
		"fn g() {\n  fn In() { 1 }\n  enum In { A }\n  match 5 { In -> 1 }\n}\ng()",
	} {
		if got := evOK(t, evInterp(), src, nil); !got.IsNil() {
			t.Errorf("%q = %s, want nil: a replaced enum does not check the match", src, got.Inspect())
		}
	}
	if got := evStr(t, evInterp(), shapeDecl+`match "x" { Circle -> 1; else -> 2 }`); got != "2" {
		t.Errorf("an unchecked match = %q, want %q", got, "2")
	}
	if got := evOK(t, evInterp(), shapeDecl+`match "x" { Circle -> 1; "y" -> 2 }`, nil); !got.IsNil() {
		t.Errorf("an unchecked match with no arm firing = %s, want nil", got.Inspect())
	}
}

// TestEnumDiagnostics pins what an enum refuses.
func TestEnumDiagnostics(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"a variant twice", `enum Shape { A, A }`, "1:17: syntax: enum Shape names the variant 'A' twice"},
		{"a variant of the enum's name", `enum Shape { Shape(r) }`, "1:14: syntax: enum Shape cannot have a variant of its own name"},
		{"no variants", `enum Shape { }`, "1:6: syntax: enum Shape has no variants"},
		{"a rest field", `enum Shape { A(*r) }`, "syntax: a record has no rest field"},
		{"a field twice", `enum Shape { A(x, x) }`, "syntax: record A names the field 'x' twice"},
		{"no separator", `enum Shape { A(x) B }`, "1:19: syntax: expected ',' or a new line after variant A, found"},
		{"not a name", `enum Shape { 1 }`, "1:14: syntax: expected a variant name in enum Shape, found"},
		{"calling the enum", shapeDecl + `Shape(1)`, "6:1: type: Shape is an enum, not a constructor: build one of its variants (Circle, Rect, Empty)"},
		{"assigning to the enum", shapeDecl + `Shape = 1`, "6:1: syntax: cannot assign to enum 'Shape' (declared at 1:6)"},
		{"assigning to a variant", shapeDecl + `Circle = 1`, "6:1: syntax: cannot assign to record 'Circle' (declared at 2:3)"},
		{"variants takes no arguments", shapeDecl + `Shape.variants(1)`, "argument: 'variants' of Shape takes no arguments, got 1"},
		{"variants takes no named arguments", shapeDecl + `Shape.variants(x = 1)`, "variants"},
		{"a method the enum does not have", shapeDecl + `Shape.cases`, "undefined method 'cases'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := evInterp().Eval(context.Background(), tt.src, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Eval(%q) = %v, want an error containing %q", tt.src, err, tt.want)
			}
		})
	}
}

// TestEnumTypeIsOnePerDeclaration is TestRecordTypeIsOnePerDeclaration for enums: a tree
// the compile pass never saw still gets one identity per declaration for the whole Run,
// and the variants it lists are the types their constructors build.
func TestEnumTypeIsOnePerDeclaration(t *testing.T) {
	t.Parallel()
	rs := newRunState(evInterp(), context.Background(), "t", nil)
	v := &ast.RecordDecl{Name: "A", Fields: []ast.Param{{Name: "x"}}}
	n := &ast.EnumDecl{Name: "E", Variants: []*ast.RecordDecl{v}}
	v.Enum = n

	first := rs.enumTypeFor(n)
	if second := rs.enumTypeFor(n); second != first {
		t.Fatalf("enumTypeFor gave two identities for one declaration: %p and %p", first, second)
	}
	if n.Type != nil {
		t.Errorf("enumTypeFor wrote %v onto the node; a *Program is shared by concurrent Runs", n.Type)
	}
	if rt := rs.recordTypeFor(v); first.Variants[0] != rt || rt.Enum != first {
		t.Errorf("the enum's variant is not the type its constructor builds")
	}
}

// TestEnumAcrossModules is an enum a module exports: the importer builds its variants,
// matches on them and on the enum, and reads `.variants`, with the compile pass reading
// the module or not.
func TestEnumAcrossModules(t *testing.T) {
	t.Parallel()
	const lib = "export enum Shape { Circle(r), Empty }\nenum Hidden { H(z) }\nexport H\nexport fn area(s) { match s { Circle -> 3 * s.r ** 2; Empty -> 0 } }\n"
	files := map[string]string{"shapes": lib}
	// A field or `.variants` read off an imported shape needs the compile pass to read the
	// module, as for any record (RFC 0003); the rest works either way.
	for _, tc := range []struct {
		src, want string
		fields    bool
	}{
		{`include shapes from "shapes"; shapes.area(shapes.Circle(2))`, "12", false},
		{`include shapes from "shapes"; s = shapes.Shape; [s.str, type(shapes.Empty()), shapes.Empty().is("Shape")]`, `["#<enum Shape>","Empty",true]`, false},
		{`include shapes from "shapes"; match shapes.Empty() { shapes.Shape -> "shape"; else -> "no" }`, `"shape"`, false},
		{`include shapes from "shapes"; shapes.Shape(x = 1)`, "", false},
		{`include shapes from "shapes"; shapes.Shape.variants`, `["Circle","Empty"]`, true},
		// An imported enum answers `.variants` ahead of a function, as one declared here does.
		{`include shapes from "shapes"; fn variants(x) { 123 }; [shapes.Shape.variants, variants(shapes.Shape)]`, `[["Circle","Empty"],123]`, true},
		{`include shapes from "shapes"; c = shapes.Circle(1); [c.r, c.is("Shape"), type(c)]`, `[1,true,"Circle"]`, true},
		{`include shapes from "shapes"; match shapes.Circle(5) { shapes.Circle {r} -> r; else -> 0 }`, "5", true},
		{`include shapes from "shapes"; shapes.H(7).z`, "7", true},
	} {
		for _, compileIncludes := range []bool{false, true} {
			if tc.fields && !compileIncludes {
				continue
			}
			v, err := importEval(t, compileIncludes, files, tc.src)
			if tc.want == "" {
				if err == nil {
					t.Errorf("compileIncludes=%v %s = %s, want an error", compileIncludes, tc.src, v.Inspect())
				}
				continue
			}
			if err != nil {
				t.Errorf("compileIncludes=%v %s: %v", compileIncludes, tc.src, err)
				continue
			}
			if got := v.Inspect(); got != tc.want {
				t.Errorf("compileIncludes=%v %s = %s, want %s", compileIncludes, tc.src, got, tc.want)
			}
		}
	}
	// The exports the compile pass reads list the variants as records, and the enum.
	recs, enums, err := readExports(func(from, path string) (string, string, error) { return path, lib, nil }, "", "shapes")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recs["Circle"], ","); got != "r" || len(recs["Empty"]) != 0 || strings.Join(recs["H"], ",") != "z" {
		t.Errorf("readExports records = %v", recs)
	}
	if strings.Join(enums, ",") != "Shape" {
		t.Errorf("readExports enums = %v, want [Shape]", enums)
	}
}

// The last declaration of a name is what a module exports under it: a record or a fn
// that replaces an enum is no enum to an importer, and an enum that replaces a record has
// no fields.
func TestReadExportsFollowsTheLastDeclaration(t *testing.T) {
	for _, tc := range []struct{ src, enums, recs string }{
		{"enum E { A }\nrecord E(x)\nexport E\n", "", "x"},
		{"enum E { A }\nfn E() { 1 }\nexport E\n", "", ""},
		{"record E(x)\nenum E { A }\nexport E\n", "E", ""},
		{"enum X { E(x) }\nfn E(cb) { cb(7) }\nexport E\n", "", ""},
		{"record E(x)\nexport fn E() { 1 }\n", "", ""},
	} {
		recs, enums, err := readExports(func(from, path string) (string, string, error) { return path, tc.src, nil }, "", "m")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(enums, ","); got != tc.enums {
			t.Errorf("%q: enums = %q, want %q", tc.src, got, tc.enums)
		}
		if got := strings.Join(recs["E"], ","); got != tc.recs {
			t.Errorf("%q: fields of E = %q, want %q", tc.src, got, tc.recs)
		}
	}
}

// A second enum of one name replaces the first, warned about as any declaration is that
// writes a declared name again (RFC 0004).
func TestEnumRedeclarationIsWarned(t *testing.T) {
	t.Parallel()
	prog, err := evInterp().Compile("t.mzs", "enum E { A }\nenum E { B }\nE.variants")
	if err != nil {
		t.Fatal(err)
	}
	ws := prog.Warnings()
	if len(ws) != 1 || ws[0].Msg != "'E' is an enum declared at 1:6; this enum replaces it" {
		t.Errorf("warnings = %+v, want the one assign-to-declaration warning", ws)
	}
}

// `.variants` is the enum's own answer: a function the program declares under that name
// does not take it, while `variants(E)` still calls that function. The array it builds is
// held to Options.MaxCollection like any other.
func TestEnumVariantsPrecedenceAndLimit(t *testing.T) {
	src := "enum E { A, B }\nfn variants(x) { 123 }\n[E.variants, variants(E)]"
	if got := evOK(t, evInterp(), src, nil).Inspect(); got != `[["A","B"],123]` {
		t.Errorf("E.variants beside fn variants = %s, want [[\"A\",\"B\"],123]", got)
	}
	_, err := New(Options{MaxCollection: 2}).Eval(context.Background(), "enum E { A, B, C }\nE.variants", nil)
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("three variants under MaxCollection 2: err = %v, want a limit error", err)
	}
	if _, err := New(Options{MaxCollection: 3}).Eval(context.Background(), "enum E { A, B, C }\nE.variants", nil); err != nil {
		t.Errorf("three variants under MaxCollection 3: %v", err)
	}
}

// A method call compiled before an `export enum` or `export record` reaches its
// constructor at run time, as the prefix call does (§8.7): neither hoists.
func TestExportedConstructorsAnswerMethodCalls(t *testing.T) {
	for _, src := range []string{
		"fn f(x) { x.len }\nexport enum E { len(n) }\nf([1, 2]).n",
		"fn f(x) { x.len }\nexport record len(n)\nf([1, 2]).n",
	} {
		if got := evOK(t, evInterp(), src, nil).Inspect(); got != "[1,2]" {
			t.Errorf("%q = %s, want [1,2]: x.len reaches the constructor as len(x) does", src, got)
		}
	}
}

// Only an enum takes `.variants` from a function: on a record of another module with a
// field of that name the call stays the function's, warned about, as where no enum is in
// sight (RFC 0003) — an enum elsewhere in the unit changes nothing.
func TestEnumVariantsLeavesARecordFieldToTheFunction(t *testing.T) {
	files := map[string]string{"m": "export record R(variants)\n"}
	for _, code := range []string{
		`include m from "m"; fn variants(x) { 123 }; m.R(5).variants`,
		`include m from "m"; enum E { A }; fn variants(x) { 123 }; [m.R(5).variants, E.variants]`,
	} {
		in, _ := importInterp(true, files)
		prog, err := in.Compile("main", code)
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if w := prog.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "'variants' is also a field of m.R; this calls the function") {
			t.Errorf("%s: warnings = %v, want the overlap", code, w)
		}
		v, err := in.Eval(context.Background(), code, nil)
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := v.Inspect(); got != "123" && got != `[123,["A"]]` {
			t.Errorf("%s = %s, want the function's 123", code, got)
		}
	}
}

// What a guard binds is bound when the arms after it are tried, so a guard that writes a
// variant's name leaves the match unchecked: no arm firing is nil, not an error.
func TestEnumGuardBindingLeavesMatchUnchecked(t *testing.T) {
	src := "enum E { A, B }\nfn f(s) {\n  match s {\n    A if (A := false) -> 1\n    A -> 2\n    B -> 3\n  }\n}\nf(A())"
	if got := evOK(t, evInterp(), src, nil).Inspect(); got != "nil" {
		t.Errorf("guard binding A: %s, want nil", got)
	}
	src = "enum E { A, B }\nfn f(s) {\n  match s {\n    A if ([A] := [false]; false) -> 1\n    A -> 2\n    B -> 3\n  }\n}\nf(A())"
	if got := evOK(t, evInterp(), src, nil).Inspect(); got != "nil" {
		t.Errorf("guard destructuring into A: %s, want nil", got)
	}
	src = "enum E { A, B }\nfn f(s) {\n  match s {\n    A if (x := false) -> 1\n    B -> 3\n  }\n}\nf(A())"
	if _, err := evInterp().Compile("t.mzs", src); err == nil || !strings.Contains(err.Error(), "does not cover A") {
		t.Errorf("guard binding another name: err = %v, want the coverage error", err)
	}
}

// With an enum in sight, a receiver that is not an enum gets `.variants` exactly as it
// would without one: a binding that is not a function is still refused, and `?.` still
// reads the record's own field (RFC 0003). An enum a module exports is recognised as one,
// so it raises no overlap warning and StrictWarnings accepts it.
func TestEnumVariantsChangesNothingElse(t *testing.T) {
	files := map[string]string{"m": "export enum E { A }\nexport record R(variants)\n"}
	if _, err := importEval(t, true, files, `include m from "m"; variants = 0; m.R(5).variants`); err == nil || !strings.Contains(err.Error(), "not a function") {
		t.Errorf("a non-function binding: err = %v, want 'not a function'", err)
	}
	v, err := importEval(t, true, files, `include m from "m"; fn variants(x) { 123 }; m.R(5)?.variants`)
	if err != nil || v.Inspect() != "5" {
		t.Errorf("?.variants on a record: %v, %v; want the field 5", v, err)
	}
	code := `include m from "m"; fn variants(x) { 123 }; [m.E.variants, variants(m.E)]`
	in, _ := importInterp(true, files)
	in.opts.StrictWarnings = true
	prog, err := in.Compile("main", code)
	if err != nil {
		t.Fatalf("m.E.variants under StrictWarnings: %v", err)
	}
	if w := prog.Warnings(); len(w) != 0 {
		t.Errorf("m.E.variants: warnings = %v, want none", w)
	}
	for _, src := range []string{`enum E { A }; fn variants(x, y) { 123 }; E.variants(1)`, `enum E { A }; fn variants(x, y = 0) { 123 }; E.variants(y = 1)`} {
		if _, err := evInterp().Eval(context.Background(), src, nil); err == nil || !strings.Contains(err.Error(), "argument: ") {
			t.Errorf("%s: err = %v, want the enum's refusal", src, err)
		}
	}
	if v, err := in.Eval(context.Background(), code, nil); err != nil || v.Inspect() != `[["A"],123]` {
		t.Errorf("m.E.variants beside fn variants = %v, %v; want [[\"A\"],123]", v, err)
	}
}

// The exemption from the overlap warning is the enum's own `.variants`: any other name on
// an enum receiver still calls the function, and still warns that it does.
func TestEnumReceiverKeepsOtherOverlapWarnings(t *testing.T) {
	files := map[string]string{"m": "export record R(amount)\n"}
	in, _ := importInterp(true, files)
	prog, err := in.Compile("main", `include m from "m"; enum E { A }; fn amount(x) { 123 }; E.amount`)
	if err != nil {
		t.Fatal(err)
	}
	if w := prog.Warnings(); len(w) != 1 || !strings.Contains(w[0].Msg, "'amount' is also a field of m.R") {
		t.Errorf("warnings = %v, want the overlap warning for amount", w)
	}
}
