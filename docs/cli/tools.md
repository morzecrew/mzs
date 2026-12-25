# `mzs fmt`, `mzs test`, `mzs lsp`, `mzs doc`

Four subcommands that do not run a program: one formats source, one runs the tests written
in mzs, one answers an editor, one prints what a file says about itself. They are words rather than flags for that reason, and they
are matched as a bare first argument — a script of your own is never shadowed, because a
file is `fmt.mzs` and not `fmt`.

## `mzs fmt`

One spelling of a program, chosen by the tool so that nobody has to choose it in review.

```sh
mzs fmt a.mzs             # print the formatted text
mzs fmt -w src/           # write it back to every .mzs file under src/
mzs fmt -l .              # name the files that are not already formatted
mzs fmt < a.mzs           # a filter: stdin to stdout, for format-on-save
```

| Flag | Meaning |
|---|---|
| `-w, --write` | write the result back to each file instead of printing it |
| `-l, --list` | print the name of each file that is not already formatted |
| `-h, --help` | the usage text |

A path that is a directory is walked for `.mzs` files, in a stable order, skipping dot
directories. A path that is a file is formatted whatever it is called: the person typing it
has already decided.

### What it decides

Four spaces per level. Spaces around every binary operator. One space after a comma and
none before it. A collection, an argument list or a method chain that does not fit inside
**96 columns** breaks — the chain by its dots, everything else one element to a line:

```ruby
report = orders.filter { it["total"] > 1000 }
    .group_by { it["user"] }
    .map { (user, rows) -> {user: user, total: rows.sum { it["total"] }} }
    .sort_by { -it["total"] }
```

There is nothing to configure, for the reason `gofmt` has nothing: a formatter with a knob
is a formatter you argue about.

### What it leaves alone

* **The text of a literal**, which is copied from the source. `0xff` does not become `255`,
  `1.50` does not become `1.5`, and `'raw \n string'` gains no escapes.
* **A body written across lines.** `fn f(a) { a }` keeps its line, and a body opened onto
  several keeps its shape. The formatter breaks a brace that has grown too long for one line
  and never closes one the author opened: where a program is cut into steps is a claim about
  the program, not about spacing.
* **A statement whose text includes a heredoc**, which is moved sideways with the code
  around it and otherwise reproduced as written. The body's lines are the program's data,
  and re-flowing data is not formatting.
* **Parentheses**, which say what the author meant to say.

The one spelling it does not keep is the arrow function: `(a, b) -> { a + b }` and
`fn(a, b) { a + b }` are the same node in the tree, so both come out as the second. It is
the only place where two ways of writing a thing reach the formatter as one.
* **Comments**, which keep the line they were written on, or the line above the statement
  they were written above. Nothing is ever re-wrapped, and a blank line the author left
  survives as exactly one blank line. A comment inside a bracket keeps its place as well —
  the broken form gives every element a line and adds one before the closing bracket — and
  a comment written where the output has no line for it, between an operator and its
  operand for one, is written out at the next place that does. It moves; it is never
  dropped.

The one thing it normalises without being asked is the line ending: the output is `\n`
throughout, heredoc bodies included. The lexer drops a carriage return either way, so the
text a program holds is the same before and after.

### It refuses rather than rewrites

Every run reparses its own output and compares the tree *and* the comment text with what it
started from. A mismatch leaves the file alone and says so:

```
mzs fmt: formatting a.mzs would change the program (this is a bug in mzs fmt)
```

A file that does not parse is reported and skipped, and `mzs fmt` over a directory keeps
going: everything it has to say about every file, rather than a stop at the first typo.

Exit codes: `0` ok, `1` a file that could not be read, parsed or written, `2` usage.

## `mzs test`

Finds the `*_test.mzs` files, runs each one, and answers with a status.

```sh
mzs test                  # every *_test.mzs under the working directory
mzs test lib/             # …under one directory
mzs test money_test.mzs   # one file, whatever it is called
```

A test file names its cases with the [`test`](../modules/test.md) module:

```ruby
include test

test.case("нормализация") { assert("  ДА ".lower.trim == "да") }
test.case("суммы")        { test.eq([1, 2, 3].sum, 6) }
```

```
demo_test.mzs
ok   нормализация
FAIL суммы
     expected 7, got 6 (demo_test.mzs:4:29)

1 file, 2 cases, 1 failed  (1ms)
```

