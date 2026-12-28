package doccomment

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	src := `# an ordinary comment
## Total of a cart.
##
## Raises kind "billing" when currencies are mixed.
export fn total(items, cur = "USD", *rest) { items.len }

fn helper(x) { x } # not a doc comment

## A sum of money.
record Money(amount, cur = "USD")

## The retry budget.
RETRIES = 3

undocumented = 1

export LIMIT = 10

### a banner, not documentation
fn bannered() { 0 }

## Separated by a blank line.

fn detached() { 0 }

fn later() { 0 }
## Exports later.
export later

## Starts a task.
async fn job() { 1 }

## Counts.
counter = 0
## Not a declaration.
counter += 1

fn multi(d = {
  a: 1,
}) { d }
`
	items, err := Parse("t.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Name: "total", Kind: KindFn, Sig: `fn total(items, cur = "USD", *rest)`, Doc: "Total of a cart.\n\nRaises kind \"billing\" when currencies are mixed.", Exported: true, Line: 5},
		{Name: "helper", Kind: KindFn, Sig: "fn helper(x)", Line: 7},
		{Name: "Money", Kind: KindRecord, Sig: `record Money(amount, cur = "USD")`, Doc: "A sum of money.", Line: 10},
		{Name: "RETRIES", Kind: KindValue, Sig: "RETRIES", Doc: "The retry budget.", Line: 13},
		{Name: "LIMIT", Kind: KindValue, Sig: "LIMIT", Exported: true, Line: 17},
		{Name: "bannered", Kind: KindFn, Sig: "fn bannered()", Line: 20},
		{Name: "detached", Kind: KindFn, Sig: "fn detached()", Line: 24},
		{Name: "later", Kind: KindFn, Sig: "fn later()", Doc: "Exports later.", Exported: true, Line: 26},
		{Name: "job", Kind: KindFn, Sig: "async fn job()", Doc: "Starts a task.", Line: 31},
		{Name: "counter", Kind: KindValue, Sig: "counter", Doc: "Counts.", Line: 34},
		{Name: "multi", Kind: KindFn, Sig: "fn multi(d = …)", Line: 38},
	}
	if !reflect.DeepEqual(items, want) {
		for i := range max(len(items), len(want)) {
			var got, exp Item
			if i < len(items) {
				got = items[i]
			}
			if i < len(want) {
				exp = want[i]
			}
			if got != exp {
				t.Errorf("item %d:\n got %+v\nwant %+v", i, got, exp)
			}
		}
	}
	if s := want[0].Summary(); s != "Total of a cart." {
		t.Errorf("Summary = %q", s)
	}
}

func TestParseReportsTheSyntaxError(t *testing.T) {
	if _, err := Parse("t.mzs", "fn f( {"); err == nil {
		t.Fatal("want an error for a file that does not parse")
	}
	if _, err := Parse("t.mzs", "x = \"open"); err == nil {
		t.Fatal("want an error for a file that does not lex")
	}
}

// A `fn` is hoisted, so `export name` may stand above it and carry its comment; a
// destructuring assignment documents every name it binds, except `_`.
func TestExportFirstAndDestructuring(t *testing.T) {
	src := "## Adds.\nexport add\n\nfn add(a, b) { a + b }\n\n## A pair.\nlo, _, *rest = [1, 2, 3]\n\n## Own doc wins.\nexport sub\n## Its own.\nfn sub(a, b) { a - b }\n"
	items, err := Parse("t.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Name: "add", Kind: KindFn, Sig: "fn add(a, b)", Doc: "Adds.", Exported: true, Line: 4},
		{Name: "lo", Kind: KindValue, Sig: "lo", Doc: "A pair.", Line: 7},
		{Name: "rest", Kind: KindValue, Sig: "rest", Doc: "A pair.", Line: 7},
		{Name: "sub", Kind: KindFn, Sig: "fn sub(a, b)", Doc: "Its own.", Exported: true, Line: 12},
	}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items =\n%+v\nwant\n%+v", items, want)
	}
}

// The text goes out as it came in: two trailing spaces are a Markdown hard break.
func TestDocTextKeepsTrailingSpaces(t *testing.T) {
	items, err := Parse("t.mzs", "## First.  \n## Second.\nfn f() { 1 }\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := "First.  \nSecond."; len(items) != 1 || items[0].Doc != want {
		t.Errorf("items = %+v, want one with doc %q", items, want)
	}
}

