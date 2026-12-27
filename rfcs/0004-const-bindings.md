# RFC 0004 — `const`: a binding that cannot be reassigned

**Status:** Landed (#46, #47, #49) · **Area:** language · **Depends on:** — · **Audit:** L9

## Summary

Add `const name = expr`: a binding that every later assignment to is a compile error.
Treat names introduced by `fn` and `record` declarations the same way, first as a warning.

## Motivation

`=` assigns to "an existing binding found anywhere in the chain" (SPEC §8.2). That is what
makes `x = 0; if c { x = 1 }` work, and it has a cost:

```
rate = 0.2
fn total(items) {
  rate = items.len > 10 ? 0.1 : 0.2     # meant a local; rewrote the file's rate
  …
}
```

The fix is `:=`, but nothing tells the author one was needed — the program runs, and the
next call sees a different `rate`. The same goes for declarations:

```
fn f() { 1 }; f = 2; f      # 2 — a hoisted function, silently replaced by an int
```

A module's `export rate = 0.2` is the sharpest case: it is a constant in every sense except
that any function in the file can reassign it by accident.

## Design

```ebnf
BareStmt   = … | ConstStmt ;
ConstStmt  = "const" ConstTarget { "," ConstTarget } "=" Expr ;
ConstTarget= IDENT
           | "{" … "}" ;                 (* RFC 0002's dict target, with IDENT leaves only *)
ExportStmt = "export" ( FnDecl | RecordDecl | Assignment | ConstStmt | IDENT ) ;
```

`const` is a **positional** keyword, like `record` and `async` (§3.5): it is a keyword only
as the first token of a statement followed by an identifier or `{`, so a variable called
`const` keeps working. An array pattern is deliberately not a `ConstTarget`: `const [i] =
[7]` is already a valid program — an index assignment into a variable named `const` —
and it keeps that meaning. Positions are bound with the comma form, which is unambiguous
because `const a,` can only start a statement: `const head, tail = pair`. `const {a}` is
free, since a call with a trailing closure cannot be assigned to.

**Semantics.**

* `const x = e` evaluates `e` and creates `x` in the current scope, as `:=` does (it
  shadows, never assigns outward).
* Any `=`, compound assignment, or destructuring that would write to that binding is a
  **compile error** — wherever it stands in the binding's scope, **before or after** the
  `const` line. That includes function bodies: in `fn set() { rate = 2 }; const rate = 1`
  the hoisted `set` is declared first, and its `=` still reaches `rate` once it is called,
  so it is refused. The check runs after the whole scope is parsed, over every nested body
  whose `=` would resolve to the const (no parameter, `:=` or `const` of the same name in
  between): `syntax: cannot assign to const 'rate' (declared at 1:28); use ':=' for a new
  local`.
* The binding also carries the flag at run time, and an assignment that reaches it raises
  the same message. The compile check is meant to make that unreachable; the guard is what
  keeps the guarantee if a future feature resolves a name the compile pass cannot see.
* `:=` in an inner scope may still shadow it. That is the explicit spelling, and the
  message above recommends it.
* `const` is about the **binding**, not the value: `const xs = []; xs.push(1)` is legal.
  There is still no frozen value (§7.8, I4).
* `const` may only bind identifiers — `const $x = 1` and `const d["k"] = 1` are syntax
  errors. Host globals are the host's.
* `const a, b = pair` and `const {x, y} = d` make every name they bind constant. (An
  array pattern is not a `ConstTarget`, above.)

**Declarations.** A name bound by a named `fn` or by `record` becomes const as well. Since
that refuses programs that run today, it lands in two steps (§21.4): a **warning** in the
release that adds `const` (`'f' is a function declared at 1:1; assigning to it replaces
it`), and an error in the next MINOR.

**A companion warning.** Independently of `const`, the compile pass warns when a function
body assigns with `=` to a binding of an *enclosing function or file* scope without having
read it first in that body:
`warning: '=' assigns to 'rate' declared outside this function; use ':=' for a local`.
Counters (`n = n + 1`, `n += 1`) read first and stay silent. This catches the accident for
bindings nobody thought to mark.

## Compatibility

`const X = 1` is `syntax: unexpected 'X' after statement` today, so the statement is
additive. The declaration rule is a deliberate break, staged as above.

Both new warnings change nothing a program means (§21.2) — **except under
`Options.StrictWarnings`**, which promotes every warning to a compile error, so a host
running strict would see programs stop compiling in the very release meant to be the
gentle step. So the warnings land with the warning codes of RFC 0019, and for one MINOR
`StrictWarnings` does not promote these two codes; the release after promotes them like
any other. Both steps are named in `CHANGELOG.md`.

## As landed

**Part 1 (#46, 0.6.0)** is the `const` statement as designed above: the grammar, the compile
check over every write before or after the line, the run-time guard, `export const`, `mzs fmt`
and the editor's hover and outline. Two choices the design left open were settled on the
conservative side:

* A const must be the **first** binding of its name in its scope. `x = 1; const x = 2` is a
  compile error rather than a const that something earlier already writes.
* A `:=` of the name in the **same** scope as the const is refused too, since it would
  replace the binding the const made. An inner scope's `:=` stays legal.

`ConstTarget` also takes `*IDENT`, so `const head, *rest = xs` works: a rest element binds a
name like any other leaf.

**Part 2 (#47, 0.7.0)** is the two warnings, with codes `StrictWarnings` leaves alone for
this one MINOR:

* `assign-to-declaration`: `'f' is a function declared at 1:4; assigning to it replaces it`,
  for every write the const check refuses, aimed at a name a named `fn` or a `record`
  bound. That includes a second `fn` or `record` of the name and a `:=` of it in the same
  scope; an inner scope's `:=` and a parameter stay new bindings. A function body that runs
  later counts, as it does for a const. A `fn` or `record` is a declaration only for a
  binding in its own function. One inside a function body that writes a binding outside
  that function is not: which binding it writes, and which writes come after it, depend on
  when the body is called, which the compiler cannot see. Part 2 first tried carrying such
  a site to the outer binding, and each attempt left a case where source order or call
  order picked the wrong code. That write is decided like any other function-body write:
  a `const` it reaches is still an error and a `fn` or `record` it reaches is still
  `assign-to-declaration`, and otherwise it is `assign-outward` unless the function read
  the name first. A `fn` or `record` in a closure records no declaration site for a binding
  outside the closure, not even its own function's: which binding it writes depends on when
  the closure runs, and a site recorded early can name a binding it never writes. A later
  write to that binding is then not reported; missing it is the safe side, because 0.8.0
  makes the warning an error. When such a declaration reaches its named function's own
  binding, neither it nor that later write is reported. In every other case the warning
  sits on the declaration that reaches outward, and renaming it is the fix. A `fn` or
  `record` that binds a name nothing bound yet when its function is compiled is decided
  when the binding settles: if one declared further out receives it, it is
  `assign-outward`, and a later write to the name in that function is not reported
  (renaming the declaration is again the fix); if it stays a local, a later write is
  `assign-to-declaration`.
* `assign-outward`: a plain `=` (or a destructuring `=`, or a nested named `fn` or
  `record`) in a named `fn`'s body writing a binding outside that function, with no read of
  the name earlier in the body. A compound operator reads its target before its value
  runs. The design
  says "a function body"; part 2 takes the narrower reading: a **closure** inside a function
  is part of that function's body, so `xs.each { (x) -> found = true }` setting a flag of
  the function it is in is not reported, nor is a closure at file scope writing a file
  name. A closure is how mzs spells a callback, and writing the enclosing function's
  variables is what it is for; the accident this warning is about is a named function
  reusing a name it meant as a local. A `for` header's names are loop variables and are not
  reported either. "Earlier" is source order: a read in a branch that did not run still
  counts. Like the const check, the write is decided once every scope around it is known:
  it is reported when the nearest binding outside the function receives it, including a
  file name bound below the function, and not when the function itself binds the name
  anywhere (a closure's `x = 1` before the function's own `x := 2` may run either way, and
  is given the benefit of the doubt).

**Landed in part 3 (#49, 0.8.0):** `StrictWarnings` promotes both codes like any other, and
an assignment the compile pass resolves to a declared name is a compile error worded as a
const's: `cannot assign to function 'f' (declared at 1:4); a declared name is constant, so
use ':=' in an inner scope or another name`. Two choices were left open here and settled on
the conservative side:

* **A second declaration stays legal.** `fn f() { 2 }` after `fn f() { 1 }` (or a second
  `record P`) replaces the first with the `assign-to-declaration` warning rather than an
  error. The REPL compiles a session's history as one program, so refusing it would make
  "write the function again" — the edit loop at the prompt — a compile error. Every other
  write (`=`, a compound operator, a destructuring, `include`, a same-scope `:=`) is
  refused.
* **No run-time flag.** A const's binding is guarded at run time as well; a declaration's is
  not. The compile pass refuses every write it resolves, and a flag on the hoisted binding
  would refuse the declaration statement's own second write (§8.2) or need a second kind of
  flag to tell the two apart.

Part 3 also narrows the shadowed-`defined` test of the assign-outward read walk, which
the post-merge review of #47 found to be unit-wide. A parameter named `defined` in an
unrelated function made `defined(j).k()((k = 0))` stop the walk at `defined(j)`, so the
callee's read of `k` was missed and a false `assign-outward` reported — fatal under
`StrictWarnings` now that the code is promoted. A binding of `defined` shadows the builtin
only for calls inside the scope that holds it: a parameter or field reaches the defaults
after it, the functions (`{ … }`, `fn` or a record constructor) its own and earlier defaults build
(not an anonymous one called on the spot, which runs at once, nor a named `fn` or a record called on the spot whose name nothing in the unit reads or exports, though an `async fn`'s body still runs later unless the call is awaited on the spot with `.await` or `await(…)` and nothing in the unit or the host takes that name; a record field named `await` takes it only in the defaults after it and what they build, and in what its own and earlier defaults build to run later), and the body (parameters bind
in order, §8.7); a loop's names its body; a rescue variable its fallback; the names an array,
dict or record arm's pattern or guard binds its guard and body (a value arm's guard binds in the
enclosing scope); an assignment's or
declaration's name its innermost block, a default's its function, or the file. A binding in
a function's body also reaches the functions its defaults built, which run in the same call
scope.

**Left for a later RFC:** a module that `include … from` loads during a run is compiled then,
and its warnings are not handed back to the host or printed by the CLI; `mzs --check`
checks only the file it is given, and a module that resolves includes through its entry's
root may not compile on its own. A loader that surfaces a module's warnings, or a
recursive `--check`, needs a new host API and belongs in the next audit pack.

## Alternatives

* **`let`/`var` everywhere** — make declaration explicit. Destroys G1: a one-liner would
  need a keyword per variable. `const` is opt-in.
* **`UPPER_CASE` means constant** (Ruby). Meaning from spelling is a mode; SPEC §12.8
  already says "there is no `CONST` kind".
* **Deep freeze** (`freeze`). A second model of change for every collection row, and a
  run-time error class where this RFC has a compile-time one. Explicitly out (§7.8).

## Open questions

* Should `export name = …` be const **by default**? Almost certainly what authors mean, but
  it is a break with no staging path other than a warning cycle.
* Loop variables (`for x in xs`) — const within the body? Other languages go both ways.

Part 1 takes the conservative answer to both: `export name = …` stays an ordinary binding,
and a loop variable is not const. Either can still become a staged change later.

## Implementation

`internal/parser`, a `Const` flag on the resolver's binding record in the compile pass
(`mzs/interp.go`), no evaluator change beyond `:=` semantics; `internal/printer`; LSP
semantic info (hover shows `const`).