| Flag | Meaning |
|---|---|
| `-t, --timeout <d>` | wall clock per file (default `1s`; `0` disables) |
| `--steps <n>` | step budget per file |
| `--mem <size>` | live memory budget per file (`64m`; `0` disables) |
| `--tasks <n>` | tasks running at once, for `async fn` |
| `--time` | enable the `time`/`date` modules and a real clock |
| `--rand [seed]` | enable `rand()`/`uuid()`, and `crypto.random` from the operating system |
| `--no-io` | withhold the `io` module |
| `--read-only` | `io` reads, and cannot write, append, `rm`, `mkdir` or `mv` |
| `--no-trace` | a file that fails outside a case prints its three lines without the call stack |
| `--now <t>` | `--time` with a fixed clock at `t`, an RFC 3339 time such as `2026-01-31T09:00:00Z` |
| `--filter <re>` | run only the cases whose full name (`group › case`) matches the regular expression |
| `--fail-fast` | stop at the first failed case or broken file |
| `--json` | one JSON object per case on stdout, then a summary; what the scripts print goes to stderr |
| `-v, --verbose` | print what each case printed under it, passing cases included |

`--filter` narrows a file to the cases it names; a case that does not match is not run and
not counted, but the file's own code still runs, since it is what declares the cases:

```sh
mzs test --filter 'rounding'          # every case in the rounding group
mzs test --filter '^totals › with '   # a prefix of one group
```

`--json` is for CI. Every case is one line, and a last line sums them up:

```
{"col":6,"file":"money_test.mzs","group":["rounding"],"line":4,"message":null,"ms":0,"name":"half up","status":"pass"}
{"col":6,"file":"money_test.mzs","group":["totals"],"line":7,"message":"expected 30.00, got 29.99 (money_test.mzs:8:5)","ms":0,"name":"with discount","status":"fail"}
{"broken":0,"cases":2,"failed":1,"files":1,"ms":1,"skipped":0,"summary":true}
```

`status` is `pass`, `fail` or `skip`, and `error` for a file that did not finish. `name` is
`null` in two rows that are not cases: an `error` row, and the `skip` row of a `test.skip`
outside every case, which ended the file. `line` and `col` are where the case was declared —
where `test.skip` was called, for that row, and where the error was raised, for an `error`
row; a failure's own position is in its `message`, as it is in the human report.

`--now` fixes the clock, so code that asks what day it is gets the same answer on every
run — the only way a test of "is this invoice overdue" can mean anything tomorrow.

A failed case prints, under its message, the calls inside the case that led to the failure —
`in must, called from money_test.mzs:4:11` — and nothing of the case's own block or the
runner.

Each file is its own **run**: its globals, its includes and its budget reach no other file,
so a test that leaves `$state` behind cannot make the next file pass, and the order the
files run in is not something anybody has to know.

Under a failed case also comes what it printed, each line after `     | `; a passing case's
output is shown only under `-v`. A skipped case is reported as `skip name  (reason)` and
counted in the summary, `1 file, 3 cases, 1 failed, 1 skipped`, and it is not a failure.

A file that raises **outside** a case did not finish, and the summary counts that apart from
a case that failed — the fixes are different. Exit codes: `0` every case passed or was
skipped, `1` a case failed or a file did not finish, `2` usage.

### Coverage

`--cover` adds a report after the summary, for every file the tests reached through
`include … from`. The test files themselves are what does the covering and are left out:
every file the command ran as a test, even one named on the command line without the
`_test.mzs` suffix.

```
lib/cart.mzs     87.5%   (28/32)   missed: 41-43, 57
lib/money.mzs   100.0%   (19/19)
total            92.2%
```

- **What is counted:** statements: each one of a file, a block, a function body, a
  `( … )` group or a `match` arm. A line counts as covered only when every statement on it
  ran.
- **`--cover-out cover.lcov`:** writes the same counts as an LCOV file, which coverage
  services and editor gutters read. It also has a count for each branch: both sides of an
  `if`, a ternary and `&&`, `||` and `??`, and every arm of a `match`.
- **`--cover-min 80`:** makes the run exit 1 when the total is below 80%, so CI can hold a
  floor.