// A reassignment declares nothing: its comment is about that statement, and the name's
// first binding is the one that is listed, or not.
func TestReassignmentDeclaresNothing(t *testing.T) {
	src := "export x = 1\n## Updated value.\nx = 2\ny = 1\n## Updated y.\ny = 2\n## Z.\nz = 1\n## Not z.\nz = 2\n"
	items, err := Parse("t.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Name: "x", Kind: KindValue, Sig: "x", Exported: true, Line: 1},
		{Name: "z", Kind: KindValue, Sig: "z", Doc: "Z.", Line: 8},
	}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items =\n%+v\nwant\n%+v", items, want)
	}
}

// A const is documented like any binding (RFC 0004): every name it binds, with the
// comment above it, and behind `export` each is an export.
func TestConstIsDocumented(t *testing.T) {
	src := "## The rate.\nconst rate = 0.2\nexport const lo, *rest = [1, 2]\n## Ends.\nexport const {a, **more} = {a: 1}\nconst quiet = 0\n"
	items, err := Parse("t.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Name: "rate", Kind: KindValue, Sig: "const rate", Doc: "The rate.", Line: 2},
		{Name: "lo", Kind: KindValue, Sig: "const lo", Exported: true, Line: 3},
		{Name: "rest", Kind: KindValue, Sig: "const rest", Exported: true, Line: 3},
		{Name: "a", Kind: KindValue, Sig: "const a", Doc: "Ends.", Exported: true, Line: 5},
		{Name: "more", Kind: KindValue, Sig: "const more", Doc: "Ends.", Exported: true, Line: 5},
	}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items =\n%+v\nwant\n%+v", items, want)
	}
}

// A signature shows each parameter's contract (RFC 0010), which is what hover and `mzs
// doc` read.
func TestSignaturesShowContracts(t *testing.T) {
	items, err := Parse("t.mzs", "fn pay(amount: int, to: string? = nil, *rest: number) { amount }\nrecord Money(amount: int, cur = \"USD\")\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"fn pay(amount: int, to: string? = nil, *rest: number)", `record Money(amount: int, cur = "USD")`}
	if len(items) != 2 || items[0].Sig != want[0] || items[1].Sig != want[1] {
		t.Errorf("items = %+v, want signatures %q", items, want)
	}
}

// An enum is documented as itself and then as its variants (RFC 0005): each variant by the
// comment above its own line, and none by the enum's when it shares the enum's line.
func TestEnumIsDocumented(t *testing.T) {
	src := "## Shapes.\nenum Shape {\n  ## Round.\n  Circle(r)\n  Rect(w, h = w)\n}\n## Colours.\nexport enum Color { Red, Green }\n"
	items, err := Parse("t.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	want := []Item{
		{Name: "Shape", Kind: KindEnum, Sig: "enum Shape { Circle(r), Rect(w, h = w) }", Doc: "Shapes.", Line: 2},
		{Name: "Circle", Kind: KindVariant, Sig: "Circle(r)", Doc: "Round.", Line: 4},
		{Name: "Rect", Kind: KindVariant, Sig: "Rect(w, h = w)", Line: 5},
		{Name: "Color", Kind: KindEnum, Sig: "enum Color { Red, Green }", Doc: "Colours.", Exported: true, Line: 8},
		{Name: "Red", Kind: KindVariant, Sig: "Red()", Exported: true, Line: 8},
		{Name: "Green", Kind: KindVariant, Sig: "Green()", Exported: true, Line: 8},
	}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items =\n%+v\nwant\n%+v", items, want)
	}
}

// Two variants on one line share the comment above it only in the sense that it sits above
// the first: the second has no line of its own to be documented from.
func TestVariantsSharingALine(t *testing.T) {
	items, err := Parse("t.mzs", "enum Shape {\n  ## Round.\n  Circle(r), Rect(w)\n}\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[1].Doc != "Round." || items[2].Doc != "" {
		t.Errorf("items = %+v, want Circle documented and Rect not", items)
	}
}

// The lexer drops a byte-order mark before it counts offsets, so the defaults a signature
// quotes are read from the text without it.
func TestSignaturesAfterAByteOrderMark(t *testing.T) {
	items, err := Parse("t.mzs", "\ufeffenum E { V(x=42) }\nfn f(a = 1) { a }\n")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.Sig)
	}
	if want := "enum E { V(x = 42) }|V(x = 42)|fn f(a = 1)"; strings.Join(got, "|") != want {
		t.Errorf("signatures = %q, want %q", strings.Join(got, "|"), want)
	}
}
