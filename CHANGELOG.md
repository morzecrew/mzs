# Changelog

What changed, version by version. What a version *promises* is [SPEC §21](SPEC.md#21-stability-and-versioning):
inside one MAJOR the syntax, the semantics (D1–D19), the standard-library names, the module
set, the Go API and the CLI's contract do not move; diagnostic text, `internal/` and
performance do. A name is never removed — it becomes a diagnostic that says the new one.

Versions are `MAJOR.MINOR.PATCH`. While the MAJOR is `0` that promise has one exception, and
only one: a **deliberate** break bumps the MINOR and says here what moved (SPEC §21.4), so
`0.2.0` may break a program `0.1.0` ran and `0.1.1` may not. A quiet break is allowed at no
version.

`Unreleased` is what is on `main` and not in a version yet, so a host reading this page can
tell what updating today would give it. A version section carries the date its tag was cut.

From `0.2.0` on, every version is a [GitHub release](https://github.com/morzecrew/mzs/releases).
A change lands with its version: a pull request that adds anything bumps the MINOR, one that
only fixes bumps the PATCH, and its entries go under the new version's section. When that
commit passes CI on `main` and its version has no published release yet, the release workflow
tags it `vX.Y.Z` and publishes the section as the release notes, with an `mzs` executable for
Linux, macOS and Windows. A tag that already points at another commit stops the workflow
instead; a release left as a draft is finished by re-running that commit's Release run
(GitHub keeps re-runs for 30 days), or by running the workflow by hand while that commit is
`main`'s tip. `0.1.0` was never tagged: `0.2.0` is the first release, and it carries
everything since.

## Unreleased

Nothing yet.

## 0.12.0 — 2026-12-28

RFC 0010, part 1: a parameter or a record field may name the kind it accepts, and the call
checks it.

**Added.**

- **Parameter contracts.** `fn pay(amount: int, to: string)`, `record Money(amount: int,
  currency: string = "RUB")`, `{ (x: number) -> … }`, `*rest: int`. The names are the ones
  `is` accepts but `nil` — the kinds, `number`, `task`, a record, a variant or an enum —
  and a trailing `?` admits nil instead (SPEC §8.7). Each parameter is checked right after
  it is bound, by position, by name or by its default, and before the next default runs;
  every element of a contracted `*rest` is checked. There is no conversion.
- **The error** is an `argument` error at the argument that broke the contract — the
  receiver for a UFCS call, the value of a `name = value` — and at the call for a default,
  a `**` spread entry, a value from a `*` splat or a positional argument after one, a call
  a library function made and a call through a module. It names the function, the
  parameter, what it expects and what arrived: `pay: 'amount' expects int, got string
  ("1500")`. A string, int, float or bool is shown in its `inspect` form cut to 24 runes;
  anything else by its type only.
- **`is("number")`** (an int or a float) and **`is("task")`**, which was an argument error
  although `type(t)` was already `"task"`. A record or enum named `number` or `task`
  declared in the run answers for that name instead, so a program that declared one keeps
  its meaning; every other kind name still answers before any record.
- Three parse errors: `fn f(x: fn)` says to write `x: function`, `fn f(x: nil)` says a
  trailing `?` admits nil, and anything else after `:` asks for a type name.
- `mzs fmt`, `mzs doc`, LSP hover, signature help and the outline show contracts.
- `examples/57_contracts.mzs`.

**Not yet (RFC 0010 part 2).** The compile pass does not yet check contract names or refuse
a literal of the wrong kind before the program runs; an unknown name is reported at the
first call that reaches it, nil or not. LSP references and rename already follow a contract
to every record, variant or enum of the file spelled the same, as the run matches it, except
a shape declaration that writes a binding of another kind, which references leave out; a
rename that would make it name a kind is refused, and so is one the file alone cannot show
to be sound (a record or enum in a file that includes a script, exports names or reads a
host `$` value, `number` or `task`, a record that writes another binding, a name another
contract already gives). The warning for a record named like a
kind is not in yet either.

**Compatibility.** Additive: `fn f(x: int)` was a syntax error, and a function without
contracts behaves as before. `is(x, "number")` and `is(t, "task")` answer where they used to
raise. `ast.Param` has new fields (`Contract`, `Nilable`, `ContractPos`).

## 0.11.0 — 2026-12-28

RFC 0007: a `while` or `for` may carry a label, and `break` and `next` may name it.

**Added.**

- **Labelled loops.** A label is glued to the loop's keyword, and `break@label` /
  `next@label` leave or continue that loop past the loops inside it:
  `for@rows r in grid { for c in r { break@rows [r, c] if c == 0 } }`. `break@rows v` gives
  the outer loop the value `v`, every `ensure` on the way out runs, and no `try` catches
  it. An unlabelled `break` or `next` still means the nearest loop.
- **The compile pass checks every label** (SPEC §8.10), as `syntax` errors before the
  program runs: `no enclosing loop is labelled '@x'`, `label '@x' is already in use at
  1:4` for a loop inside its own loop's label, and `'@x' labels a loop outside this
  function; a closure or 'fn' cannot break it` for a closure, a `fn` or a parameter
  default. A label stops at a function for the reason an unlabelled `break` ends the call:
  a closure runs whenever its callee calls it. A closure may therefore label a loop of its
  own with a name its function already uses. The `while` modifier takes no label.
- **A new warning, `unused-label`**, for a label no `break` or `next` names. A host with
  `StrictWarnings` sees it only on a program that uses the new syntax.
- **`LABEL`**, a token kind (SPEC §3.3): `@` and a name glued to `for`, `while`, `break` or
  `next`. `break @rows` is a lex error that says to write `break@rows`, and so is a keyword
  as the name. `@` anywhere else is still reserved (§20). `mzs fmt`, the REPL's colours
  and the VS Code grammar know the label.
- `examples/56_labelled_loops.mzs`.

**Compatibility.** Additive: `for@x`, `while@x`, `break@x` and `next@x` were lex errors
before. The `Label` fields are new on `ast.WhileExpr`, `ast.ForExpr`, `ast.BreakStmt` and
`ast.NextStmt`, and token kinds after `GVAR` moved up by one (their values were never
stable, SPEC §3.3).

## 0.10.0 — 2026-12-27

RFC 0006: a range index may leave out one bound, and SPEC §8.8 now specifies the range
index it never listed.

**Added.**

- **`x[a..]`, `x[..b]` and `x[..<b]`.** As the whole index of a String, an Array or a Range,
  a range may leave a bound out: `"hello"[1..]` is `"ello"`, `xs[..<-1]` all but the last
  element, `lines[-2..]` the last two. There is no endless range value: `for i in 1.. { }`,
  `(1..)` and `x = ..5` are syntax errors that point at `seq` and `x[..b]`, `xs[a..<]` says
  to write `xs[a..]`, and `xs[a.., n]` says an open range is the whole index. An open range
  is only read: `xs[1..] = v` is a type error, as is an open range on a dict.

**Breaking (SPEC §21.4).** A range index resolves each bound against the length first, and
only then takes the slice (audit B7). Until now the range was built first and the bounds
resolved after, which no program can have wanted:

- `xs[0..-1]` is the whole array, not `[]`; `"hello"[1..-1]` is `"ello"`, not `""`.
- A range past the end selects `[]` or `""`, not `nil`: `[1, 2, 3][5..6]` is `[]`. The
  two-argument form keeps its answer, so `[1, 2, 3][5, 2]` is still `nil`.
- A bound before the start clamps: `[1, 2, 3][-5..1]` is `[1, 2]`, not `[2, 3]` (the old
  path wrapped a negative start twice).

**Fixed.**

- Slicing a Range builds only the selected elements. It used to build the whole range
  first, outside `Options.MaxCollection` and the memory budget, so `(1..2000000000)[5..7]`
  allocated two billion elements to return three.
- Slicing a String no longer decodes the whole receiver into a rune buffer: an empty
  selection allocates nothing, and a non-empty one finds its byte offsets by walking the
  string. A proper slice copies its bytes, as every other cut does (RFC 0011), so it never
  keeps a larger receiver alive behind the memory budget's back, and the copy is checked
  against `Options.MaxStringBytes` and charged to the memory budget before it is made
  (an invalid byte counts as the three bytes of its U+FFFD).
- A slice's receiver stays counted by the memory budget while the copy is charged, so a
  temporary array and its full copy cannot together exceed `Options.MaxMemory`. A
  compound assignment such as `xs[0..-1] ??= v` keeps its receiver, its subscript and the
  value it read counted the same way while its right side runs, so
  `d["k" * 600000] ??= "y" * 600000` no longer fits under a 1 MiB budget.
- A huge two-argument count clamps instead of wrapping: `"ab"[1, 9223372036854775807]` is
  `"b"`, not an internal error.

## 0.9.0 — 2026-12-27

RFC 0005: `enum`, a closed set of record shapes under one name, and a `match` over its
variants that the compiler checks.

**Added.**

- **`enum Name { A(fields), B, … }`.** Each variant is a record in every respect (§7.8):
  `Circle(2).r`, `type(c) == "Circle"`, JSON, equality, `dup` and `merge` are unchanged. A
  variant with no field list is a record with no fields, built as `Empty()`. Variants are
  separated by commas or line breaks, bind their constructors where the enum stands, and
  hoist with it at the top level. `enum` is positional like `record`, so `enum = 3` still
  compiles.
- **The enum's name.** `x.is("Shape")` is true for a value of any variant; `Shape` as a
  `match` arm matches any variant; `Shape.variants` is a new array of the variant names in
  declaration order, answered ahead of a function named `variants`. `Shape` prints as `#<enum Shape>` and is not a constructor: `Shape(1)` is
  `type: Shape is an enum, not a constructor: build one of its variants (…)`. It is constant
  like every declared name, and so is each variant.
- **The checked `match`.** A `match` with a subject and no `else`, whose every arm names a
  variant of one enum (bare or as a record pattern, guarded or not) or the enum itself,
  must cover every variant with a bare, unguarded variant arm or an unguarded arm naming the
  enum. Otherwise it is `syntax: match over Shape does not cover Empty: add an arm, or 'else
  ->' to say the rest is deliberate`. A record-pattern arm and a guarded arm never count,
  since either can fall through. At run time, a checked match that no arm takes raises
  `type: match over Shape got string` (or `got Color.Red` for another enum's variant)
  instead of yielding `nil`. A match is left unchecked, as an ordinary match, where a
  variant or the enum is reached through a name the compiler cannot pin down: a local that
  shadows it (one an arm's guard binds included), or another enum, `record` or `fn` of that
  name anywhere in the file.
- **Across modules.** `export enum …` exports the enum and every variant. `shapes.Shape`
  (and `shapes.Shape()`, the same expression) reads the enum rather than calling it, and under
  `Options.CompileIncludes` the variants' fields and `.variants` resolve in the importer.
- **Tooling.** `mzs fmt` keeps an enum written on one line on one line and otherwise writes
  one variant to a line with its comments. `mzs doc`, hover and completion show the enum
  and each variant. The LSP outline lists them with the enum and enum-member kinds. The VS
  Code grammar highlights `enum Name {` and gains an `enum` snippet. Rename follows enums and
  variants, and refuses to rename a function to `variants` where an enum would answer
  `.variants` instead.

**Fixed.**

- `mzs doc`, hover, signature help and the outline no longer misquote parameter defaults in a
  file that starts with a byte-order mark (`fn f(a = 1)` read as `fn f(a =  )`).

The RFC's open questions were settled as proposed or on the conservative side: a guarded
arm does not count toward coverage, a fieldless variant is a constructor rather than a
value, and `Shape.parse` is left out.

**Compatibility.** Additive. `enum Name {` did not parse before, and the checked match applies
only to arms naming an enum's variants. The `assign-to-declaration` warning now says "an
enum" where an enum is replaced.

## 0.8.0 — 2026-12-26

RFC 0004 part 3: a name a named `fn` or a `record` declared is constant. This completes
the staged change that 0.7.0 began with a warning.

**Breaking (SPEC §21.4).**

- **An assignment to a declared name is a compile error.** `fn f() { 1 }; f = 2` was the
  `assign-to-declaration` warning in 0.7.0 and is now `syntax: cannot assign to function
  'f' (declared at 1:4); a declared name is constant, so use ':=' in an inner scope or
  another name`. The same goes for a compound operator, a destructuring, an `include` of
  the name and a `:=` of it in the declaration's own scope, and for a `record`. A `:=` in
  an inner scope and a parameter still make a new binding.
- **`StrictWarnings` promotes `assign-to-declaration` and `assign-outward`.** In 0.7.0 it
  left these two codes alone; now it promotes every code.

Not refused: a second `fn` or `record` declaration of the name replaces the first, with the
`assign-to-declaration` warning (now worded `this function replaces it`). The REPL compiles
a session's history as one program, so writing a function again at the prompt keeps
working. A declaration's binding is checked at compile time only; unlike a `const`'s, it
carries no run-time flag.

**Fixed.** A parameter named `defined` in one function no longer changes how another
function's `defined(x)` is read by `assign-outward`. It made `fn f() { defined(j).k()((k =
0)) }` report a false `assign-outward`, which `StrictWarnings` would now turn into a compile
error. A binding of `defined` counts only for calls inside the scope that holds it: a
loop variable only in the loop body, a rescue variable only in the fallback, a name an array,
dict or record arm's pattern or guard binds only in its guard and body (a value arm's guard binds
in the enclosing scope), and a parameter or
record field in the defaults after it, the functions (`{ … }`, `fn` or a record constructor) its own and earlier defaults build
(not an anonymous one called on the spot, which runs at once, nor a named `fn` or a record called on the spot whose name nothing in the unit reads or exports, though an `async fn`'s body still runs later unless the call is awaited on the spot with `.await` or `await(…)` and nothing in the unit or the host takes that name; a record field named `await` takes it only in the defaults after it and what they build, and in what its own and earlier defaults build to run later), and the function body. A binding
made in a default lives in its function, and one made in the body also reaches the functions the
defaults built.

**Fixed.** `Register`, `RegisterModule` and `Unregister` drop the interpreter's cached
compilations. What a name reaches, and so the warnings and errors a compile reports, depend
on the host's functions and modules, and a `Compile` of the same name and source after a
registration changed could hand back the program compiled before it.

## 0.7.1 — 2026-12-26

Fixes to the RFC 0004 warnings that 0.7.0 shipped.

- **`assign-to-declaration` after an include in a block.** In `fn json() { 1 }; if true {
  include json; json = 1 }`, the include warned but the write after it did not: the
  include's mark in the block stopped the search for the declaration. The search now goes
  past an include's mark, so the write warns like any later write to the name.
- **A regex literal in a computed callee.** `d[[/x/, k][1]]((k = 0))` warned
  `assign-outward` although the callee reads `k` before the argument writes it. A regex
  literal can't interpolate or write a name, so the early read walk no longer stops at it.

No §21.4 break: both warnings stay advisory (not promoted under `StrictWarnings`).

## 0.7.0 — 2026-12-25

### Added

- **Two warnings for writes that are usually accidents** (RFC 0004, part 2; audit L9).
  `assign-to-declaration` fires on a write to a name a named `fn` or a `record` bound:
  `f = 2` after `fn f() { … }` says `'f' is a function declared at 1:4; assigning to it
  replaces it`, and so do a compound operator, a destructuring, a second `fn` or `record` of
  the name, a `:=` of it in the same scope, and such a write in a function body that runs
  later. `assign-outward` fires on a plain `=` in a named function's body that writes a
  binding outside the function without reading it first in that body: `rate = 1; fn set() {
  rate = 2 }` says `'=' assigns to 'rate' declared outside this function; use ':=' for a
  local`, and a `fn` or `record` declared inside a named function that replaces such a
  binding is reported the same way. A counter (`n = n + 1`, `n += 1`) reads first and is
  not reported, and neither is a closure setting a variable of the function it is in. SPEC §17;
  [docs/cli/diagnostics.md](docs/cli/diagnostics.md).

### Changed

- `examples/33_destructuring.mzs`: the calculator's `step` popped into `a` and `b` with `=`,
  which rewrote the file's `a` and `b` from earlier in the example; it binds locals with
  `:=`. The new warning found it.
- `examples/21_matrix_ops.mzs` and `examples/34_bits_and_bytes.mzs`: `solve` wrote its
  result vector to `x`, and `ip_to_int`'s closure each byte to `b`, both names the file binds
  further down, so a later call rewrote the file's `x` or `b`; both bind locals with `:=`.

**Staged break (SPEC §21.4), step one.** Both warnings change nothing a program means, and
for this MINOR `StrictWarnings` does not promote these two codes, so a strict host's
programs keep compiling. 0.8.0 is planned to promote them like any other code, and to make
a write that `assign-to-declaration` reports a compile error, as a write to a `const` is. To get ready,
write `:=` where a function means a local, and give a replaced function a name of its own.

## 0.6.0 — 2026-12-25

### Added

- **`const`: a binding nothing may write again** (RFC 0004, part 1; audit L9). `const rate =
  0.2` binds `rate` in the current scope, as `:=` does, and every write that would reach it
  is a compile error: `=`, a compound operator, a destructuring, a `fn`, `record` or
  `include` of the name, and a `:=` of it in the same scope. A function body written before
  the `const` counts too, since it runs later: `fn set() { rate = 2 }; const rate = 1` is
  refused at `rate = 2` with `cannot assign to const 'rate' (declared at 1:30); use ':=' for
  a new local`. A `:=` in an inner scope or a parameter of the same name makes a new binding
  and stays legal. `const a, *rest = xs` and `const {host, port} = config` make every name
  they bind constant, and `export const limit = 10` exports them all. The binding carries
  the flag at run time too, so a write the compile pass cannot see raises the same error.
  `const` is about the binding, not the value: `const xs = []; xs.push(1)` is fine. SPEC
  §8.17; [docs/language/functions.md](docs/language/functions.md#const);
  `examples/53_const.mzs`.
- `mzs fmt` writes `const`, and the editor shows `const name` on hover and as a constant in
  the outline.

`const` is not a keyword. It is read positionally, at the start of a statement, in shapes
that were syntax errors before, so this is not a §21.4 break: `const = 3`, `const + 1` and
`const [i] = [7]` keep their meaning. The rest of RFC 0004 is still to come: a warning, and
later an error, for assigning to a name a `fn` or `record` declared, and a warning for `=`
that writes an enclosing function's or the file's binding without reading it first.

## 0.5.1 — 2026-12-25

### Fixed

- **SPEC §20 no longer calls `class`, `module`, `yield` and `defer` reserved** (audit B4).
  They never were: `class = 1; yield = 2; defer = 3; module = 4` has always bound four
  variables, and `defer { 1 }` has always called a function named `defer`. The SPEC now says
  so, in §3.5 and §20, and so does the limitations page. Nothing changes for a program: what
  ran keeps running. What changes is the promise. None of these words is held for a future
  feature, and one that ever spends one is read positionally, as `record` and `async` are,
  or names its break here (§21.4). RFC 0004's `const` and RFC 0005's `enum` were already
  written that way.

## 0.5.0 — 2026-12-25

### Added

- **Find references and rename in the editor** (RFC 0019, part 5). `mzs lsp` answers
  `textDocument/references`, `textDocument/rename` and, for a client that supports it,
  `textDocument/prepareRename`. Both follow the compiler's scopes rather than the spelling:
  in `x = 1; fn f(x) { x }` the parameter and the file's `x` are different names, and
  renaming one leaves the other alone. A rename also changes:
  - a `.name` call of a `fn` the file declares: `3.double` when `double` is renamed;
  - a named argument of a call to a `fn` the file declares: `area(3, h = 5)`;
  - the key of a `{name}` pattern, which becomes `{name: new}`;
  - a name in a function body that the surrounding code binds after the function, which
    the body reaches if it runs once that binding exists (SPEC §8.2): its `x = 1` writes
    it, its `defined(x)` finds it.

  Every rename is checked by compiling the renamed text: if any name in it would reach a
  different binding, a builtin it did not reach before, or nothing, the rename is refused
  with the line where that happens. It also refuses what it cannot follow to every use:
  - a built-in module's name;
  - a record field;
  - the implicit `it`;
  - an exported name or a parameter of an exported function;
  - a parameter some call passes with `**`, or one renamed to a name a call that may
    reach its function already passes by name, or one an earlier parameter's default
    assigns before it is declared;
  - a new variable declared where the declaration might not run, as `x` in a block's
    `false && (x := 1)`, a name whose uses may reach it or the variable around it, or a
    variable renamed to the name of such a declaration when a later use reaches that
    declaration and the declaration is inside the renamed variable's scope;
  - a `.name` that may be a method or field as well as the binding, which in a file that
    includes another script or exports names is every `.name` that is also a method and every `?.name`;
  - a parameter passed by name, or with `**`, in a call that may reach its function
    without naming it, which in a file that exports names or includes another script is
    any parameter of a function used as a value;
  - a name in a function body that a builtin, a host function or a stdlib method
    (`first(xs)`, `(1).band(2)`) answers until a later binding exists, or a rename to such
    a name;
  - a rename that would join two names the run time keeps apart;
  - a rename of a name called as `.name` to the name of a record field;
  - anything in a file with errors.

  SPEC §15.3 and `docs/cli/tools.md` describe both.

### Changed

- **An assignment's index is compiled before its value**, the order it runs in (§8.8), so
  names resolve the way the run binds them (SPEC §9.3). A destructuring assignment still
  runs and compiles its value first (§8.15). `xs[x := 0] = x + 1`, which 0.4.0 refused
  with `undefined variable 'x'`, now compiles and reads the `x` the index declares. This
  is a deliberate break under SPEC §21.4 for programs whose index uses a name that only
  the value binds, which 0.4.0 compiled:
  - `xs[x] = (x = 0)` in a function, where a variable bound later outside it once
    answered the index, and a function created in the index, as in
    `xs[(f = fn() { x }; 0)] = (x = 1)`, are now `undefined variable 'x'`, as
    `f = fn() { x }; x = 1` already was;
  - an index that declares a name a builtin also has, as in
    `xs[len := 0] = len(ys)`, now makes the value call that variable, as a later
    statement would, and fails with `not a function`.

  Bind the name before the assignment, or give the index's variable another name, to keep
  such a program working.

## 0.4.0 — 2026-12-24

### Added

- **Quick fixes in the editor** (RFC 0019, part 5). `mzs lsp` answers
  `textDocument/codeAction`. A diagnostic whose message names one mechanical change offers
  it as a one-click fix:
  - `'def' is not an mzs keyword; use 'fn'` → "Replace with 'fn'";
  - `did you mean 'lower'?` → "Replace with 'lower'";
  - `unless c` → `if !(c)`;
  - a module used without its `include` → the `include` line added;
  - `=` where `==` was meant → `==`.

  SPEC §17 lists every diagnostic that carries one.
- **Fix-its for embedders: `Error.Fix` and `Warning.Fix`.** A compile diagnostic like
  those above carries its fix-it as a title and edits. Each edit names a line, a rune
  column, the exact text it replaces and the new text. A fix belongs to the exact text
  that was compiled: a host whose buffer may have changed since compares it with that
  text (or its revision) and compiles again when they differ, before applying any edit.
  The replaced text is only a last check: an insertion replaces nothing, and a replaced
  word can stand at the same place in changed code. A runtime error carries none
  (SPEC §17, docs/embedding/errors.md).
  - `Warning` gains a field, so Go code that builds one with an unkeyed literal
    (`mzs.Warning{code, msg, line, col}`) must name its fields; keyed literals and code that
    only reads warnings are unaffected.
- **Signature help in the editor.** While a call is typed, `mzs lsp` shows its parameters
  with the one being typed marked. A `name =` argument marks that parameter.
  - It covers builtins, methods, module members, and the `fn`s and `record`s of the
    file and of an `include … from` module.
  - A script `fn` shows the first line of its doc comment, even while the file around
    the call does not parse.
- **Incremental sync.** The editor sends only the edited spans of a document, not the
  whole text on every keystroke. If a change cannot be read, leaves out what the
  protocol requires, or names a range that is negative or ends before it starts, the
  server stops answering for that document and clears its diagnostics until the editor
  next sends the whole text, rather than applying later edits to the wrong text. A
  change that sends the whole text brings everything back, even after a bad range
  earlier in the same batch. So does a save, as the server asks for the text on every
  save; a save names no version, though, so quick fixes stay off until the next change.
  A message that does not parse at all, or names no method and carries no id, might
  have been a change to any document, so it does the same for every open one.

## 0.3.0 — 2026-12-23

### Added

- **A step profile: `mzs --profile` and `Options.Profile`** (RFC 0019, part 4).
  - `--profile` prints to stderr where a run's interpreter steps went, by function: its
    own steps, the steps of everything it called, and its calls. Steps are what the
    budget charges, so a run that takes the same path through the same input gives the
    same profile on any machine.
  - `--profile-out <file>` writes the profile as folded stacks, for flame-graph tools.
  - For embedders: `Options.Profile` returns the same data as `Result.Profile`
    (SPEC §15.5).
  - A call path holds at most 256 frames; deeper calls count under one `(deeper)` frame.

### Fixed

- **A task could start a second `http.serve` in the same Run.** A task started before the
  server did not see it, so its own serve passed the one-listener check (§12.9) and ran
  beside it. The check now covers every task of the Run, and so does `http.stop()`.
- **A task could not serve after the server it was started from stopped.** A task started
  by a handler kept its own copy of the running server, so its `http.serve`, after that
  server had stopped, was refused as "already running". The server is now the Run's, not a
  task's.
- **Going over `MaxMemory` in an `http.serve` handler did not end the Run.** It was answered
  as an ordinary handler error, a 500, and the server kept going with the live set still
  over the limit. The step budget and the deadline are a request's; the live set is the
  Run's, so it now ends the Run with `ErrMemory` (503 to that request), as it does anywhere
  else (§14.2).
- **A task that went over `MaxMemory` ended the Run only if it was awaited.** A task the
  program never awaited kept the error to itself, and the Run reported success. It now ends
  the Run with `ErrMemory`, awaited or not, unless the script cancelled the task (§14.2).
- **`http.stop()` from a task did not stop a server that was waiting.** It took effect only
  at the next request. The loop now wakes for it, and a request handed over in the same
  instant is answered 503, not run after the stop.
- **`http.serve` dropped steps from `Result.Steps`.** The steps of its `ready` closure,
  and of the Run's tasks while it waited, are now counted with the handlers'.

## 0.2.0 — 2026-12-02

The first tagged release. It breaks programs `0.1.0` ran in the places marked *a deliberate
break* below, so it is a MINOR (SPEC §21.4).

### Added

- **Coverage: `mzs test --cover` and `Options.Coverage`** (RFC 0019, part 3).
  - `--cover` prints, after the summary, the statement coverage of every file the tests
    included, with the lines that did not run. The test files are left out.
  - `--cover-out <file>` writes LCOV with line and branch counts. `--cover-min <pct>`
    exits 1 below a threshold. Both imply `--cover`.
  - For embedders: `Options.Coverage` takes a `mzs.NewCoverage()`, and `Files()` reports
    each file's statements, lines and branches after the Runs (SPEC §13.2, §15.2).
- **Doc comments and `mzs doc`** (RFC 0019, part 2).
  - A run of `##` lines directly above a top-level `fn`, `record`, `export` or binding is
    that declaration's documentation. A plain `#` stays an ordinary comment.
  - `mzs lsp` shows it on hover and in completion, for the file's own names and for the
    exports of an `include … from` module. Completion after `lib.` works while the file
    is still being typed.
  - `mzs doc [--json] [path…]` prints each file's declarations with their signatures and
    doc comments, exported names first. `--json` emits the `modules` shape of the
    standard library's own documentation (SPEC §3.2, §15.4).
- **Warning codes, suppression, and seven new warnings** (RFC 0019, part 1).
  - Every warning has a stable code, printed in brackets after the message, and as the
    `code` of an LSP diagnostic: `… never used [unused-variable]`. `Warning.Code` carries
    it in the Go API.
  - `# mzs:allow code` allows a code on the line it follows, or on the next line when it
    stands alone. `Options.AllowWarnings` allows a code everywhere, before
    `StrictWarnings` sees it.
  - New: `unused-variable` (a function's local that is never read), `unreachable`,
    `constant-condition`, `duplicate-key`, `self-compare`, `empty-else` and
    `empty-ensure`. A host with `StrictWarnings` set may see a program that compiled
    before fail now, and can allow the new codes (SPEC §17, §21.1).

- **Dict and array rows that their neighbours already had** (RFC 0016, part 1).
  - **Dicts** gain `reduce(init)`, `count`, `none`, `sum`, `min_by`, `max_by`, `group_by`
    and `partition`, with closures that take `(k, v)`. They also gain `map_values`, which
    keeps a record's label, plus `pick` and `omit`.
  - **Arrays and ranges** gain `mean`, `median`, `product`, `transpose`, `rotate`,
    `chunk_while`, `accumulate` (the running `reduce`) and `bsearch`.
  - `avg` and `average` now suggest `mean` (SPEC §12.3, §12.4).
- **Time and crypto rows** (RFC 0016, part 5).
  - `strftime` gains `%s` (unix seconds), `%L` (milliseconds) and `%f` (microseconds), and
    a time has `ms`, its unix milliseconds.
  - `time.mono()` is seconds on a monotonic clock, for timing a step. It needs
    `Options.Now`, as `time.now` does.
  - `crypto` gains `sha512` and `sha384`, and `hmac` signs with either.
  - `crypto.random(n)` gives `n` secure random bytes in hex. For embedders: it reads a new
    `Options.CryptoRand io.Reader` and is absent without it, because `Options.Rand` may be
    seeded. The CLI's `--rand` sets it from the operating system, never from the seed
    (SPEC §12.8, §12.16).
- **Number rows and math members** (RFC 0016, part 4).
  - `div(a, b)` is floored division, the partner of `%`, so `div(a, b) * b + a % b == a` while the arithmetic stays in int64
    and `div(-7, 2)` is `-4` where `-7 / 2` is `-3`.
  - `sign` gives `-1`, `0` or `1`; `gcd` and `lcm` take ints and are never negative;
    `is_nan` and `is_inf` are the IEEE tests, which `==` cannot be.
  - `math` gains `asin`, `acos`, `sinh`, `cosh` and `tanh`, and the constants `inf` and
    `nan`, the two IEEE values that have no literal (SPEC §12.5, §12.8).
- **String rows for text that has to fit** (RFC 0016, part 3).
  - `trim`, `trim_start` and `trim_end` take an optional cutset, a set of runes:
    `"xxhixx".trim("x")` is `hi`.
  - `take` and `drop` count runes, as on an array.
  - `truncate(width, tail = "…")` and `wrap(width)` measure display columns, so CJK and
    emoji text fits its column. `wrap` reflows the text as one paragraph.
  - `indent(prefix)` prefixes every line that has something on it.
  - SPEC §21.1 now promises that a valid call stays valid, which lets a row gain an
    optional parameter (SPEC §12.2).
- **Seq rows for streaming pipelines** (RFC 0016, part 2).
  - `zip`, `concat`, `uniq`, `each_slice` and `each_cons` are lazy. `zip` stops with the
    shortest, because a seq may be endless, and `each_slice` / `each_cons` given a closure
    walk the sequence as on an array.
  - `last`, `min_by`, `max_by`, `tally` and `group_by` are terminals.
  - The rows that remember charge what they keep to `MaxCollection` as it grows, so
    `uniq` over an endless source of distinct keys ends on the cap (SPEC §12.14).
- **The `args` module.** `include args` gives a script command-line flags of its own,
  declared in one dict: `args.parse({width: 800, force: {default: false, short: "f"}})`.
  The kind of each default decides the conversion: int, float, string, bool with
  `--no-x`, an array for a repeated flag, or `nil` for an optional string. Short flags
  combine, `--` ends the flags, and `--help` prints a usage built from the same dict, which
  `args.usage` also returns. A usage error writes the message, with the near miss, and the
  usage to stderr and exits 2. With `{exit: false}` it raises an `argument` error with
  `data: {flag, reason}` instead. The module reads `$ARGV` and needs no host option (SPEC
  §12.21, RFC 0017).
- **The `path` module, and the rest of `io`.** `include path` takes file names apart and
  puts them together — `join`, `dir`, `base`, `ext`, `stem`, `clean`, `split`, `rel`,
  `is_abs` and `match`, a shell glob whose `**` crosses directories. It is lexical and
  always `/`, never looks at a disk, and needs no host option. `io` gains `stat` (`{size,
  dir}` or `nil`), `walk` (every path under a directory as a lazy seq, depth-first and
  sorted, never entering a symbolic link), and `rm` (one name, never recursive; `false`
  when it was not there), `mkdir` (with parents) and `mv`. For embedders: `FileSystem`
  is unchanged, and the four new members are backed by optional interfaces —
  `LinkStater` for `walk`, `FileRemover`, `DirMaker` and `FileMover` for the other three —
  of which the last three also need the new `Options.FSMutations`, so no existing host
  hands scripts `io.rm` on upgrade. A member the host did not grant is absent and a compile
  error that names what is missing. The CLI grants all of them; the new `--read-only`
  (on `mzs` and `mzs test`) takes back `write`, `append`, `rm`, `mkdir` and `mv` for one
  command (SPEC §12.13, §12.20, §13.2, §14.3, §15; RFC 0015).
- **`test` grows up.** Five members join `case` and `eq`: `test.ne`; `test.near(a, b, eps)`
  for floats (`1e-9` by default; NaN is near nothing); `test.raises(kind) { … }`, which
  fails unless the block raises — an error of that kind, when named — and answers the
  error dict, so a case goes on to its message and data; `test.skip(reason)`, which ends a
  case as skipped (not failed, not catchable, `ensure` runs) or, outside a case, the rest
  of the file; and `test.group(name) { … }`, which reports its cases as `name › case`.
  `mzs test` gains `--filter <regex>` (on the full name; a case left out is not run),
  `--fail-fast`, `--json` (one object per case, then a summary; the scripts' own output
  goes to stderr), `--now <rfc3339>` (`--time` with a fixed clock) and `-v`. A case's
  output is now held until it is over and printed under it when it fails, or always under
  `-v`, instead of being interleaved; the summary counts skips, which do not fail a run.
  For embedders: `TestCase` gains `Status`, `Group`, `Reason`, `Line`, `Col`, `Output`,
  `RestOfFile` and `FullName()`, and `Options.Test` (`Filter`, `FailFast`, `Quiet`, `Capture`, `Verbose`)
  asks for what the CLI does; `ErrFailFast` is what a fail-fast Run ends with. The zero
  `Options.Test` is the module as before (SPEC §12.18, §13.2, §15.2; RFC 0014).
- **The `csv` module.** `include csv` reads and writes RFC 4180: `csv.parse(s)` gives arrays
  of fields, `{header: true}` dicts in the header's order, and `csv.rows(io.lines)` the same
  records as a seq read one at a time, so a file larger than `MaxCollection` streams
  through. `csv.str(rows)` writes a document (a header from the first dict's keys) and
  `csv.line(row)` one record. Options: `sep`, `header` (also an array of names), `strict`,
  `trim` and `comment`. Every value read is a string; quotes, doubled quotes and line
  breaks inside quotes are handled, a byte-order mark is dropped, and a field is quoted
  when written only where it has to be. Malformed input is the new error kind `csv`, with
  the line and column in the message and in `data`. Like `json` and `url`, it needs no
  host option (SPEC §12.19, §13.5; RFC 0013).
- **Record fields across files.** With `Options.CompileIncludes`, which the CLI sets,
  `Compile` reads each `include … from` at the top level of a file through the host's
  loader and learns the fields of the records the module exports: `m.amount`,
  `m.amount = v` and the record pattern `money.Money {amount} ->` then work on a library's
  shape as on one of the file's own, with the same compile-time checks. Only names are
  kept — each run still loads and runs the module — a read that fails is no compile error
  (the include fails when it runs, as before), an include inside a block is not read, and
  a function the file can see keeps `m.amount` as its call, with a warning naming the
  field. The option is off by default, and without it nothing about includes changes
  (SPEC §7.8, §8.15, §13.2; RFC 0003).
- **Writing a record field.** `m.amount = 2` writes a field the way `m.amount` reads it, in
  place, with the label kept; every compound operator works (`m.amount += 10`,
  `m.note ??= ""`), and a field is a destructuring target (`p.x, p.y = [3, 4]`,
  `{a: p.x} = d`). The name is checked where the file compiles — `m.amout = 2` is
  `syntax: cannot assign to '.amout': not a record field; did you mean '.amount'?` — and at
  run time the receiver must be a record whose declaration has the field: a plain dict, or
  a record of another shape, is a `type` error. A field write never adds a key, so a
  removed entry is a `key` error rather than a write that grows the shape back; adding a
  key stays `d["k"] = v`. Before this, `x.name = …` was a syntax error for every name
  (SPEC §4, §7.8, §8.8; RFC 0003).
- **Dict patterns.** `{name, age: a} = user` takes a dict apart by key, `{"content-type": ct}`
  names a key that is not a word, `{data: {reason}}` and `[id, {name}]` nest, and `**rest`
  binds the entries no key names as a new plain dict. Every key named must be present —
  a missing one is the `key` error `fetch` raises — and keys not named are ignored. In a
  `match` arm `{kind: "paid", total: t} ->` fires on any dict with those keys whose values
  fit, a missing key being the next arm; `{age: in 18..65}` asks membership and `**`
  skips the rest. A `for` variable may be a pattern: `for [id, row] in pairs`,
  `for {name} in users`, `for k, {total} in by_user`. The LSP outline lists every name a
  top-level destructuring binds (SPEC §4, §5.3, §8.15; RFC 0002).
- **Record shapes in patterns.** `Money {amount, currency: "EUR"} ->` fires when the subject
  was built by that `record` and fits the dict pattern after the name; it nests, as in
  `Refund {of: Money {amount}}`. The keys are checked against the declaration at compile
  time — `Money {amout}` is `syntax: record Money has no field 'amout'; it has amount,
  currency`. `Name {…}` is a record pattern only when `Name` resolves to a record; any other
  name keeps the call-with-a-trailing-closure reading it had, so `choose {it} ->` is
  unchanged. A record an included module exports is matched as `money.Money {…}`
  (above) (SPEC §5.3, §8.15; RFC 0002).
- **Rest elements and spread.** `head, *tail = xs`, `*init, last = xs` and `a, *mid, z = xs`
  bind the positions no other target takes as a new array; in a `match` arm
  `["GET", *path] ->` binds them and `[first, *] ->` skips them. At a call `f(*xs)` passes
  an array's or a range's elements as positions and `f(**opts)` a dict's entries as named
  arguments — a parameter given twice is an error, never last-wins. In literals `[*a, x]`
  concatenates and `{**defaults, k: v}` copies entries in order, a later one overwriting in
  the earlier one's place, into a plain dict. A seq is refused (`*s.take(n).array`), and
  `**kw` as a parameter stays reserved. Every new form was a syntax error, so this is
  additive; the one parser change it needs — a line starting with `*` that begins a target
  list starts a new statement instead of continuing the line before — changes no program
  that parsed (SPEC §4, §8.15, §8.16, §20; RFC 0001).
- **`parse_int` and `parse_float`**: a conversion that can say no. `"12abc".parse_int`,
  `"".parse_int` and `"1e400".parse_float` are `nil` where `int` and `float` answer `12`, `0`
  and `0.0`, so a program reading a CSV column or a query parameter can tell `0` from
  garbage without a regex in front of every conversion. `parse_int(s, base)` takes a base
  2–36, or `0` for the `0x`/`0o`/`0b` prefix of a literal; a value outside `int64` is `nil`,
  never a lossy Float. A non-string argument is a `type` error — `x?.parse_int` handles a
  missing value. `int` and `float` are unchanged (SPEC §12.7; RFC 0008).
- **`eprint` and `eprintln`** write to `Options.Stderr` exactly as `print` and `println` write
  to `Options.Stdout`, so a filter in a pipeline can report a skipped row or a summary
  without corrupting the data it emits. A nil `Stderr` discards, so the zero `Options` stay
  silent; the CLI wires it to fd 2, and `mzs test` passes it through. `engine.Options`
  gains `Stderr` so a bot can capture them too. `debug` stays on stdout (SPEC §12.1,
  §13.6; RFC 0012).
- **Error traces.** An uncaught runtime error raised inside a function prints its call
  sites under the caret — `in c, called from st.mzs:2:10`, innermost first, a recursion
  collapsed to one line with a count, eight lines at most — and `--no-trace` turns that off.
  A failed `mzs test` case prints the calls inside the case. `mzs.FormatTrace` is the
  rendering, for a host that wants the same lines (SPEC §8.11, §15; RFC 0009).
- **A memory budget.** `Options.MaxMemory` bounds the bytes one Run holds *live* in script
  values (default 64 MiB; negative disables), which the per-operation caps could not: an
  array of a thousand 1 MB strings broke neither and ran until the clock stopped it with
  the process at 1.5 GB. Exceeding it is `ErrMemory`, `Kind == "limit"`, uncatchable, exit
  code 3. It is enforced by accounting and a reachability walk over the Run's own values —
  deterministic, per Run, never the Go runtime's opinion — so a loop that allocates and
  drops runs forever under it and a live set that grows ends. `Result.PeakMemory` reports
  the most a walk found live; the CLI gains `--mem <size>` (`64m`, `1g`; `0` disables) on
  `mzs` and `mzs test`, and `--stats` prints the peak (SPEC §14.2; RFC 0011).
- **A search path for libraries.** `include money from "money"` — a path with neither `./`
  nor `../` — is a *library name*, looked for on `$MZSPATH` (the `~/.mzs/lib` default when it
  is unset), in either of two layouts: `money.mzs`, or `money/main.mzs` for a library that
  outgrew one file. A path with `./` or `../` keeps meaning exactly what it meant: a file
  beside the including one. This is what makes a library reusable between projects without
  every file naming its neighbour by a relative path. CLI only — the core still asks
  `Options.ModuleLoader` (SPEC §12.8, §15).
- **A root per directory tree.** The confinement that kept a script inside its own directory
  now travels with the file doing the including: a library is rooted in the search directory
  it was found under, so it reaches its own neighbours and nothing above them — a vendored
  library inside a project cannot read the project (SPEC §15).
- **`CHANGELOG.md` and SPEC §21**, the compatibility promise this file is the log of. CI
  checks that `mzs --version`, the newest version section here and every version README and
  `docs/` print are one string.

### Fixed

- **One Run of an untrusted script costs what its `Options` allow, and no more.** Four holes
  an audit found with a proof of concept each (SPEC §11.2, §11.4, §13.4, §14.1):
  - *Patterns built at run time were free and cached without bound.* `regex()`, `Ctx.Regex`
    and `Ctx.RegexOf` refuse a pattern longer than the new `Options.MaxRegexBytes` (default
    4 KiB) as a catchable `regex` error, before compiling it; a compile costs a step per
    byte and its program is charged to `MaxMemory`; the shared cache is bounded in bytes
    as well as in entries. 256 patterns of 200 KB used to leave 2.8 GB in the `Interp`.
  - *One regex call could run for minutes past `Timeout` and `StepBudget`.* A call — a
    `~`, a `replace` with every match it makes, a `split`, `matches`, `count` — spends one
    `RegexSteps` budget, not one per match, and its backtracking is charged to `StepBudget`
    (one step per sixteen), so the deadline and the context interrupt it mid-search.
    `("a" * 40000).replace(/a(?=[^z]*z|)/, "b")` took 11 s in 19 steps; it is now a
    `regex` error in milliseconds.
  - *A host call could outlast `Timeout`.* `Ctx.Context()` carries the Run's deadline, and
    when `Ctx.Blocking` returns past it the Run ends at that call with `ErrTimeout`,
    whatever the host function answered.
  - *A replacement was built in full before it was checked.* `"a" * 2000` replaced with a
    1 MB string allocated 2 GB in 14 steps before failing the `MaxStringBytes` check; the
    replacement now stops at the cap as it is built. `matches`, `count`, `last_index` and a
    regex `split` stop one match past `MaxCollection` instead of materialising every match.
- **A write into a module stays in the Run that made it.** A module is a dict a script may
  write to, and `include` handed every interpreter in the process the same built-in table:
  `json["parse"] = 1` in one Run broke `json.parse` in every interpreter after it, and a
  write into a host module (`RegisterModule`) stayed for the next Run of that `Interp`.
  Each `include` now gets its own copy (SPEC §14.3).

### Changed

- **`Options.RegexSteps` is a budget per call, not per match**, and what a call spends
  counts against `StepBudget` too. A `replace` or `split` with a backtracking pattern over a
  long subject can now run out where it used to pass; raise `RegexSteps` for it. The
  overrun is still a catchable `regex` error, and its message names the budget: `regex step
  budget exceeded (200000 steps)` (SPEC §11.2).
- **New `Options.MaxRegexBytes`** (default 4 KiB) bounds a pattern compiled while a Run
  runs. A string pattern to `replace` is found literally and compiles nothing, so it is not
  bounded by it (SPEC §11.4).
- **Limit errors say which limit they are, to `errors.Is`.** A regex budget overrun and a
  pattern over `MaxRegexBytes` wrap the new `ErrRegexLimit` and `ErrBudget`, and stay
  catchable. A Run ended by its context wraps the context's cause as well as `ErrCanceled`,
  and one whose context's deadline passed is `ErrTimeout` too (SPEC §13.5).
- **`Ctx.Context()` has the Run's deadline**, with `ErrTimeout` as its cause, so a host
  function that waits on it ends when the Run's time does (SPEC §13.4).

- **An unknown `strftime` directive is an error** — a deliberate break (SPEC §21.4, audit
  B6). `t.strftime("%G")` used to answer `%G`, so a typo surfaced only in the output; it is
  now an `argument` error naming the directive, and so is a layout that ends in a lone `%`.
  Write `%%` for a literal percent sign.

- **Everything after the script path is the script's** — a deliberate break (SPEC §21.4).
  `mzs` used to read its own flags anywhere on the command line, so `mzs resize.mzs --width
  800` failed with `unknown flag --width` and `mzs s.mzs --json` turned on mzs's `--json`.
  Now mzs reads flags only before the script path, and everything after it reaches the
  script as `$ARGV`, as in every other interpreter. With `-e`, the first positional starts
  `$ARGV` instead of being refused as a script file. A `--` right after the script path is
  still dropped, so `mzs s.mzs -- --width 800` gives the script what it gave before. A `--`
  further along now reaches the script: `mzs s.mzs a -- b` gives `["a", "--", "b"]`. A
  script that exits 2 while an argument after it spells a long mzs flag gets a one-line
  note saying where the flag went. Put mzs's flags before the script: `mzs --json s.mzs`.
- **A CLI flag that takes no value refuses one** — a deliberate break (SPEC §21.4). `mzs` and
  `mzs test` used to accept `--no-io=false` or `--fail-fast=no` and act on the flag,
  ignoring what followed the `=`, which is the opposite of what was typed. Such a command is
  now a usage error (exit 2) that names the flag: `flag --read-only takes no value, got
  "--read-only=false"`. Flags that take a value — `--timeout=5s`, `--rand=7` — are
  unchanged.
- **A dict literal written as a `match` arm is a dict pattern** — a deliberate break (SPEC
  §21.4). `{a: 1} ->` used to fire only on a subject *equal* to `{a: 1}`; it now fires on
  any dict whose `"a"` is `1`, whatever else it holds, and `{} ->` fires on any dict rather
  than only the empty one. A name in value position binds instead of being read, so
  `{k: limit} ->` binds `limit` where it used to compare with it. The same holds for a
  dict literal that is an element of an array arm, `[{a: 1}] ->`. To keep the old meaning,
  parenthesise: `({a: 1}) ->` compares with the dict, `{k: (limit)} ->` with the variable.
  An arm that spreads, `{**defaults} ->`, binds the subject's entries instead of comparing
  with a copy, and `{**defaults, a: 1} ->` no longer compiles — a pattern's rest comes
  last; parenthesise both to compare. A brace that is not the whole pattern —
  `{a: 1}.len ->`, `{a: 1} in xs ->` — is the operand it always was (SPEC §5.3, §8.15;
  RFC 0002).
- **`Money {x} ->` and `Money {} ->` on a record name are record patterns** — a deliberate
  break (SPEC §21.4). They used to call the constructor with a trailing closure and compare
  the subject with the record that built — which held that closure, so the arm could never
  fire. They now ask for the shape; the name of anything that is not a record keeps the
  old reading (SPEC §8.15; RFC 0002).
- **A destructuring that does not fit writes nothing.** `a, [b, c] = [1, 2]` used to
  write `a` before failing on the nested pattern; every value is now read before any
  target is written, at every depth, so a nested container a target writes into is read
  as it was and an error leaves every target as it stood (SPEC §8.15).
- **The error dict has `file`, `col` and `stack`** — a deliberate break (SPEC §21.4). `else
  (e)` binds `message, kind, file, line, col, stack` (and `data`), so `e.len` is 6 where it
  was 3 and `e.json` and `e.keys` grow to match. `stack` is `[{fn, file, line, col}]`, one
  call site per entry, `[]` at the top level (SPEC §8.11; RFC 0009).
- **`mzs.Frame` has a `File` field** — a deliberate break (SPEC §21.4). A frame names the file
  its call was written in, so frames in an included module are attributable. A positional
  literal `mzs.Frame{"f", 1, 2}` no longer compiles; a keyed one does (SPEC §13.5).
- **An error in an included module is positioned in the module.** A function a module
  exports used to run with the importing file current, so its errors paired a module line
  with the caller's file name and the CLI drew the caret from the wrong source. It now runs
  with its own file, and the CLI shows the module's line (SPEC §8.11, §15).
- **Limit errors carry a stack and a position.** The step budget, the timeout, a cancel,
  the memory budget and the size caps used to reach the host with an empty `Stack` and,
  inside a function, positioned at the program's first line. They now carry the frames
  they were raised under and the position of the statement that ran out (SPEC §8.11).
- **The zero `Options` now bounds memory** — a deliberate break (SPEC §21.4). A program
  that legitimately holds more than 64 MiB of live values under default options now ends
  with `limit: memory budget exceeded`. Restore the old behaviour with `MaxMemory: -1`
  (`mzs --mem 0`), or raise the bound to what `Result.PeakMemory` reports. A Run that
  never comes near the budget pays only the bookkeeping of its roots — no allocation and
  no walk (SPEC §14.2, §14.4).
- **A function you can see wins in method position too** — a deliberate break (SPEC §21.4).
  `x.f(y)` now tries a binding named `f` that holds a function (a `fn`, a closure, a
  parameter), then a host function installed with `Register`, and only then the stdlib
  table — the order `f(x, y)` always used. So `fn sum(xs) { 99 }; [1, 2].sum` is `99`
  where it was `3`, and the promise of §21.2, that a name the library adds can only
  collide with a local and the local wins, holds for method calls as well. What can
  change: a program with a function or parameter spelled like a stdlib row and called in
  method form — `fn pick(xs, filter) { xs.filter(filter) }` now calls the parameter, and
  `fn sort(xs) { xs.sort }` now recurses. A host that registered a function spelled like a
  row now answers that row in method form as well (`Register("upper", …)` takes
  `"x".upper`). Rename the function, the parameter or the host function. A
  binding holding no function (`count = 0`) leaves the row alone, a record's own field
  still comes first, and `x in c` still asks the `has` row (SPEC §4.3, §8.7; audit B9).
- **A gated name says which option it needs.** `now()`, `rand()`, `uuid()`,
  `xs.shuffle` and `xs.sample` without the capability used to answer with a suggestion of
  the very name that failed (`undefined function 'now' (did you mean 'now'?)`). They now
  name the option — `it needs a clock, and the host did not install Options.Now (mzs
  --time)` — the way `include time` already did, and no suggestion is ever the name
  itself. A name removed with `Unregister` is not reported as gated (SPEC §17).
- **The example in `mzs test --help` runs.** It multiplied a `decimal(…)` call, and a
  module is never callable; it is SPEC §12.18's `decimal.times(decimal.of("10.00"), 3)`
  now, and a test runs the help text's example so it cannot drift again.
- **SPEC §4's grammar spells a dict with braces.** `Collection` still showed the earlier
  draft's `[a: 1]` form, which D3 and the parser have refused since 0.1.0.
- **An include may not leave its tree through a symbolic link.** The confinement is enforced
  by the read (`os.Root`) rather than by the spelling of the path, so a link that is
  lexically inside the root and leads outside it is refused with the same message as a
  written `../` that leaves; an absolute link is refused with it. A link that stays inside
  the tree is followed as before. A library kept elsewhere is reached by putting its own
  directory on `$MZSPATH` (SPEC §15).
- **A library that is there and cannot be read is an error, not an absence.** The search no
  longer passes over a candidate whose read failed — a permission, an I/O error, a link out
  of the tree — because the next directory's answer would be a different library under a name
  this one already claimed.
- A refusal to load a module now names the spelling that was meant: a library that is not
  found says where it looked, `"text.mzs"` says to write `"text"` or `"./text.mzs"`, and a
  library name with `..` in it is refused with the `./` form that may climb.

## 0.1.0

The first version: the language as [`SPEC.md`](SPEC.md) describes it, the CLI around it, and
the Go API to embed it. `go.mod` has no `require` and never will (I1).

### The language

- Values: int, float, string (runes, immutable), bool, nil, array, dict (insertion-ordered),
  regex, function — and `record` for a name over a dict shape.
- One semantics, no modes: `{ … }` is a closure everywhere except operand position, `[ … ]`
  is always an array, `7 / 2` is `3`, only `nil` and `false` are falsy.
- Every form has a value: `if`, `while`, `for`, `match`, `try` — and statement modifiers.
- `match` with patterns: literals, ranges, `in`, regexes, record shapes, destructuring arms.
- Errors as values: `try … else … ensure`, `raise`, `assert`, `exit`, and a closed list of
  error *kinds* to branch on rather than prose.
- Destructuring in assignment, `match` arms and `for` headers; heredocs (`<<~TAG`, `<<~'TAG'`);
  named arguments; `*rest` parameters; anonymous `fn` and `(…) -> { … }`.
- `async fn` and the waits — `t.await`, `t.timeout`, `t.cancel`, `tasks.all`, `tasks.race`,
  `sleep` — with one goroutine of a Run evaluating at a time, so no value needs a lock.
- Regex with two backends behind one interface: RE2 where it is safe, a bundled backtracking
  engine with Unicode `\b` and lookaround where it is not.

### The standard library

One flat namespace reached by UFCS (`x.f(y)` ≡ `f(x, y)`): strings, arrays, dicts, numbers,
ranges, sets over arrays, and `seq` — the lazy sequence for input that does not fit in memory.
Modules, each `include`d by name and nothing ambient: `json`, `math`, `time`, `date`, `http`,
`tasks`, `io`, `decimal`, `crypto`, `url`, `test`.

### The tools

- `mzs` — one-liners (`-e`), scripts, pipes, line mode (`-n`/`-l`), `--json`, `--bool`,
  `$vars`, the REPL with history and completion.
- `mzs fmt` — one spelling of a program, nothing to configure; it refuses rather than rewrites
  when it cannot promise the tree and the comments survive.
- `mzs test` — the `*_test.mzs` files, each in its own Run.
- `mzs lsp` — the compiler's own diagnostics in an editor, plus the VS Code extension.

### Embedding

`mzs.New`/`Compile`/`Run` with an immutable, goroutine-safe `*Program`; host values bound
rather than substituted into source; and a sandbox that is a set of `Options` fields — no
clock, no RNG, no filesystem, no module loading unless the host hands it over. Every run is
bounded by a timeout, a step budget, a call depth, a task count and a collection size, and no
limit is catchable.