- **`--json`:** the report is one more object on the stream:
  `{"coverage": [{"file", "statements", "run", "branches", "taken", "missed"}], "total"}`.

Both `--cover-out` and `--cover-min` turn `--cover` on.

## `mzs lsp`

The language server. It is started by an editor, not by a person, and it speaks the
Language Server Protocol on stdin and stdout.

| What the editor asks | What it gets |
|---|---|
| diagnostics | the compiler's errors and warnings, on open, on change and on save |
| hover | the signature and the meaning of the name under the cursor, with its [doc comment](#mzs-doc) when it has one; a `const` shows as `const name` |
| go to definition | the `fn`, `record` or `include` that bound the name; the file itself for `include … from` |
| completion | members after a `.` — after `lib.` the exports of `include lib from "./lib.mzs"`, with their doc comments — and names, modules and keywords elsewhere |
| format document | the whole file through `mzs fmt` |
| outline | what the file declares, in source order, a `const` marked as a constant |
| quick fix | the fix-it a diagnostic names, applied: `'def' is not an mzs keyword; use 'fn'` offers "Replace with 'fn'", and `did you mean 'lower'?` offers "Replace with 'lower'" |
| signature help | while a call is typed, its parameters with the one being typed marked, and the first line of the doc comment of a `fn` written in mzs |
| find references | every place in the file that names the same binding as the name under the cursor, with its declarations when the editor asks for them; a `.name` that a method or field may answer instead is listed as a possible reference |
| rename | those same places, renamed, after checking that the program still means what it meant |

Quick fixes are offered where the change is mechanical:
- the Ruby spellings with one answer, where the edit leaves code that parses (`def`,
  `and`/`or`/`not`, `elsif` after an `if`, `loop`, `...`, `::`, a `?` on a name), and
  `unless c`/`until c`, which become `if !(c)`/`while !(c)`;
- every "did you mean" of a compile error;
- a module used without its `include`, which adds the line above the first statement
  after the includes (and above that statement's `##` doc comment);
- `=` where `==` was meant.

A message that asks you to restructure code, such as `do … end`, has no quick fix.

References and rename follow the compiler's scopes, not the spelling. In
`x = 1; fn f(x) { x }` the parameter is a different name from the file's `x`, and renaming
one leaves the other alone. What rename also changes:
- `.name` where it calls a `fn` of the file: `3.double` when `double` is renamed;
- a named argument where the call names a `fn` the file declares: `area(3, h = 5)` when
  `h` is renamed;
- the key of a `{name}` pattern, which becomes `{name: new}` so it still reads the same key;
- a name in a function body that the function does not bind for itself (as a parameter, a
  `:=`, a `for` variable, a `match` arm's or a `rescue`'s name), and that the surrounding
  code binds after the function: when the body runs once that binding exists, it reaches
  it (SPEC §8.2) — its `x = 1` writes it, its `defined(x)` finds it — so the two are
  renamed together.

Rename refuses, with the reason, when the result would mean something else: the new name
is a keyword, another binding or a builtin already answers it where an occurrence stands
(in a function body, also one bound after the function), a record field has it while the
name is called as `.name` (the field would be read instead), or the file has errors. A name in
a function body that a builtin, a host function or a stdlib method (`first(xs)`,
`(1).band(2)`) answers until a later binding exists is not renamed, nor renamed to. The
server knows the builtins and stdlib of a full `mzs`, not the functions a program that
embeds mzs registers itself, so it cannot guard against those. It also refuses a name it
cannot follow everywhere:
- a built-in module's name;
- a record field, which is read through values (`m.amount`);
- the implicit `it`;
- a name the file exports, or a parameter of an exported function;
- a parameter some call passes with `**`, whose keys rename cannot change;
- a parameter an earlier parameter's default assigns before it is declared, as `b` in
  `fn f(a = (b = 1), b = 0)`;
- a new variable declared where the declaration might not run, as `x` in a block's
  `false && (x := 1)`, and a name that would reach such a variable, or the variable
  around it, depending on whether it ran: until it runs, the uses after it reach the
  outer variable. Renaming another variable to the name such a declaration uses is
  refused too when a later use reaches the declaration and the declaration is inside
  the renamed variable's scope, as renaming `y` to `x` in `y = 0` followed by a block's
  `false && (x := 1)` and a read of `x`, since until it runs those reads would reach
  the renamed variable. A declaration that writes a variable already in its scope creates
  none and is not refused. The places are the right of `&&`, `||` and `??`, the value of
  `||=`, `&&=` and `??=`, a ternary's arm, a `try` clause that is not a block, a match
  arm's pattern or guard, the arguments of a `?.` call, and a parameter's default.
  References list the occurrences of both variables there;
- a parameter renamed to a name a call that may reach its function already passes by
  name: that argument names none of the function's parameters now, or reaches another
  function through a call the server cannot tie, and could name the renamed one after;
- a `.name` that may be the method or field of that name or may call the binding,
  depending on the value; in a file that includes another script or exports names,
  where records the server does not read may reach it, that is every `.name` that is
  also a method, and every `?.name`, which reads the receiver's own field first;
- a parameter passed by name, or with `**`, in a call that may reach its function without
  naming it: through a value, or after a later assignment gives the function's name to
  another function. While the file exports anything or includes another script, such a
  parameter is refused even when no call in this file passes its name, because the other
  file may pass it by name.

A `$name` is the host global, inside a string too, and is never renamed with a local.

A rename or a quick fix comes as versioned edits when the editor supports them. An editor
that does not gets plain changes, which carry no version, so it must apply them only to the
text it sent the request about. After a save brings back text the server lost track of,
its version is unknown until the next edit: no quick fix is offered then, and a rename is
refused if the editor takes versioned edits.

The editor sends only what changed on each keystroke, so a long file is not re-sent whole.

The [VS Code extension](../../editors/vscode/README.md) starts it for you. Any other editor
needs one line of configuration naming the command `mzs lsp` for the `mzs` language.

Two things worth knowing. **Every capability is installed while checking**, so `include
time` is not an error in an editor: which flags the program will be run with is not
something a buffer knows, and a diagnostic that depends on a flag is a diagnostic about a
command line. And **the server never runs a program** — it compiles — so an `include … from`
is not compiled and nothing in the file has an effect. The included file's text is read for
one thing only: the doc comments of what it exports. It is found the way `mzs` finds it:
`./lib.mzs` and `../lib.mzs` next to the file, but never outside the editor's workspace
folder (with no workspace, never above the file's own directory), and `lib` on
`$MZSPATH`.

## `mzs doc`

A run of `##` lines directly above a top-level `fn`, `record`, `export` or binding is that
declaration's documentation. A plain `#` stays an ordinary comment, and so does a `##` line
inside a body.

```
## Total of a cart in the cart's currency.
##
## Raises kind "billing" when currencies are mixed.
export fn total(items, cur = "USD") { … }

## A sum of money.
export record Money(amount, cur = "USD")

fn helper() { 1 }
```

`mzs doc lib.mzs` prints it as Markdown: a section per file, exported names first, each with
its signature and its text exactly as written.

````
# lib.mzs

## `export fn total(items, cur = "USD")`

Total of a cart in the cart's currency.

Raises kind "billing" when currencies are mixed.

## `export record Money(amount, cur = "USD")`

A sum of money.

## `fn helper()`
````

- **What is listed:** every `fn` and `record`, and a binding when it is documented or
  exported. A destructuring line documents each name it binds, and a comment above
  `export name` documents that name.
- **Paths:** a directory means every `.mzs` file under it, except the `*_test.mzs` files.
  With no path, the source is stdin.
- **`--json`:** prints the same as data, `{"modules": {path: {name: {sig, sem, ex, kind,
  exported, line}}}}`. That is the shape the standard library's own documentation has, so
  one reader handles both.
- **Errors:** a file that does not parse is reported as `path:line:col: syntax: …`, and the
  other files are still documented.
- **Exit codes:** `0` ok, `1` a file could not be read or parsed, `2` usage.

The first line of a doc comment is its summary. There is no tag syntax like `@param`: the
text is Markdown, and it goes out the way it came in. `mzs fmt` keeps each doc comment above
its declaration and re-flows nothing.

## See also

- [./README.md](./README.md) — every flag of the `mzs` command itself
- [./diagnostics.md](./diagnostics.md) — the shape of the messages the server forwards
- [../modules/test.md](../modules/test.md) — `test.case`, `test.raises` and the rest of the module
- [../reference/verification.md](../reference/verification.md) — the checks that run on every push
