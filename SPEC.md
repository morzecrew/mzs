# mzs — Morze Script Language Specification

**Version:** 0.1 (normative)
**Module:** `mzs` (Go 1.26, stdlib only, no cgo, no subprocess)
**Status:** This document is the single source of truth. Where an implementation and this
document disagree, this document wins. Everything marked **MUST** is required for the
morzebot-backend-v2 migration to be accepted.

mzs is its own language. It takes the *approach* of expression-oriented scripting with method
chains — every construct is an expression, the last value is the result, one-liners are first
class — and nothing else. It is not Ruby-shaped, there is no compatibility dialect, and there
is no mode switch. Code written for the earlier draft of this document does not run; §19 is the
migration.

---

## 0. Table of contents

1. Goals, non-goals, acceptance criteria
2. Design decisions (the short list)
3. Lexical structure
4. Grammar (EBNF)
5. Operator precedence and `match`
6. AST
7. Values and the object model
8. Evaluation semantics
9. One semantics — no modes
10. `$variables` and host binding
11. Regular expressions
12. Standard library
13. Go API
14. Resource limits, determinism, sandboxing
15. CLI
16. Acceptance corpus
17. Diagnostics
18. Package layout and implementation work-split
19. Migrating morzebot-backend-v2
20. Reserved / out of scope
21. Stability and versioning

---

## 1. Goals, non-goals, acceptance criteria

### 1.1 Goals

* **G1 — One-liners are first class.** A useful script must fit on one line, with no
  ceremony. Everything in the language is available inline: `;` separates statements,
  `{ … }` is an inline closure, statement modifiers (`x = 1 if c`) exist, ternaries exist,
  `match` arms fit on one line, and the value of the last expression is the result —
  `return` is never required. Concretely, this must be a legal and useful program:
  `mzs -e 's = $__sent.lower.trim; s == "yes" || s ~ /^yeah|sure/'`
* **G2 — Replace the Ruby subprocess** in `morzebot-backend-v2/pkg/engine/eval`. Same call
  shapes (`Bool`, `String`), no `ruby` binary, no fork. The stored condition strings are
  migrated once (§19); mzs does **not** parse Ruby.
* **G3 — One syntax.** There is exactly one lexer, one grammar and one evaluator. No dialects,
  no compatibility mode, no bug-compatibility with any other language. Anything that used to
  be ambiguous is now a diagnostic (§5.6).
* **G4 — Embeddable and safe.** Pure Go library, zero external modules, no cgo, no exec
  from scripts ever, no filesystem until a host hands one over (§12.13), hard timeout +
  step budget, per-eval isolated environment. The zero `Options` is the safe one: what a
  script can reach beyond arithmetic is a list of fields somebody filled in on purpose —
  network being the single exception, and a removable one (§12.11).
* **G5 — A real language, not an expression evaluator.** Functions, closures, loops,
  collections, string/array/dict/number stdlib, JSON, regex, pattern matching.

### 1.2 Non-goals

* Not Ruby, not Kotlin, not Go. mzs borrows the *approach* of expression-oriented scripting
  with method chains, and nothing else. No metaclasses, no `method_missing`, no modules/mixins,
  no user-defined types in v0.1, no `require`. No threads either, in the sense that matters:
  `async fn` (§8.14) runs tasks on goroutines but never two at a time, so a script has
  concurrency and no shared-memory parallelism — no locks, no atomics, no memory model.
* No mutation of strings (strings are immutable values).
* No macro system, no operator overloading.
* Not a JIT. A tree-walking interpreter over a pre-compiled AST is the specified design.

### 1.3 Acceptance criteria

| # | Criterion |
|---|---|
| A1 | Every expression in §16.1 evaluates to the stated value. |
| A2 | Every diagnostic in §5.6 is produced verbatim, with the correct line and column. |
| A3 | `morzebot-backend-v2/tests/eval_test.go` and `pkg/engine/eval/eval_test.go` pass against the mzs-backed `eval` package, after the one-time condition migration of §19. |
| A4 | Median condition evaluation ≤ 20 µs (compiled+cached), p99 ≤ 200 µs, versus ~45 ms for the Ruby fork. |
| A5 | No goroutine leaks; `Run` honours `ctx` cancellation and the step budget; a runaway `while true { }` is interrupted mid-loop, not between statements. |
| A6 | `go test ./...` passes with `-race`; `go vet` clean; no non-stdlib imports in `go.mod`. |
| A7 | A script can never panic the host process: all internal panics are recovered at the `Run`/`Eval` boundary and returned as `error`. |

---

## 2. Design decisions (the short list)

These are decided. No alternatives are offered anywhere in this document.

| # | Decision |
|---|---|
| D1 | Newline **and** `;` both terminate a statement. Newlines are suppressed after an operator, comma, opening bracket, `->`, `?`, `:`, and before a leading `.`/`?.`/`else`/`)`/`]`/`}`/`->`. |
| D2 | `{ … }` is a **closure literal** everywhere except operand position, where the §3.12 lookahead may read it as a **dict**. Constructs that take a body (`if`, `while`, `for`, `fn`, `match` arms) invoke it immediately with no arguments; after a call it is appended as the last argument. A closure body can never begin with a key and its separator — `name :`, `name ->`, `1 ->` — so the two readings never overlap and the parser still carries no state. |
| D3 | `[ … ]` is **always an array literal**; `[]` is the empty array. There is no other meaning of `[`. A dict is `{a: 1}` and the empty dict is `{}` — one spelling each (D17), and the one a JSON document already uses. |
| D4 | The value of the last evaluated statement is the value of a script, a function body, and a closure. `return` is optional and exists for early exit. |
| D5 | Regex matching is the `~` operator (and `!~`), always returning Bool. The index of a match is `s.index(/re/)`. `==` with a regex operand is a compile error. |
| D6 | Truthiness: only `nil` and `false` are falsy. `0`, `0.0`, `""`, `[]`, `{}` are **truthy**. |
| D7 | `$name` is a first-class identifier bound from a host table, both in code and inside string literals. It is a separate namespace from local variables and is never resolved through the scope chain. |
| D8 | Host values arrive as strings; conversions are explicit (`$n.int`). There is no coercion mode, no bareword shim, and no textual pre-substitution pass. |
| D9 | Integer/float split: `7 / 2 == 3`, `7.0 / 2 == 3.5`. `Int` is `int64`, `Float` is `float64`. Overflow of `Int` **promotes to Float** (never wraps). |
| D10 | Strings are immutable UTF-8. All indexing, `len`, `[]`, `chars`, `reverse` operate on **runes**, not bytes. |
| D11 | Dicts are **insertion-ordered**. Iteration and JSON output follow insertion order. Keys may be any hashable value (nil/bool/int/float/string/regex-source). |
| D12 | Regex: two backends behind one interface. RE2 (`regexp`) is used when the pattern is RE2-safe and contains no `\b`/`\B`; otherwise a bundled backtracking engine with Unicode-aware `\b` and lookaround. Same syntax accepted either way. |
| D13 | Errors are Go `error` values with position info and a kind from a closed list (§13.5). Scripts raise with `raise`, catch with `try … else …`, release with `ensure`. Internal panics are recovered at the API boundary. |
| D14 | Parameter lists are **always parenthesised**: `fn f(a, b) { … }` and `{ (a, b) -> … }`. A closure with no parameter list implicitly binds `it`. |
| D15 | Determinism by default: no clock, no RNG, no I/O unless the host supplies them via `Options` (`Now`, `Rand`, `CryptoRand`, `Stdout`, `FS`, `Stdin`, `Env`, `Register`). |
| D16 | Ambiguity is a diagnostic, never a silent reading. Every construct that another language resolves by a surprising precedence rule is rejected with a fix-it message (§5.6). |
| D17 | Every operation has exactly one name. There are no aliases anywhere in the standard library. |
| D18 | Function-call syntax and method syntax are the same thing: `x.f(y)` ≡ `f(x, y)` (UFCS). The library is one flat namespace. |
| D19 | Concurrency is `async fn` and the waits — `t.await`, `t.timeout`, `t.cancel`, `tasks.all`, `tasks.race`, `sleep` — and nothing else: calling one starts a task on a goroutine, and **one goroutine of a Run evaluates at a time**. Every wait hands that goroutine back. A script gets overlapping waits, never shared-memory parallelism, so no value in the language needs a lock (§8.14, §12.12). |

---
## 3. Lexical structure

### 3.1 Encoding and source

Source is UTF-8 text. The lexer operates on a `[]rune` slice (decode once, up front). A
byte-order mark at offset 0 is skipped. Line endings `\n`, `\r\n`, `\r` all count as one
newline. Source may be any length; there is no line-length limit — a whole program on one
line is normal.

### 3.2 Whitespace, indentation, comments

Space (U+0020), tab, and U+00A0 (NBSP, messengers send them) are insignificant whitespace
between tokens. **Indentation is never significant.** There is no offside rule, ever.

Comments start with `#` and run to end of line, with **no exceptions** — `#` has no meaning
inside string literals (§3.7). `//` is not a comment; it is division followed by division.
There are no block comments.

```
x = 1   # a comment
```

A run of comment lines each starting `##` and a space (or a bare `##`), standing on lines
of their own directly above a top-level `fn`, `record`, `export` or binding, is that
declaration's **doc comment** (§15.4). It is still a comment: the lexer skips it like any
other and no program reads it. A blank line, a plain `#` line or a remark at the end of a
line of code ends the run; `###` and longer are banners, not documentation.

```
## Total of a cart in the cart's currency.
## Raises kind "billing" when currencies are mixed.
export fn total(items) { … }
```

### 3.3 Token kinds

The lexer emits exactly these token kinds (Go: `internal/token.Kind`).

```go
package token

type Kind uint8

const (
    EOF Kind = iota
    NEWLINE      // statement terminator produced by a source newline (§3.10)
    SEMI         // ;

    IDENT        // foo, foo_bar, привет, it, _
    GVAR         // $__sent, $price  ($ + identifier chars)
    LABEL        // @rows glued to for, while, break or next (§8.10; Value = "rows")

    INT          // 42, 1_000, 0xff, 0b1010, 0o17
    FLOAT        // 1.2, 1e9, 1.5e-3
    STR_BEGIN    // opening quote of a string literal
    STR_TEXT     // a run of decoded literal text inside a string
    STR_GVAR     // $name occurring inside a string literal (§3.7)
    INTERP_BEGIN // ${
    INTERP_END   // }  that closes an interpolation
    STR_END      // closing quote of a string literal
    REGEX        // /pattern/flags   (Value = pattern, Flags = flags)

    // keywords — all seventeen
    KW_FN; KW_IF; KW_ELSE; KW_MATCH; KW_WHILE; KW_FOR; KW_IN
    KW_BREAK; KW_NEXT; KW_RETURN; KW_TRY; KW_ENSURE; KW_TRUE; KW_FALSE; KW_NIL
    KW_INCLUDE; KW_EXPORT

    // operators and punctuation (one Kind per lexeme)
    ASSIGN      // =
    DECLARE     // :=
    PLUS_EQ; MINUS_EQ; STAR_EQ; SLASH_EQ; PERCENT_EQ; POW_EQ; OR_EQ; AND_EQ; NIL_EQ
    EQ; NEQ; TILDE; NTILDE                   // == != ~ !~
    LT; LTE; GT; GTE; SPACESHIP              // < <= > >= <=>
    ANDAND; OROR; BANG; NILNIL               // && || ! ??
    PLUS; MINUS; STAR; SLASH; PERCENT; POW   // + - * / % **
    DOT; SAFEDOT                             // . ?.
    DOTDOT; DOTLT                            // .. ..<
    ARROW                                    // ->
    QUESTION; COLON                          // ? :
    COMMA
    LPAREN; RPAREN; LBRACKET; RBRACKET; LBRACE; RBRACE
)
```

Every token carries position:

```go
type Pos struct { Offset, Line, Col int } // Line and Col are 1-based, Col counts runes
type Token struct {
    Kind  Kind
    Value string // lexeme for operators; decoded text for IDENT/STR_TEXT; digits for INT/FLOAT; pattern for REGEX
    Flags string // REGEX only: the trailing flag letters
    Pos   Pos
    End   Pos
}
```

The lexer never panics and never silently drops a rune. Any rune it cannot classify produces
a `LexError` at that position and lexing continues from the next rune (error recovery), so a
single bad character yields one diagnostic rather than a cascade.

### 3.4 Identifiers

```
ident_start ::= unicode_letter | "_"
ident_part  ::= unicode_letter | unicode_digit | "_"
ident       ::= ident_start ident_part*
```

* `unicode.IsLetter` decides letterhood, so **Cyrillic identifiers are identifiers**
  (`да`, `столовая`).
* There is **no `?` or `!` suffix**. `empty?` lexes as `IDENT(empty)` followed by `QUESTION`,
  and the parser reports `'?' is not part of an identifier; did you mean 'empty'?`. Because
  of this, whitespace never changes how a ternary is read: `x.empty ? 1 : 2` and
  `x.empty?1:2` are the same tokens.
* The case of the first rune means nothing. There is no `CONST` token kind and no `::`
  operator; `json`, `math`, `time`, `date` and `http` are ordinary values that an
  `include` binds (§12.8), and are reached with `.` like anything else.
* `_` is an ordinary identifier. It is the conventional name for a parameter you do not use
  (`{ (_, v) -> v }`), but the language attaches no special meaning to it.
* `$` + `ident_part+` lexes as `GVAR`. The name **includes** the `$` (`Token.Value ==
  "$__sent"`). A `$` alone, outside a string literal, is a lex error.
* `@` + an identifier (`ident_start ident_part*`, not a keyword) glued to a `for`, `while`,
  `break` or `next` lexes as `LABEL`, the name without its `@` (`Token.Value == "rows"`),
  and labels that loop (§8.10). Glued means no
  blank, comment or line break between the keyword and the `@`: `break @rows` is a lex
  error that says to write `break@rows`, and so are a keyword as the name (`for@in`) and a
  name that starts with a digit (`while@1`). Anywhere
  else `@name` is reserved and is a lex error in v0.1 (§20).

### 3.5 Keywords

```
fn  if  else  match  while  for  in  break  next  return  try  ensure  true  false  nil
include  export
```

Seventeen, and that is the complete list. All are lexed as their `KW_*` kind, never as
`IDENT`.

`ensure` is the one addition since v0.1's first draft, and it costs what a keyword always
costs: `ensure` is no longer a name a program may bind. It is here because the clause it
opens has to be recognisable from the token stream alone, exactly as `else` is — a `try`'s
release runs on paths no expression can name (§8.11).

`from` is **not** a keyword. It is read positionally inside an `include` and is an ordinary
identifier everywhere else, so a variable may still be called `from`.

`async` is **not** a keyword either, for the same reason: it is read positionally, directly
before `fn` (§8.14), and is an ordinary identifier everywhere else. `async = 1` and
`fn async(x)` both still compile.

`record` is **not** a keyword, and this is the rule holding rather than an exception to it:
`record Name(` is three tokens that no expression of §4 can be, so the declaration of §7.8
is recognisable without spending the name. `record = 3` and `fn record(x)` both compile.

`enum` is **not** a keyword either: `enum Name {` is three tokens that no expression of §4
can be, so the declaration of §7.9 is recognisable the way `record`'s is. `enum = 3` and
`fn enum(x)` both compile.

`const` is **not** a keyword: it is read positionally, as the first token of a statement
followed by `IDENT =`, `IDENT ,`, a `{ … }` that an `=` follows, or a `$` name (§8.17), and
none of those is an expression of §4 today. `const = 3` and `const + 1` still compile, and
`const [i] = [7]` still writes an index of a variable named `const`.

`it` is **not** a keyword — it is an ordinary identifier that a closure implicitly binds when
it declares no parameter list (§8.9).

`class`, `module`, `yield` and `defer` are not keywords and are not reserved (§20): each is
an ordinary identifier.

A keyword is accepted as a method name after `.` (`x.if`), but no such name exists in the
standard library and UFCS will not find one, so this is only a parser convenience.

### 3.6 Number literals

```
int    ::= dec | "0x" hex+ | "0b" bin+ | "0o" oct+
dec    ::= digit ( digit | "_" )*
float  ::= dec "." dec [ exp ] | dec exp
exp    ::= ("e"|"E") ["+"|"-"] digit+
```

Underscores are separators and are stripped. **Disambiguation with method calls:** a `.`
after digits starts a float **only if** the next rune is a digit. `1.str` therefore lexes as
`INT(1) DOT IDENT(str)`, while `1.2` lexes as `FLOAT(1.2)`. `1..5` lexes as
`INT(1) DOTDOT INT(5)` (the `..`/`..<` check runs before the float check).

`INT` values that do not fit in `int64` are a lex error. Float parsing uses
`strconv.ParseFloat`; `Inf`/`NaN` literals do not exist; the values are `math.inf` and `math.nan` (§12.8).

Because a float must begin with a digit, `.5` is never a literal — which is what makes `?.`
unambiguous against a ternary (§3.9).

### 3.7 String literals

Three forms: two quoted, and the heredoc below them.

* **Single-quoted** `'…'` — **raw**. The only escapes are `\'` and `\\`. No interpolation.
  Everything else, including `\n` and `\b`, is literal. This is the form to use for regex
  source text: `regex('\bменю', 'i')`.
* **Double-quoted** `"…"` — escapes and interpolation.
  Escapes: `\n \r \t \0 \\ \" \' \a \b \f \v \e \$`, `\uXXXX`, `\u{X…}` (1–6 hex digits),
  `\xNN`. An unknown escape `\c` is the literal character `c`.

**Interpolation is spelled with `$`.**

| Form | Meaning |
|---|---|
| `$name` | the host global `$name` — **exactly** what `$name` means outside a string |
| `${ expr }` | any expression, including local variables |
| `$` not followed by `ident_start` or `{` | a literal `$` (`"price: 100 $"`) |
| `\$` | a literal `$` in any position |

`$name` takes the longest run of `ident_part`. To end the name early, use `${name}`:
`"${n}00"` is `n` followed by `00`, whereas `"$n00"` is the global `$n00`.

```
"Your address is $__sent?"               # a global; '?' is not part of the name (§3.4)
"Total price: ${$price.int + 1200}"
"var:time:${n}:00"                       # n is a local, so braces are required
"10\$ off"
```

`$name` therefore denotes the same thing inside and outside a string, which is the whole
point of the sigil. The cost is that a local variable inside a string needs `${x}`; in
practice the values that get interpolated are host globals (`$__sent`, `$price`,
`$book_time`, `$user_name`).

**Token stream for strings.** The lexer flattens interpolation so the parser needs no
sub-lexer:

```
"a${x+1}b$c"  =>  STR_BEGIN STR_TEXT("a")
                  INTERP_BEGIN IDENT(x) PLUS INT(1) INTERP_END
                  STR_TEXT("b") STR_GVAR("$c") STR_END
```

`STR_TEXT` carries **decoded** text. A string with no interpolation still emits
`STR_BEGIN STR_TEXT STR_END` (with `STR_TEXT` omitted when empty). Inside `${ … }` the lexer
runs in normal mode with a brace-depth counter; the `}` that returns depth to zero is
`INTERP_END`. Newlines inside `${}` are suppressed.

An unterminated string is an error at the position of the opening quote (never silently
accepted).

There is no word-array literal: write `["yes", "yeah", "sure"]`.

**Heredoc.** One form and not three:

```
heredoc ::= "<<~" ( ident | "'" ident "'" )
```

The tag is an operand wherever a string literal is one. Its **body** is the source lines
*below* the line the tag stands on, up to the first line whose only content is the tag
again; that terminator line may be indented and is not part of the body. The body keeps
the line break in front of its terminator, so `<<~T` over one line of text ends in `"\n"`.

```
sql = <<~SQL
  SELECT id
    FROM users
   WHERE name = '${name}'
SQL
```

* **Indentation.** The shed prefix is the shortest run of leading spaces and tabs over the
  body's **non-blank** lines. A line made only of blanks has no say, so a paragraph break
  costs nothing. Every line then gives up that prefix, and a line shorter than it gives up
  what it has. Runes are counted, not display columns: a tab is one rune.
* **`<<~TAG` interpolates** exactly as `"…"` does — the same escapes, the same `$name` and
  `${ … }` (and therefore the same token stream: `STR_BEGIN … STR_END`). A `"` inside the
  body is an ordinary quote and a `#` is an ordinary hash; §3.2 gives `#` no meaning inside
  any string literal.
* **`<<~'TAG'` is raw** exactly as `'…'` is: no escapes at all, no interpolation. This is
  the form for a shell snippet, a `${…}` belonging to something else's syntax, or a regex.

Two rules follow from the body not being where the tag is, and both are normative:

1. The rest of the tag's own line is read **as usual**, and the body is taken from below
   it. `f(<<~A, <<~B)` is one call with two arguments whose bodies follow in that order,
   and the line's own break still terminates the statement (or is suppressed by §3.10,
   which is exactly why the body may not be read from the token's position).
2. A `<<~` may not open **inside a `${ … }`**: the lines under an interpolation already
   belong to the literal the interpolation sits in. It is a lex error saying so.

A body with no terminator is an error at the position of the `<<~` (never silently
accepted), and the message contains the word *unterminated*, which is what lets the REPL
keep asking for more lines (§15).

### 3.8 Regex literals

```
regex ::= "/" pattern "/" flag*
flag  ::= "i" | "m" | "x" | "s" | "u"
```

The pattern is raw: a single backslash is one escape character. `\/` is an escaped delimiter
and becomes `/` in the pattern. A newline inside a regex literal is a lex error (use `\n`).
Flags:

| Flag | Meaning |
|---|---|
| `i` | case-insensitive, Unicode-aware (Cyrillic included) |
| `m` | `.` matches newline (Go's `s`). The spelling `s` is also accepted, same meaning. |
| `x` | extended: unescaped whitespace and `#…` comments in the pattern are ignored |
| `u` | no-op, accepted because patterns get pasted around (mzs is always Unicode) |

**`^`/`$` are always multi-line anchors** (line anchors). `\A` and `\z`/`\Z` anchor the whole
string. This differs from Go's default and MUST be handled by the compiler (§11).

Interpolation inside a regex literal is not supported; build dynamic patterns with
`regex(str, flags)` (§12.6), passing the source as a raw `'…'` string.

**Regex vs. division disambiguation.** A `/` starts a regex literal iff the previous
significant token (ignoring NEWLINE) is one of:

* nothing (start of input), or
* any operator or punctuation **except** `)`, `]`, `}`, or
* `SEMI`, `NEWLINE`, `COMMA`, `LPAREN`, `LBRACKET`, `LBRACE`, `ARROW`, or
* any keyword.

Otherwise `/` is division. In particular: after `IDENT`, `GVAR`, `INT`, `FLOAT`, `STR_END`,
`REGEX`, `RPAREN`, `RBRACKET`, `RBRACE`, `KW_TRUE`, `KW_FALSE`, `KW_NIL` → division.
Everywhere else → regex. `~ /re/`, `!~ /re/`, `(/re/)`, `f(/re/)`, `x = /re/`, a `match` arm
beginning with `/re/`, and a statement-initial `/re/` all take the regex branch; `a / b` and
`f(1) / 2` take the division branch.

### 3.9 Operator lexemes (longest match first)

```
**=  ..<  ||=  &&=  ??=
==   !=   <=   >=   **   ..   ?.   ->   :=   ??   &&   ||   !~   <=>
+=   -=   *=   /=   %=
=    <    >    +    -    *    /    %    !    ~    .    ,    ?    :
(    )    [    ]    {    }    ;
```

The lexer MUST use a longest-match table (or an explicit switch) and MUST advance `pos` by
`len([]rune(lexeme))`.

`?.` cannot collide with a ternary: a float must start with a digit (§3.6), so `x ? .5 : 1`
is unwritable and `?.` is always a safe call.

Two lexemes exist only to produce a good error and are never valid tokens:

* `=~` → `'=~' is not an mzs operator; use '~'`
* `=!` → `unexpected '!' after '='; did you mean '!='?`

`&`, `|` and `^` are not lexemes at all: the bit operations are functions (§12.5), because
`&` beside `&&` is the ambiguity D16 refuses. Each of the three runes carries its own fix-it
naming that function (§5.6), reported by the lexer since the parser never sees them.

`<<~` is matched **before** this table, because what it opens is a string literal and not
an operator (§3.7). `<<` and `>>` are not lexemes either and stay reserved (§20): the shifts
are the functions `shl` and `shr` (§12.5), so `a << b` is still `LT LT`.

### 3.10 Statement termination and line continuation

The lexer emits `NEWLINE` for a source line break **unless** the last significant token is
in the *continuation set*:

```
any binary or unary operator, ASSIGN and all compound assigns,
COMMA  LPAREN  LBRACKET  LBRACE  ARROW  QUESTION  COLON
DOT  SAFEDOT  DOTDOT  DOTLT
KW_IF  KW_ELSE  KW_MATCH  KW_WHILE  KW_FOR  KW_IN  KW_RETURN  KW_TRY  KW_FN
INTERP_BEGIN, and any token inside an interpolation
```

A `LABEL` (§3.4) counts as the keyword it is glued to: a line break after `for@rows` or
`while@rows` continues the header, and one after `break@rows` or `next@rows` ends the
statement.

Consecutive `NEWLINE`s collapse into one (blank lines never produce empty statements). The
parser additionally skips a pending `NEWLINE` when the **next** significant token is
`DOT`, `SAFEDOT`, `KW_ELSE`, `ARROW`, `RPAREN`, `RBRACKET`, `RBRACE`, or a binary operator
**other than `KW_IN`**. `in` is excluded from that last set, and has to be: a line that
*starts* with `in` is the `in` arm of a `match` (§5.3), so swallowing the newline in front
of it would glue that arm onto the previous one's body. The continuation still works from
the other side — `KW_IN` is in the set above — so `x in\n  xs` is one expression while
`-> "low"\nin 6..10 ->` stays two arms. `*` has a narrower exception of the same kind: a
line that starts with `*` and begins a target list (`*init, last = xs`) is a statement of
its own (§4, §8.15); every other line starting with `*` still continues.

This gives leading-dot method chains, hanging `else`, and multi-line `match` arms:

```
$__sent
  .lower
  .trim == "operator"

if c { a }
else { b }
```

`;` is always a hard terminator and is never suppressed. A trailing `;` is allowed.

### 3.11 `{` and `[`

`[` always opens a collection. `{` opens one of three things, and **which one is decided by
position alone, never by parser state** — this is the single largest simplification in the
language, and nothing may be added that reintroduces the ambiguity.

| Position | Reading |
|---|---|
| after the header of `if`, `while`, `for`, `fn` or a `match` arm | the **body** |
| in a clause of a `try` — the body, the `else`, the `ensure` (§8.11) | the **body** |
| directly after a call-shaped expression (§4.2) | the **trailing closure** |
| operand position | a **dict** if the §3.12 lookahead says so, otherwise a **closure** |

The three never overlap, because a closure body and a block can never begin with a key
and its separator — `name :`, `name ->`, `1 ->` — the shapes §3.12 keys on. Each position
has exactly one reading, so no token is ever re-read and no node is ever undone.

One restriction, the same one Go uses: **inside the header of `if`, `while`, `for` or
`match`, a `{` at bracket depth 0 ends the header and opens the body.** A call with a
trailing closure in a header must therefore be parenthesised:

```
if xs.any { it > 5 } { … }      # ERROR: the header ended at the first '{'
if (xs.any { it > 5 }) { … }    # correct
```

A braced `try` clause is the same case and gets the same fix, because its brace would
otherwise have to compete with the body's:

```
if try { f() } else { 0 } { … }     # ERROR: a braced 'try' cannot open a header
if (try { f() } else { 0 }) { … }   # correct
if try f() else 0 { … }             # correct: no clause took a brace
```

A dict in a header needs no parentheses, because the lookahead runs before the header
rule — the brace that ends a header is a brace the lookahead declined:

```
if {a: 1}.has("a") { … }        # legal as written
if x == {a: 1} { … }            # legal as written
```

Body position keeps its meaning, so a body that *evaluates to* a dict writes the dict
inside it — one brace for the body, one for the value:

```
status = if ready { {code: 200} } else { {code: 503} }
```

Trailing position keeps its meaning too, so a dict argument is spelled with the call's own
parentheses. `{}` there is the empty closure, not the empty dict:

```
f {a: 1}                        # ERROR: a dict after a call is written f({a: 1})
f(a: 1)                         # ERROR: `a = 1` names a parameter; `f({a: 1})` is the dict
f({a: 1})                       # an explicit dict argument
f(a = 1)                        # a named argument, binding the parameter `a` (§8.7)
xs.each { }                     # an empty trailing closure
```

### 3.12 Closure or dict

`[` is an array and needs no lookahead at all. The lookahead belongs to `{`, and in
operand position — and only there (§3.11) — it decides closure or dict by a bounded,
deterministic scan run one token past the brace:

1. `}` immediately → the empty dict `{}`.
2. First token is `IDENT` or a string literal and the second is `:` or `->` → **dict**.
3. First token is `(` → skip to the matching `)`; if the next token is `:` → **dict**,
   otherwise closure. A `->` there is a parameter list (§4.1) and never a key.
4. First token is a literal — a number with an optional sign, `true`, `false`, `nil`, a
   regex — and the token after it is `->` or `:` → **dict**.
5. Otherwise → **closure**.

No parse action is ever undone, and nothing is consumed unless the scan commits. A
ternary does not interfere: in `{x ? a : b}` the first token is `IDENT` and the second is
`?`, so it is a closure whose body is a ternary. Neither does a body that opens with a
number: `{ -1 }` is a closure, because the token after the literal is `}`.

```
{}                  # empty dict
{a: 1, b: 2}        # dict with the string keys "a" and "b"
{"a": 1}            # a quoted key is the same dict
{a -> 1}            # `->` ends a key wherever `:` does — the same dict again
{(k): 1}            # computed key
{1 -> "A"}          # the Int key 1 (§7.6)
{-2.5 -> a, true -> b, nil -> c}    # every other literal key
{(x) -> x * 2}      # closure: the token after the matching ')' is '->', not ':'
{ it * 2 }          # closure
{x ? a : b}         # closure whose body is a ternary
{ -1 }              # closure: a literal is a key only in front of a separator
{ nil }             # the empty closure value, since `{}` is the empty dict
```

A bare-identifier key becomes a string literal, so dicts are JSON-serialisable with no
symbol type in the language — and a JSON document is already an mzs dict literal, which
is why the brace is the dict's only spelling. `->` changes nothing about that: `{a -> 1}`
and `{a: 1}` are the same dict, and the identifier is the string "a" either way, never
the variable `a` — that is what `(a): 1` is for.

**One spelling per key.** A key that is not a string takes `->`, a computed key takes
`:`, and each other spelling is a diagnostic that names its replacement (§5.6):

| You wrote | Message |
|---|---|
| `{1: "A"}` | `a dict key that is not a string takes '->', not ':'` |
| `(x) -> x * 2` | `an arrow function's body is braced: (x) -> { x * 2 }, or write the closure { (x) -> x * 2 }` |
| `async (x) -> { x }` | ``an async function is written `async fn(a, b) { … }` `` |
| `{a: 1, (k) -> 2}` | `a computed dict key takes ':', not '->': write (k): v` |

**Brackets never carry keys.** `[a: 1]` and `[:]` were the earlier draft's dict literals; both are
now diagnostics that name the replacement, so no such source is read as something else:

| You wrote | Message |
|---|---|
| `[a: 1]` | `a dict is written {a: 1}` |
| `[:]` | `the empty dict is written {}` |

```
[]                  # empty array
[1, 2, 3]           # array
[x ? a : b]         # one-element array
```

---
## 4. Grammar (EBNF)

Notation: `A*` zero or more, `A+` one or more, `[A]` optional, `A | B` alternation,
`"x"` a terminal lexeme, `TERM` a token kind. `SEP` is the statement separator.

```ebnf
Program        = StmtList EOF ;

SEP            = NEWLINE | ";" ;
StmtList       = SEP* [ Stmt ( SEP+ Stmt )* SEP* ] ;

Stmt           = BareStmt { Modifier } ;
Modifier       = "if" Expr | "while" Expr ;

BareStmt       = IncludeStmt | ExportStmt | ConstStmt | FnDecl | RecordDecl | EnumDecl | ReturnStmt
               | BreakStmt | NextStmt | Destructure | Expr ;

IncludeStmt    = "include" IDENT [ "from" STRING ] ;   (* §12.8; "from" is positional *)
ExportStmt     = "export" ( FnDecl | RecordDecl | EnumDecl | Assignment | ConstStmt | IDENT ) ;
ConstStmt      = "const" ( DictTarget | IDENT { "," ConstTarget } ) "=" Expr ;  (* §8.17; positional *)
ConstTarget    = IDENT | "*" IDENT | DictTarget ;     (* every leaf an IDENT: no array pattern *)

(* ---------- destructuring (§8.15) ---------- *)

Destructure    = Target ( "," Target )+ ( "=" | ":=" ) Expr ;  (* the bare form: statement level only *)
Target         = IDENT | GVAR | Postfix "[" Expr "]" | FieldTarget | TargetPattern
               | "*" IDENT ;                                 (* rest: at most one per level, §8.15 *)
FieldTarget    = Postfix "." IDENT ;   (* no "?.", no argument list; IDENT a record field, §7.8 *)
TargetPattern  = "[" [ Target { "," Target } [ "," ] ] "]"   (* also valid alone: [a, b] = xs *)
               | DictTarget ;                                (* {name, age: a} = user, §8.15 *)
DictTarget     = "{" DictTargetEntry { "," DictTargetEntry } [ "," "**" IDENT ] [ "," ] "}"
               | "{" "**" IDENT [ "," ] "}" ;
DictTargetEntry= IDENT                                       (* {name} is {name: name} *)
               | DictKey ":" Target ;
DictKey        = IDENT | STRING ;                            (* a plain string: no interpolation *)

ReturnStmt     = "return" [ Expr ] ;
BreakStmt      = "break"  [ LABEL ] [ Expr ] ;      (* LABEL: §3.4, §8.10 *)
NextStmt       = "next"   [ LABEL ] [ Expr ] ;

(* ---------- functions and closures ---------- *)

FnDecl         = [ "async" ] "fn" [ IDENT ] "(" ParamList ")" Closure ;  (* §8.14; "async" is positional *)
               (* the named form is a declaration and hoists (§8.2); the anonymous form
                  is a value and binds nothing (§4.1) *)
ParamList      = [ Param { "," Param } [ "," ] ] ;
Param          = IDENT [ ":" Contract ] [ "=" Expr ]   (* default value *)
               | "*" IDENT [ ":" Contract ] ;          (* rest parameter, last only *)
Contract       = IDENT [ "?" ] ;      (* a name `is` accepts; "?" also admits nil (§8.7) *)

Closure        = "{" [ ClosureParams ] StmtList "}" ;
ClosureParams  = "(" ParamList ")" "->" ;

(* ---------- records (§7.8) ---------- *)

RecordDecl     = "record" IDENT "(" FieldList ")" ;    (* "record" is positional, §3.5 *)
               (* a declaration, and it hoists exactly as a named FnDecl does (§8.2) *)
FieldList      = [ Field { "," Field } [ "," ] ] ;
Field          = IDENT [ ":" Contract ] [ "=" Expr ] ; (* a Param without "*rest" *)

(* ---------- enums (§7.9) ---------- *)

EnumDecl       = "enum" IDENT "{" SEP* Variant { ( "," | SEP+ ) Variant } [ "," ] SEP* "}" ;
               (* "enum" is positional, §3.5; it hoists, with its variants, as RecordDecl does *)
Variant        = IDENT [ "(" FieldList ")" ] ;         (* a record: `B` alone has no fields *)

(* ---------- control flow (all are expressions) ---------- *)

IfExpr         = "if" Expr Closure { "else" "if" Expr Closure } [ "else" Closure ] ;
WhileExpr      = "while" [ LABEL ] Expr Closure ;
ForExpr        = "for" [ LABEL ] ForTarget [ "," ForTarget ] "in" Expr Closure ;
ForTarget      = IDENT | TargetPattern ;   (* a pattern binds names only: no $var, no index, no field (§8.15) *)
MatchExpr      = "match" [ Expr ] "{" SEP* MatchArm ( SEP+ MatchArm )* SEP* "}" ;
MatchArm       = ArmPattern { "," ArmPattern } [ "if" Expr ] "->" ( Expr | Closure )
               | MatchPattern [ "if" Expr ] "->" ( Expr | Closure )
               | "else" "->" ( Expr | Closure ) ;
ArmPattern     = "in" Expr          (* membership *)
               | "if" Expr          (* bare condition *)
               | Expr ;             (* equality; a regex means match, a record the shape *)
MatchPattern   = "[" [ MatchElem { "," MatchElem } [ "," ] ] "]"   (* §8.15; binds *)
               | DictMatch
               | IDENT DictMatch    (* a record shape, when IDENT names a record (§8.15) *)
               | IDENT "." IDENT DictMatch ;  (* a record an included module exports (§7.8) *)
MatchElem      = IDENT              (* binds this position *)
               | MatchPattern       (* nested *)
               | "*" [ IDENT ]      (* rest: binds the positions between, or skips them; one per level *)
               | Expr ;             (* compared, exactly as an ArmPattern is *)
DictMatch      = "{" [ DictMatchRest | DictMatchEntry { "," DictMatchEntry } [ "," DictMatchRest ] ] [ "," ] "}" ;
DictMatchRest  = "**" [ IDENT ] ;   (* the rest comes last *)
DictMatchEntry = IDENT                          (* binds the value under that key *)
               | DictKey ":" MatchElem          (* a name binds, a pattern nests, an Expr compares *)
               | DictKey ":" "in" Expr ;        (* membership, as an "in" arm is *)
               (* a "[" or "{" is a pattern only when it is the whole element: the token after
                  its close is "," "]" "}" "->" "if" or an AssignOp, or, in a for header,
                  "in" (§8.15) *)
TryExpr        = "try" TryClause [ "else" [ TryBinder ] TryClause ] [ "ensure" Block ] ;
               (* at least one of "else" and "ensure" is required (§8.11) *)
TryClause      = Block | Expr ;     (* §3.12 reads a dict operand first: try {a: 1} is a dict *)
TryBinder      = "(" IDENT ")" [ "->" ] ;   (* optional before a "{" — block or dict; required before any other Expr *)
Block          = "{" StmtList "}" ; (* a body, not a closure: it declares no parameters *)

(* ---------- expressions, loosest to tightest ---------- *)

Expr           = AssignExpr ;
AssignExpr     = TernaryExpr [ AssignOp AssignExpr ] ;                (* right assoc *)
               (* a TargetPattern on the left of "=" / ":=" destructures, §8.15 *)
               (* the left side must be a Target; a "." name there is a FieldTarget, §7.8 *)
AssignOp       = "=" | ":=" | "+=" | "-=" | "*=" | "/=" | "%=" | "**=" | "||=" | "&&=" | "??=" ;
TernaryExpr    = NilExpr [ "?" Expr ":" TernaryExpr ] | TryExpr ;     (* right assoc *)
NilExpr        = OrExpr  { "??" OrExpr } ;
OrExpr         = AndExpr { "||" AndExpr } ;
AndExpr        = EqExpr  { "&&" EqExpr } ;
EqExpr         = CmpExpr { ( "==" | "!=" | "~" | "!~" ) CmpExpr } ;
CmpExpr        = InExpr { ( "<" | "<=" | ">" | ">=" | "<=>" ) InExpr } ;
InExpr         = RangeExpr [ "in" RangeExpr ] ;                       (* non-associative *)
RangeExpr      = AddExpr [ ( ".." | "..<" ) AddExpr ] ;               (* non-associative *)
AddExpr        = MulExpr { ( "+" | "-" ) MulExpr } ;
MulExpr        = UnaryExpr { ( "*" | "/" | "%" ) UnaryExpr } ;
UnaryExpr      = ( "!" | "-" | "+" ) UnaryExpr | PowExpr ;
PowExpr        = Postfix [ "**" PowExpr ] ;                           (* right assoc *)

Postfix        = Primary { Trailer } ;
Trailer        = ( "." | "?." ) MethodName [ "(" ArgList ")" ] [ Closure ]
               | "(" ArgList ")" [ Closure ]
               | "[" IndexExpr [ "," Expr ] "]" ;
IndexExpr      = Expr
               | AddExpr ".."                      (* from a to the end, §8.8 *)
               | ( ".." | "..<" ) AddExpr ;        (* from the start to b, §8.8 *)
MethodName     = IDENT | KEYWORD ;
ArgList        = [ Arg { "," Arg } [ "," ] ] ;
Arg            = Expr | IDENT "=" Expr             (* named argument -> parameter, §8.7 *)
               | "*" TernaryExpr                   (* positional splat, §8.16 *)
               | "**" TernaryExpr ;                (* named splat: a dict's entries, §8.16 *)

Primary        = INT | FLOAT | String | Regex | "true" | "false" | "nil"
               | IDENT | GVAR
               | Collection
               | Closure                           (* a function value *)
               | ArrowFn                           (* the same, spelled with "->" *)
               | GroupExpr
               | IfExpr | WhileExpr | ForExpr | MatchExpr
               | FnDecl ;
ArrowFn        = "(" ParamList ")" "->" Closure ;  (* an anonymous FnDecl, §4.1 *)

GroupExpr      = "(" StmtList ")" ;                (* value = last statement *)
Collection     = ArrayLit | DictLit ;
ArrayLit       = "[" ArrayBody "]" ;                (* "[" is always an array, D3 *)
ArrayBody      = [ ArrayElem { "," ArrayElem } [ "," ] ] ;
ArrayElem      = Expr | "*" TernaryExpr ;           (* spread, §8.16 *)
DictLit        = "{" [ DictBody ] "}" ;             (* operand position only; §3.12 decides it from a Closure *)
DictBody       = DictEntry { "," DictEntry } [ "," ] ;
DictEntry      = ( IDENT | String ) ( ":" | "->" ) Expr   (* a string key *)
               | "(" Expr ")" ":" Expr                    (* computed; never "->", §3.12 *)
               | LiteralKey "->" Expr                     (* a key that is not a string, §7.6 *)
               | "**" TernaryExpr ;                       (* spread of a dict, §8.16 *)
LiteralKey     = [ "-" | "+" ] ( INT | FLOAT ) | "true" | "false" | "nil" | Regex ;
String         = STR_BEGIN { STR_TEXT | STR_GVAR | INTERP_BEGIN Expr INTERP_END } STR_END ;
Regex          = REGEX ;
```

`*` and `**` are prefixes only at the start of an element — directly after `(`, `[`, `{` or
`,`, or at the start of a statement for a rest target — where a binary operator cannot
stand, so `a * b` and `a ** b` keep their one reading (D16). A line that starts with `*`
continues the line before it (§3.10) unless it begins a target list: a `*` at bracket depth
zero followed, before the line ends, by a comma and then `=` or `:=` starts a statement of
its own. Read as a continuation that line would be a syntax error, so the rule takes away
no program.

### 4.1 Closures

`{ … }` is the closure literal, and with the anonymous `fn` below it is one of the two
function-value forms — the short one, which a library calls.

```
{ it * 2 }               # no parameter list -> one implicit parameter, `it`
{ (x) -> x * 2 }         # one parameter
{ (k, v) -> "${k}=${v}" }  # two
{ (_, v) -> v }          # first parameter unused
{ () -> 42 }             # explicitly zero parameters
{ 42 }                   # same thing, `it` simply goes unused
```

Parameter lists are parenthesised everywhere in the language (D14), so a closure and a named
function declare parameters the same way:

```
fn add(a, b) { a + b }
add2 = { (a, b) -> a + b }
```

**Parsing.** After `{`, if the next token is `(`, the parser skips to the matching `)` and
checks whether the following token is `->`. If it is, the parenthesised text is a parameter
list; otherwise it is the start of the body (a `GroupExpr`). This is the same bounded
lookahead as §3.12 and requires no backtracking of parse actions.

If a closure declares no parameter list, it implicitly declares one parameter named `it`.
`it` is an ordinary local inside the closure and may be shadowed by an explicit parameter.

A closure is an ordinary value. There is no separate concept of a "block", and therefore no
`&f` syntax for passing a function where a block is expected:

```
double = { it * 2 }
[1,2,3].map(double)      # same as
[1,2,3].map { it * 2 }   # trailing closure = last argument
```

**The anonymous `fn`.** Dropping the name from a `fn` makes it an expression and nothing
else: it is not hoisted, it binds nothing, and its value is the only way to reach it.

```
add  = fn(a, b) { a + b }        # a function value
add(2, 3)                        # 5
fn(x) { x * 3 }(5)               # 15 — called where it stands
[1,2,3].map(fn(x) { x * 2 })     # a closure would do as well
task = async fn(u) { http.get(u) }   # §8.14, the same modifier
```

**The arrow form.** `(params) -> { body }` is that same anonymous `fn` with the keyword
left out — the same node, the same value, nothing else changed. The parameters are outside
the braces, so the braces are a **body** and not a value, which is the whole difference
from the closure literal that reverses them:

```
add = (a, b) -> { a + b }        # the same function as fn(a, b) { a + b }
(x) -> { x * 3 }(5)              # 15
[1,2,3].map((x) -> { x * 2 })    # [2,4,6]
{ (x) -> x * 2 }                 # a closure: the braces are the value (§4.1 above)
```

The body is braced, and the braceless arrow keeps its one meaning — the closure's
parameter list — so `(x) -> x * 2` is a diagnostic that names both replacements (§5.6).
`async` has no keyword to stand in front of here and stays with `fn` (§8.14). Two
positions read these tokens before this rule does, and each keeps its reading: a header,
where the `{` opens the body (§3.11), and a `match` arm's pattern, where the `->` opens the
arm (§5.3). Both take parentheses when an arrow function is really meant:
`if ((x) -> { x })(1) { … }`.

Either spelling is a **function**, not a closure, in the two ways a program can tell
(§7.7): its arity is checked, and a `return` inside it returns from it rather than from the
function around it. Which form to reach for is therefore a question of what the body does —
`{ … }` for the short one that a library calls, `fn(…) { … }` or `(…) -> { … }` for the one
with an interface of its own:

```
f = fn(a, b) { a + b }
f(1)                     # error: function expects 2 argument(s), got 1
g = { (a, _) -> a }
g.call(1)                # 1 — a closure takes what it is given (§7.7)
```

### 4.2 Calls

* `x.f` with no parentheses is a **method call with zero arguments**, not a field access.
  Values have no fields.
* Paren-less calls **with** arguments (`say "hi"`) are not supported. Always write `println("hi")`.
* A trailing closure after `)` or after a method name is appended as the **last argument**:
  `xs.map { … }` ≡ `map(xs, { … })`, and `xs.reduce(0) { … }` ≡ `reduce(xs, 0, { … })`.
* A trailing closure binds to the **nearest preceding call**: `a.map { … }.join(",")` parses
  as `((a.map{…}).join(","))`.
* An argument written `name = value` binds the callee's **parameter** of that name
  (`f(1, c = 5)`, §8.7). Named arguments follow every positional one, and each name may be
  given once. There is no second spelling: `f(a: 1)` is a §5.6 diagnostic, and an
  assignment in argument position is written with its own parentheses, `f((x = 5))`.

### 4.3 UFCS

`x.f(y)` resolves in this order (D18):

1. a function the program can see under that name → `f(x, y)`: a binding in lexical scope
   that holds a function (a `fn`, a closure, a parameter), or else a host function
   installed with `Register` (§13.2). This is the order `f(x, y)` already uses, which is
   what makes the two spellings one call — and what keeps a stdlib row added later from
   taking `xs.mean` away from a program's own `fn mean` (§21.2). A binding of that name
   holding something other than a function — a module above all — is not a candidate and
   does not hide the row: `count = 0` leaves `xs.count { … }` to the stdlib, and
   `nil.json` encodes under `include json` as it does without it. A name an `include`
   introduced is the module for its whole scope (§12.8), assignment included, so it is
   never a candidate here either: `x.json` stays the one spelling of the `json` function
   under `include json`, as `json(x)` is refused there;
2. the stdlib method table for `x`'s kind (§12) — an exact name match;
3. a builtin of that name (§12.1) → `f(x, y)`;
4. otherwise `undefined method 'f' for string`.

A record's own field comes before all of these on its shape (§7.8). The `in` operator is
not a method call: `x in c` asks the `has` row of `c`'s kind, and a program's own `fn has`
does not change what the operator means.

Consequences: `len(s)` and `s.len` are the same function; `json(x)` and `x.json` are the same
function (and where an `include` has made `json` the module, `x.json` is the only spelling
of it, §12.8); and a user function is immediately usable as a method:

```
fn shout(s) { s.upper + "!" }
"yes".shout         # "YES!"
```

`?.` short-circuits: if the receiver is `nil` the whole postfix expression is `nil` and the
arguments are **not** evaluated.

### 4.4 Modifiers

Only `if` and `while`. They apply left to right and each wraps everything to its left:

```
x = 1 if c
x += 1 while x < 5
```

There are no `unless`, `until` or `rescue` modifiers.

### 4.5 Static parse restrictions

The grammar above admits two constructs that other languages resolve with a surprising
precedence rule. mzs rejects them instead (D16):

1. **Unary minus in front of `**`.** `UnaryExpr = ("!"|"-"|"+") UnaryExpr | PowExpr` formally
   yields `-(2 ** 2)`. If the operand of a unary `-`/`+` is a `PowExpr` with a top-level
   `**`, the parser reports `ambiguous: write -(2 ** 2) or (-2) ** 2`.
2. **A trailer on a numeric literal to the right of a range.** `RangeExpr` formally yields
   `0..(5.map { … })`. If the right operand of a range is a numeric literal **and** carries
   at least one `Trailer`, the parser reports `ambiguous range: write (0..5).map`.
   The restriction is deliberately narrow: `0..xs.len` and `0..n.abs` are legal and mean what
   they say. Nobody calls a method on a numeric literal used as a range bound, and everybody
   writes `0..5.map { … }`.

Both checks run on the node immediately after it is built; no backtracking is required.

---
## 5. Operator precedence and `match`

### 5.1 Precedence

From tightest (1) to loosest (14). All levels are left-associative unless noted.

| # | Operators | Assoc | Notes |
|---|---|---|---|
| 1 | `x.y` `x?.y` `x(…)` `x[…]` `x {…}` | left | postfix trailers |
| 2 | `**` | **right** | |
| 3 | `!` `-` `+` (unary) | right | `-x ** y` is a parse error (§4.5) |
| 4 | `*` `/` `%` | left | integer `/` when both sides are Int |
| 5 | `+` `-` | left | `+` also concatenates String/Array |
| 6 | `..` `..<` | **non-assoc** | `1..2..3` is a parse error |
| 7 | `in` | **non-assoc** | membership, always Bool (§8.5); `a in b in c` is a parse error |
| 8 | `<` `<=` `>` `>=` `<=>` | left | |
| 9 | `==` `!=` `~` `!~` | left | `~` is regex match, always Bool (D5) |
| 10 | `&&` | left | short-circuit, returns an operand |
| 11 | `\|\|` | left | short-circuit, returns an operand |
| 12 | `??` | left | fires on `nil` only, not on `false` |
| 13 | `? :` and `try … else … ensure …` | **right** | the `else` and `ensure` clauses bind to the nearest `try` (§8.11) |
| 14 | `=` `:=` `+=` `-=` `*=` `/=` `%=` `**=` `\|\|=` `&&=` `??=` | **right** | |
| 15 | modifiers `if` `while` | left | statement level only |

`in` sits where it does so that both of its neighbours read the way they are written: the
range is its operand (`a in 1..20` is `a in (1..20)`, never `(a in 1)..20`), and a
condition joined with `&&` groups around it (`a in xs && b` is `(a in xs) && b`).

Consequences worth pinning as tests:

```
a = b || c          # (a = (b || c))
!x == y             # ((!x) == y)
1 + 2 == 3          # ((1+2) == 3) => true
'a' + 'b' == 'ab'   # true
a ?? b ?? c         # ((a ?? b) ?? c)
a in 1..20          # (a in (1..20))
a in xs && b        # ((a in xs) && b)
x = 1 if c          # the modifier binds loosest
```

### 5.2 `match`

`match` replaces the `if`/`else if` ladder, which is the shape ~136 of the 272 production
conditions are written in.

```
match Subject {
  Pattern [, Pattern…] [if Guard] -> Expr | Closure
  …
  else -> Expr | Closure
}
```

Arms are separated by a newline or `;`, so `match` works on one line.

### 5.3 Patterns

| Form | Fires when |
|---|---|
| a literal (`"yes"`, `42`, `true`, `nil`) | `subject == pattern` |
| a regex literal, or any expression of kind regex | `subject ~ pattern` |
| a record's name (`Money`) | the subject was built by that `record` declaration (§7.8) |
| an enum's name (`Shape`) | the subject was built by a variant of that `enum` declaration (§7.9) |
| `Money {k: p, …}` | the subject was built by the record constructor the name holds when the arm runs, and fits the dict pattern — a record shape (§8.15) |
| `money.Money {k: p, …}` | the same, for a record the included module `money` exports — known only under `Options.CompileIncludes` (§7.8) |
| `in expr` | `expr.has(subject)` — array, range, dict keys, or substring of a string |
| `if expr` | `expr` is truthy (the subject is not consulted) |
| `[p, …]` | the subject is an array (or range) of exactly that length and every position fits — a bare name binds it (§8.15) |
| `{k: p, …}` | the subject is a dict (a record is one) that has every key named and every value fits — a bare name binds it, `k: in expr` asks membership; other keys are ignored (§8.15) |
| `else` | always; allowed only as the last arm |
| any other expression | `subject == expr` |

Several patterns in one arm, separated by `,`, mean "or". An `if Guard` after the patterns is
an additional "and".

**Inside a pattern or a guard, a `->` at bracket depth zero ends it** — the same kind of
rule §3.11 has for the `{` of a header, over the other token that can close a construct.
That is what keeps `(1) -> { … }` an arm with a parenthesised pattern and a block body
instead of the arrow function of §4.1; inside a bracket, an argument list or the arm's own
body the arrow means what it means everywhere else:

```
match n { (1) -> { "one" }; else -> "many" }      # a pattern, then the arm's body
match n { 1 -> (y) -> { y + 1 }; else -> nil }    # the body is an arrow function
```

An array pattern and a dict pattern are the forms that **bind**, so each must be the only
pattern in its arm — "or" over patterns that bind different names has no reading the body
could rely on — and each needs a subject, because with none every pattern is a condition
(§5.4). The names one binds live in the arm's own scope: the guard sees them, and nothing
after the arm does.

```
match order {
  [x, y]        -> x + y          # binds both
  [0, n]        -> n              # a literal element still compares
  [m, n] if m > n -> "desc"       # the guard sees the bindings
  else          -> 0
}
```

`in [1, 2]` and `[a, b]` are different questions and stay spelled differently: the first asks
whether the subject is *in* that array, the second takes the subject *apart*. To compare
against an array value rather than destructure it, parenthesise it — `(xs) ->` — or compare in
a guard. The same holds for a dict: `({a: 1}) ->` is equality with that dict, while
`{a: 1} ->` fires on any dict whose `"a"` is `1`.

A `[` or `{` is a pattern only when it is the **whole** pattern or the whole element of
one: the token after its close is `,`, `]`, `}`, `->`, `if` or an assignment operator — and,
in a `for` header, the `in` that ends the loop variables. So
`{a: 1}.len ->` and `{a: 1} in xs ->` are the operands they read as, a dict literal with a
method or an operator after it, and are compared as any expression is.

### 5.4 `match` with no subject

With the subject omitted, every pattern is evaluated as a boolean condition. This is the full
replacement for an `if`/`else if` ladder:

```
intent = match {
  yes                -> "confirm"
  s ~ /\boperator/i  -> "handoff"
  s.len > 500        -> "too_long"
  else               -> "unknown"
}
```

### 5.5 Value and evaluation

Arms are tested top to bottom and the first match wins. The value of the `match` is the value
of the winning arm's body. With no matching arm and no `else`, the value is `nil` — except
in a checked match over an enum's variants, which raises (§7.9). The subject is evaluated
exactly once.

```
s = $__sent.lower.trim

intent = match s {
  in ["yes", "yeah", "sure", "ok"]                  -> "confirm"
  in ["no", "nope", "nah"]                          -> "decline"
  /\boperator|\/operator|transfer.{0,12}operator/i  -> "handoff_operator"
  /all topics|main menu|\bmenu\b/i                  -> "main_menu"
  /hello|good morning|good evening|\bhi\b/i         -> "greeting"
  else                                              -> "unknown"
}
```

On one line:

```
match $__sent.lower.trim { "yes" -> 1; "no" -> 0; else -> nil }
```

### 5.6 Ambiguity diagnostics

Each row is its own named diagnostic test (A2). The point is that anyone pasting Ruby, or
code written against an older draft of this document, gets one precise fix-it rather than a
cascade.

| Input | Diagnostic |
|---|---|
| `-2 ** 2` | `ambiguous: write -(2 ** 2) or (-2) ** 2` |
| `0..5.map { it }` | `ambiguous range: write (0..5).map` |
| `1..2..3` | `range operator is non-associative` |
| `xs[a..<]` | `an open range ends at the last element; write x[a..]` |
| `for i in 1.. { … }`, `(1..)` | `an endless range is not a value; for a counter write seq { (i) -> i + 1 }` |
| `x = ..5` | `a range needs both bounds outside an index; x[..b] slices from the start` |
| `xs[a.., n]` | `an open range is the whole index: write x[a..] or x[..b], not x[a.., n]` |
| `xs[c ?? a..]` | `an open range is the whole index: write x[a..] or x[..b], not an operand of another operator` |
| `a in b in c` | `'in' is non-associative: write (a in b) in c if that is what you meant` |
| `f(1, a: 2)` | `a named argument is written 'a = …'; for a dict argument write f({a: …})` |
| `f(a = 1, 2)` | `a positional argument may not follow a named one; move it before 'a = …'` |
| `f(a = 1, a = 2)` | `argument 'a' is named twice` |
| `f(a = 1) { … }` | `a trailing closure is a positional argument, so it cannot follow the named argument 'a = …': pass the closure by name too, or give every argument by position` |
| `s == /re/` | `'==' with a regex operand: use '~' to match` |
| `s =~ /re/` | `'=~' is not an mzs operator; use '~'` |
| `x.empty?` | `'?' is not part of an identifier; did you mean 'empty'?` |
| `x.downcase` | `undefined method 'downcase'; did you mean 'lower'?` |
| `a and b`, `a or b`, `not a` | `'and'/'or'/'not' are not mzs keywords; use '&&', '\|\|', '!'` |
| `if c do … end` | `'do'/'end' are not mzs keywords; use braces: if c { … }` |
| `elsif c { … }` | `'elsif' is not an mzs keyword; use 'else if'` |
| `unless c { … }` | `'unless' is not an mzs keyword; use 'if !(c)'` |
| `until c { … }` | `'until' is not an mzs keyword; use 'while !(c)'` |
| `loop { … }` | `'loop' is not an mzs keyword; use 'while true { … }'` |
| `def f() { }` | `'def' is not an mzs keyword; use 'fn'` |
| `%w[a b]` | `'%w' is not mzs; write ["a", "b"]` |
| `:name` | `mzs has no symbols; write "name"` |
| `[a: 1]` | `a dict is written {a: 1}` |
| `[:]` | `the empty dict is written {}` |
| `{1: "A"}` | `a dict key that is not a string takes '->', not ':'` |
| `{a: 1, (k) -> 2}` | `a computed dict key takes ':', not '->': write (k): v` |
| `f {a: 1}` | `a dict after a call is written f({a: 1})` |
| `if c {a: 1}` | `this '{' opens the if body; write { {a: 1} } for a dict` |
| `k => v` | `'=>' is not an mzs operator; write {k: v} for a dict, { (x) -> … } for a closure` |
| `{ \|x\| … }` | `closure parameters are parenthesised: { (x) -> … }` |
| `x &. y` | `'&.' is not an mzs operator; use '?.'` |
| `a & b` | `'&' is not an mzs operator; use band(a, b), or '&&' for logical and` |
| `a \| b` | `'\|' is not an mzs operator; use bor(a, b), or '\|\|' for logical or` |
| `a ^ b` | `'^' is not an mzs operator; use bxor(a, b), or '**' to raise to a power` |
| `a rescue b` | `'rescue' is not an mzs keyword; use 'try a else b'` |
| `import lib from "…"`, `require "…"`, `use lib` | `'import' is not an mzs keyword; use 'include': include lib from "./lib.mzs"` |
| `"#{x}"` | `string interpolation is "${x}"` |
| `1...5` | `'...' is not an mzs operator; use '..<'` |
| `a::B` | `'::' is not an mzs operator; use '.'` |
| `str =! "x"` | `unexpected '!' after '='; did you mean '!='?` |
| `x.to_s`, `x.to_i`, `x.to_f`, `x.to_a`, `x.to_h`, `x.to_json` | `undefined method; use 'str' / 'int' / 'float' / 'array' / 'dict' / 'json'` |

---
## 6. AST

Package `internal/ast`. Every node implements `Node`:

```go
type Node interface {
    Pos() token.Pos
    End() token.Pos
    node()
}
type Expr interface { Node; expr() }
type Stmt interface { Node; stmt() }   // every Expr is also a Stmt via ExprStmt
```

### 6.1 Node list

**Root / statements**

| Node | Fields |
|---|---|
| `Program` | `Stmts []Stmt`, `File string` |
| `ExprStmt` | `X Expr` |
| `ReturnStmt` | `X Expr` (may be nil) |
| `BreakStmt` | `X Expr` (may be nil), `Label string` ("" for none, §8.10) |
| `NextStmt` | `X Expr` (may be nil), `Label string` |
| `FnDecl` | `Name string` (empty for the anonymous form, §4.1), `Params []Param`, `Body *BlockStmt`, `Async bool` (§8.14) |
| `RecordDecl` | `Name string`, `Fields []Param` (no `*rest`), `Type any` — the runtime's record type, filled at compile time the way `RegexLit.compiled` is (§7.8); `Enum *EnumDecl` — the enum it is a variant of, or nil (§7.9) |
| `EnumDecl` | `Name string`, `Variants []*RecordDecl`, `Type any` — the runtime's enum type, filled at compile time (§7.9) |
| `BlockStmt` | `Stmts []Stmt` — a statement list; carries its own scope (§8.2). An Expr as well as a Stmt: its value is its last statement (§8.1), which is what a braced `try` clause is (§8.11) |

**Control flow (expressions)**

| Node | Fields |
|---|---|
| `IfExpr` | `Cond Expr`, `Then *BlockStmt`, `Else Stmt` (nil, `*BlockStmt`, or a nested `*IfExpr` for `else if`) |
| `WhileExpr` | `Cond Expr`, `Body *BlockStmt`, `Label string` ("" for none, §8.10) |
| `ForExpr` | `Label string`, `KeyVar string`, `ValVar string` (may be ""), `KeyPat Expr`, `ValPat Expr` (a pattern in place of the name, else nil), `Iter Expr`, `Body *BlockStmt` |
| `MatchExpr` | `Subject Expr` (nil for the subject-less form), `Arms []MatchArm` |
| `TryExpr` | `X Expr`, `Var string` (may be ""), `Fallback Expr` (nil with no `else`), `Ensure *BlockStmt` (nil with no `ensure`) — `X` and `Fallback` hold a `*BlockStmt` in the braced form (§8.11) |

**Expressions**

| Node | Fields |
|---|---|
| `NilLit` | — |
| `BoolLit` | `Value bool` |
| `IntLit` | `Value int64` |
| `FloatLit` | `Value float64` |
| `StrLit` | `Parts []StrPart` — each part is `{Text string}` or `{Expr Expr}`; a literal string has one text part |
| `RegexLit` | `Pattern string`, `Flags string`, `compiled *rx.Regexp` (filled at compile time) |
| `ArrayLit` | `Elems []Expr` |
| `DictLit` | `Keys []Expr`, `Vals []Expr` (parallel, insertion order); a `**d` entry is a `*Splat` key with a nil value |
| `Ident` | `Name string` |
| `GlobalVar` | `Name string` (includes the `$`) |
| `UnaryExpr` | `Op token.Kind`, `X Expr` |
| `BinaryExpr` | `Op token.Kind`, `L, R Expr` — arithmetic, comparison, match, and `in` (§8.5) |
| `LogicalExpr` | `Op token.Kind` (`&&`, `\|\|`, `??`), `L, R Expr` — short-circuit |
| `TernaryExpr` | `Cond, Then, Else Expr` |
| `RangeExpr` | `Lo, Hi Expr`, `Exclusive bool` (set by `..<`) |
| `AssignExpr` | `Target Expr` (`*Ident`, `*GlobalVar`, `*IndexExpr`, `*FieldExpr`), `Op token.Kind` (`=`, `:=`, `+=`, …), `Value Expr` |
| `ArrayPattern` | `Elems []Expr`, `Brackets bool` — one entry per position; a target or a nested pattern on the left of `=`, a binding name or a compared expression in a `match` arm (§8.15) |
| `DictPattern` | `Module *Ident` (the qualifier of `money.Money {…}`, else nil), `Record *Ident`, `Alt Expr`, `Entries []DictPatternEntry`, `HasRest bool`, `Rest *Ident` — `{name, age: a, **rest}`, or `Money {amount}` with `Record` set and, for the two shapes a trailing closure also has, `Alt` the call reading; each entry is `Key string` and where its `Value` goes (a target on the left of `=`, a binding name, a nested pattern or a compared expression in an arm), with `In` for `key: in expr` and `Short` for `{name}`; `Rest` is nil for the anonymous `**` of an arm (§8.15) |
| `DestructureAssign` | `Pattern Expr` (an `ArrayPattern` or a `DictPattern`), `Op token.Kind` (`=` or `:=`), `Value Expr` |
| `IndexExpr` | `X Expr`, `Index Expr`, `Index2 Expr` (nil unless `a[i, n]`) |
| `FieldExpr` | `X Expr`, `Name string` — `m.amount` as a target only (§7.8); the same spelling read is a `MethodCall` with no arguments |
| `CallExpr` | `Fn Expr`, `Args []Expr`, `Named []NamedArg` (the `name = value` arguments, §8.7) |
| `MethodCall` | `Recv Expr`, `Name string`, `Args []Expr`, `Named []NamedArg`, `Safe bool` (`?.`) |
| `FuncLit` | `Params []Param`, `Body *BlockStmt`, `ImplicitIt bool` |
| `GroupExpr` | `Stmts []Stmt` — `( a; b; c )`, value is the last |
| `Splat` | `X Expr`, `Double bool` — `*x` in an array literal, an argument list or a pattern, `**x` as a dict key; `X` is nil for the anonymous `*` of a match pattern (§8.16) |

**Support types**

```go
type Param struct { Name string; Default Expr; Rest bool; Pos token.Pos
                    Contract string; Nilable bool; ContractPos token.Pos } // RFC 0010
type NamedArg struct { Name string; Value Expr; NamePos token.Pos; Spread bool }  // `name = v`, or `**d` with Spread (§8.7, §8.16)
type StrPart struct { Text string; Expr Expr }   // exactly one of the two is set

type ArmKind uint8
const (
    ArmValue ArmKind = iota // equality, or match when the pattern is a regex
    ArmIn                   // `in expr`
    ArmGuard                // `if expr`
    ArmElse                 // `else`
    ArmArray                // `[x, y]` — an array pattern, which binds
    ArmDict                 // `{kind: k}` — a dict pattern, which binds (§8.15)
)

type MatchArm struct {
    Kind  ArmKind
    Pats  []Expr      // ArmValue / ArmIn: more than one means "or"; ArmArray, ArmDict: exactly one
    Guard Expr        // the arm's `if` condition; may be nil
    Body  *BlockStmt
    Pos   token.Pos
}
```

A trailing closure is **not** a separate field: the parser appends it to `Args`. There is no
`Block`, no `BlockRef` and no `IsBlock` anywhere in the AST, because there is no block
concept in the language (§4.1).

### 6.2 Desugarings performed by the parser

| Surface syntax | AST produced |
|---|---|
| `else if` | nested `IfExpr` in `Else` |
| `{ B }` in body position | `BlockStmt` — evaluated immediately, in its own scope |
| `{ B }` in expression position | `FuncLit{ImplicitIt: true, Params: [it]}` |
| `{ (x) -> B }` | `FuncLit{Params: [x]}` |
| `{ B }` following a call | appended to that call's `Args` |
| `[1, 2]` | `ArrayLit` |
| `{a: 1}` | `DictLit` with `StrLit"a"` as the key |
| `{}` | `DictLit{}` |
| `a..<b` | `RangeExpr{Exclusive: true}` |
| `x if c` | `IfExpr{Cond: c, Then: BlockStmt{x}}` |
| `x while c` | `WhileExpr{Cond: c, Body: BlockStmt{x}}` |
| `try X else Y`, `try { … } ensure { … }` | `TryExpr` — the braced clauses are `BlockStmt`s, not closures |
| `a += b` | `AssignExpr{Op: PLUS_EQ}` (evaluator does read-modify-write; target evaluated once) |
| `a \|\|= b` | `AssignExpr{Op: OR_EQ}` — `b` evaluated only if `a` is falsy |
| `a ??= b` | `AssignExpr{Op: NIL_EQ}` — `b` evaluated only if `a` is nil |
| `"a${b}c$d"` | `StrLit{Parts: [text "a", expr b, text "c", expr GlobalVar("$d")]}` |
| `f(1, b = 2)` | `CallExpr{Args: [1], Named: [{b, 2}]}` — the name binds a parameter at the call (§8.7) |
| `a in xs` | `BinaryExpr{Op: KW_IN}` — evaluated as `xs.has(a)`, always a Bool (§8.5) |
| `x.foo` (no parens) | `MethodCall{Args: nil}` |
| `a, b = xs`, `[a, b] = xs` | `DestructureAssign{Pattern: ArrayPattern{[a, b]}}` (§8.15) |
| `[x, y] ->` in a `match` arm | `MatchArm{Kind: ArmArray, Pats: [ArrayPattern{[x, y]}]}` |
| `{name, age: a} = u`, `{kind: k} ->` | `DestructureAssign{Pattern: DictPattern{…}}`, `MatchArm{Kind: ArmDict, Pats: [DictPattern{…}]}` |

### 6.3 Compile step

`Compile` walks the AST once after parsing and:

1. compiles every `RegexLit` (errors surface at compile time, not at eval time);
2. resolves UFCS: every `MethodCall` whose name is not in the receiver-kind method table is
   rewritten to a `CallExpr` on the named function, or reported as `undefined method` with a
   did-you-mean suggestion drawn from the rename table of §19.2. One whose name *is* in the
   table but is also bound somewhere in the unit — in scope, or by a binding that follows
   a `fn` whose body calls it — is marked, so that the evaluator tries the binding first
   when it holds a function (§4.3) and pays nothing otherwise;
3. resolves local variable slots per scope (a `map[string]int` per scope, so the evaluator
   uses slice indices, not map lookups, in the hot path);
4. marks each `Ident` as one of `LocalRef` / `GlobalRef` / `FuncRef`, and reports anything
   left over as `undefined variable`;
5. constant-folds literal arithmetic and string concatenation;
6. rejects `==`/`!=` with a `RegexLit` operand (D5), which is the one type error catchable
   statically and the most likely paste mistake;
7. records the maximum frame size for pre-allocation.

`Compile` is pure and its output (`*Program`) is **immutable and safe for concurrent use by
many goroutines**. All mutable state lives in the per-`Run` frame.

---
## 7. Values and the object model

### 7.1 The nine kinds

| Kind | Go representation | Literal | Notes |
|---|---|---|---|
| `KNil` | — | `nil` | falsy |
| `KBool` | `bool` | `true` / `false` | `false` is the only falsy non-nil |
| `KInt` | `int64` | `42`, `0xff` | overflow promotes to `KFloat` |
| `KFloat` | `float64` | `1.2`, `1e9` | |
| `KString` | `string` (UTF-8, immutable) | `"a"`, `'a'` | rune-indexed |
| `KRegex` | `*rx.Regexp` | `/re/i` | immutable, shared |
| `KArray` | `*[]Value` | `[1,2]` | reference semantics, mutable |
| `KDict` | `*OrderedDict` | `{a: 1}` | insertion-ordered, reference semantics, mutable |
| `KFunc` | `*Func` | `fn f(…) { … }`, `{ (x) -> … }` | closures capture by reference |

`Value` is a **struct**, not an interface, to keep the hot path allocation-free:

```go
type Value struct {
    k   Kind
    n   int64          // KInt; KBool (0/1); KFloat via math.Float64bits
    s   string         // KString
    ptr unsafe.Pointer // KRegex/KArray/KDict/KFunc (implementers may use `any` instead;
}                      //  the exported API is identical either way)
```

Implementers MAY use `p any` instead of `unsafe.Pointer`; the exported API in §13 is
normative, the layout is not. What **is** normative: `Value` is comparable-by-copy for
nil/bool/int/float/string without allocation, and passing a `Value` never allocates.

Four more kinds exist that no literal writes down: `range` (§8.6), `time` (§12.8), `task`
(§8.14) and `seq` (§12.14). Each is a kind in every other sense — `type` names it, `is`
answers for it, dispatch has a table for it — and each is produced by an operation rather
than by syntax, which is the only reason it is not in the table above.

### 7.2 Type names (`type(x)`)

`"nil" "bool" "int" "float" "string" "regex" "array" "dict" "function"`, plus the kinds a
script can produce but not write a literal for: `"range"` (§8.6), `"time"` (§12.8),
`"task"` (§8.14) and `"seq"` (§12.14).

`is` answers the same names, with one deliberate disagreement: a Range answers `true` to
`is("array")` (§12.10) and a `seq` answers **false**. A range can be materialised on
demand under the collection cap and a seq is the value that refuses to be, so host code
that takes an array must not be handed one by accident.

A dict built by a `record` constructor reports the record's name instead — `type(m)` is
`"Money"` — and answers `is("dict")` with `true`, because that is what it is (§7.8). It is
the one place a type name is not a kind name, and the one place the set is open: a program
declares its own. A variant of an `enum` is such a record, and `is` answers the enum's name
for it as well (§7.9).

`is` also answers two names that are not kinds of their own: `"number"`, true for an int
or a float, and `"task"` itself. A program could declare a record named either before they
were added, so for these two alone a record or enum of that name declared in the run
answers first; every name above answers before any record, so `record int(x)` does not
change what `is(1, "int")` says. A parameter contract reads the same table (§8.7).

The data structure is called a **dict**, never a "map" — `map` is the higher-order function
(§12.3), and one name may not mean two things (D17).

### 7.3 Truthiness (D6)

`nil` and `false` are falsy. **Everything else is truthy**, including `0`, `0.0`, `""`,
`[]`, `{}`, and `NaN`. It differs from Go, Lua, Python and JavaScript — do not "fix" it.
It is why `s.index(/re/)` returning `0` (a match at position 0) is still truthy.

### 7.4 Equality

`==` compares by kind and value:

* `nil == nil` → true; `nil == anything-else` → false.
* Int vs Float: compared numerically (`1 == 1.0` → true).
* String vs String: byte-exact (no case folding, no normalisation).
* Array/Dict: deep structural equality, element order significant for arrays, insertion
  order **in**significant for dicts. A record's label is not an entry and takes no part:
  `Money(1500, "RUB") == {amount: 1500, currency: "RUB"}` is **true** (§7.8), and `hash`
  ignores the label for the same reason.
* Func: identity. A `task` and a `seq` likewise: two are the same one or they are not.
  Comparing sequences by their elements would mean running both, and a `==` that consumes
  its operands is not one (§12.14). For the same reason a seq is not ordered (§7.5), not a
  dict key (§7.6) and has no JSON form (§12.14).
* Regex on exactly one side: a **compile error** — use `~` (D5). If the regex only becomes
  known at runtime, `==` compares two regexes by source+flags and is `false` against any
  other kind.
* Number vs String: `false`. There is no coercion (§9.1).
* Every other cross-kind comparison → false (never an error).

`!=` is `!(a == b)`. There is no `===`.

### 7.5 Ordering

`<`, `<=`, `>`, `>=`, `<=>` are defined for: Int/Float (numeric, mixed allowed), String
(lexicographic by UTF-8 code point), Array (element-wise, then by length), and Bool
(`false < true`). `<=>` returns `-1|0|1`, or `nil` for incomparable operands.

Mixed number/string ordering is an **error**: `cannot compare string with int`. Convert
explicitly with `.int` or `.float` (§9.1).

### 7.6 Hashing / dict keys

Keys may be `nil`, `bool`, `int`, `float`, `string`, or `regex` (hashed by
source+flags). `1` and `1.0` are the **same** key (normalised to Int when integral).
Array/Dict/Func keys are an error: `dict key must be hashable, got array`, and so are the
kinds with no value to hash until something runs them — a `task` and a `seq` (§12.14).

A literal of any of those kinds is a key in the literal syntax too, written with `->`
(§3.12); `set` and a computed key `(k):` take the rest. All three build the same dict:

```
{1 -> "A"}                      # the Int key 1
{(1): "A"}                      # the same key, computed
d = {}; d.set(1, "A"); d        # and the same again
```

The rendering is a separate question: `str`, `json` and the CLI print a dict as a JSON
object, and JSON has string keys only, so a key is written out as `str(key)` (§12.7). Two
keys that differ only in kind — `1` and `"1"` — are two entries that print alike.

`OrderedDict` layout:

```go
type OrderedDict struct {
    idx  map[dictKey]int
    keys []Value
    vals []Value
}
```

Deleting a key tombstones the slot; iteration skips tombstones; `len` is O(1).

### 7.7 Functions and closures

```go
type Func struct {
    Name    string
    Params  []Param
    Body    *ast.BlockStmt
    Env     *Env          // captured lexical environment (by reference)
    Host    HostFunc      // non-nil for host/builtin functions
    Arity   int           // -1 for variadic
    Lambda  bool           // true for a `{ … }` literal, false for a `fn`, named or not
}
```

Closures capture their defining `Env` **by reference**: a function that assigns to an outer
local mutates the outer local.

Arity: calling with too few arguments fills the missing parameters with their defaults; a
missing argument with no default is `ArgumentError: f expects 2 arguments, got 1`. Extra
arguments are an error unless the function has a `*rest` parameter.

A `fn` is checked whether or not it has a name: the anonymous form of §4.1 is the same
value in every respect but the binding it does not make.

**Closure literals are exempt from the arity check**, because they are handed to library
functions that decide how many values to pass: extra values are dropped and missing ones
become `nil`. That is what lets `dict.each { (k, v) -> … }` and `dict.each { it }` both work.
A closure literal invoked as a body (`if`, `while`, `for`, a `match` arm) additionally
propagates `return`/`break`/`next` to its enclosing function or loop (§8.10).

### 7.8 Records

```
record Money(amount, currency = "RUB")

m = Money(1500, "USD")
m.amount                    # 1500
type(m) == "Money"          # true
m.is("dict")                # true — it never stopped being one
match m { Money -> … }      # dispatch on the shape
```

A record is **not a tenth kind**. It is a name for a shape over the dict of §7.1, so the
value model, JSON, equality, hashing, iteration and every row of §12.4 are untouched. What
the declaration adds is exactly two things: a constructor bound to the name, and a label
the values it builds carry.

**The declaration.** `record Name(FieldList)` is a statement, and it hoists like a named
`fn` (§8.2), so the shape may be used above the line that names it. `Name` becomes an
ordinary binding holding the constructor, which is an ordinary function value: it may be
passed, stored and called through a variable. A field list is a parameter list minus
`*rest` (§4), and that is not a coincidence — the constructor binds its fields by the rules
of §8.7 and nothing else:

```
Money(700)                        # {"amount":700,"currency":"RUB"} — a default is filled
Money(currency = "EUR", amount = 3)   # a field by name
Money()                           # argument: Money expects 2 argument(s), got 0
Money(1, curency = "EUR")         # argument: Money has no parameter named 'curency'; it takes …
```

The dict comes out with the fields as string keys in **declaration order** (D11), and a
default is evaluated at each call, in the scope the declaration stands in.

A field may carry a contract, as a parameter may (§8.7): `record Money(amount: int,
currency: string = "RUB")` refuses `Money("5")` with an `argument` error at the `"5"`. The
contract is checked by the constructor only; a later `m["amount"] = "x"` is not checked.

**Reading a field.** `m.amount` is the field. It is resolved where the file compiles: the
name must be a field of some `record` declared in the same compilation unit, and a
receiver's shape is no more known statically than its kind is, so the dispatch itself
happens at run time. Two consequences, both normative:

* A field **wins over a stdlib row of the same name** on that shape: `record Page(len, …)`
  makes `p.len` the field. Nothing is lost — UFCS gives every row a prefix spelling, so
  `len(p)` is still the entry count (D18) — and the compile pass emits a warning at the
  declaration saying so (§17).
* A shape declared in **another module** is known by its field names only when the host
  sets `Options.CompileIncludes` (§13.2), and the CLI does. Then the compile step reads,
  through `ModuleLoader`, each `include … from` that stands at the **top level** of the
  file, and the fields of every record the module exports — `export record Name(…)`, or a
  bare `export Name` of a top-level record — resolve as this unit's own do: `m.amount`,
  `m.amount = v`, and the record pattern `money.Money {amount} ->` (§8.15). Without it, and
  for an include inside a block (which may never run, so it is not read), such a field is
  read and written with `m["amount"]`. `type(m)` and `m.is("Money")` work either way,
  because the label rides on the value. The rules that keep the reading safe:

  - **A read that fails is not a compile error.** The include fails when it runs, where and
    how it always did, and `try` catches it there; the failure only explains a `.field`
    nothing else resolved — `undefined method 'amount'; module 'money' could not be read at
    compile time: …`.
  - **Only names are kept.** Each Run calls the loader and runs the module exactly as it
    does without the option (§12.8), and the field is dispatched at run time anyway, so a
    module that changed between Runs is the module that runs; a field it no longer has is
    dispatched as for any record without it — a stdlib row of that name, then UFCS, then
    `undefined method` (§8.7).
  - **A function this unit can see keeps its meaning.** `m.amount` with `fn amount(x)` in
    scope compiles to `amount(m)`, as it always did; an imported field of that name is a
    warning there (`'amount' is also a field of money.Money; this calls the function`),
    which `StrictWarnings` promotes like any other.

**Matching.** A bare record name as an arm pattern (§5.3) asks whether the subject was
built by that declaration. Identity belongs to the **declaration**, not to the name: two
`record Money(…)` statements are two shapes. Equality against the constructor is the only
other reading, and it could never fire — a dict is not a function — so nothing is taken
away.

**Two questions, and which one each spelling asks.** `type(m)` and `is(m, "Money")` ask by
**name** and can never disagree: `m.is("Money")` is `type(m) == "Money"`, whatever else the
program declared. A `match` arm asks by **identity**, because only there is the constructor
itself in hand. So where one name is declared twice, `type` and `is` call both shapes
`"Money"` and the arm tells them apart — which is the most either spelling can honestly do,
a type name being a string. `is` with a name no `record` in the Run used is still an
argument error, so a misremembered shape fails loudly rather than never matching.

**What the label is not.** It is not content. Equality (§7.4), `hash` (§7.6), `json`,
`keys`, `str` and iteration all see a plain dict, so a record and a hand-written dict with
the same entries are the same value. What propagates it is the copy a record makes of
itself — `dup` and `merge` — because "the same shape with one field changed" is the
`with`-update the shape exists for. `filter`, `map`, `invert` and every other row that
builds a *different* dict drop it, because what they hand back need not have the fields.

**Mutability.** A record is an ordinary dict: `m["amount"] = 2` writes it in place and the
label survives. There is no second model of change and no frozen value (I4 stands: `[ … ]`
gains no third meaning, and neither does `{ … }`).

**Writing a field.** `m.amount = 2` is that write spelled the way the field is read, and so
is every compound form (`m.amount += 1`, `m.n ??= 0`) and a field as a destructuring
target (`p.x, p.y = [1, 2]`). The receiver is evaluated exactly once, and when is what an
index target's is: in an assignment, before the right side (§8.8); in a destructuring,
when its position is written, after the whole right side has been read (§8.15), so
`get().x, y = rhs()` calls `rhs` first. It asks what the read asks, in the same two steps:

* **At compile time** the name must be a field of some `record` declared in the same
  compilation unit, or the program does not compile — `syntax: cannot assign to '.len':
  not a record field (a dict entry is written d["len"] = …)`, with a did-you-mean when a
  field is a near miss. A write has no call reading to fall back on, so a function or a
  stdlib row of the same name changes nothing here.
* **At run time** the receiver must be a record whose own declaration has the field: an
  `int` is a `type` error, a plain dict is a `type` error that names the `d["k"]` spelling,
  and a record of another shape is `type: record Q has no field 'x'; it has y`.

A field write **never adds a key**. A record built by its constructor has every field, so
this only bites where an entry was removed (`m.delete("amount")`), and there it is a `key`
error rather than a write that quietly grows the shape back; adding a key stays
`m["amount"] = v`. The check is made again right before the write, so a right side that
removed the entry does not get it back either. Only the bare spelling is a field:
`m.amount()`, `m.f { … }` and `m?.amount` are calls and cannot be assigned to.

**`a + b` between two labelled dicts is an error.** `+` on dicts is `merge` (§8.3), and
merge keeps the right-hand value of every key both sides have — which between two values of
*one shape* is every key, so `a + b` would be `b`, always and silently. On hand-written
dicts that is a legible answer to a legible question; on two shapes it is never what the
line meant, and the shapes are exactly the values a program adds:

```
record Money(amount, currency = "RUB")
Money(1500) + Money(200)     # type: cannot add Money to Money: '+' merges dicts, so this is
                             # the right-hand value and not a sum; overwrite fields with 'merge'
Money(1500) + {currency: "USD"}   # the with-update, unchanged: one side is a plain dict
m.merge(other)               # still merges two shapes: it was asked to
```

The rule reads off the label alone — **both** sides labelled — so nothing about a plain dict
changes, and a shape with an addition of its own names it in the message (a `Decimal` says
`decimal.plus`, §12.15).

**And what a record is not**: a class. There is no inheritance, no method table on the
type, no `method_missing`, no `self`. Functions over a shape stay free functions and are
reached both ways (D18), which is what keeps one namespace and one spelling per thing.

### 7.9 Enums

```
enum Shape {
  Circle(r)
  Rect(w, h = w)
  Empty
}

fn area(s) {
  match s {
    Circle -> 3.14159 * s.r ** 2
    Rect   -> s.w * s.h
    Empty  -> 0
  }
}
```

An enum is a closed set of record shapes under one name, and nothing else is added: **a
variant is a record** in every respect of §7.8. `Circle(2)` is a labelled dict, `type(c)` is
`"Circle"`, `c.r` reads the field, and JSON, equality, hashing, `dup` and `merge` are what
they are for any record. A variant with no field list is a record with no fields: `Empty`
names its constructor and `Empty()` builds `{}` with the label — a constructor rather than
a value, so that "a variant is a record" has no exception.

**The declaration.** `enum Name { Variant, … }` is a statement (§4); variants are separated
by commas or line breaks. Each variant binds its constructor in the enclosing scope exactly
as a `record` statement would, so variant names must not collide with other names there, and
a top-level enum hoists with all of its variants (§8.2). An enum with no variants, a variant
named twice or named like the enum, and a variant field list with `*rest` or a repeated
field are syntax errors. `Name` is bound to the enum itself, which is constant like every
declared name (§8.17).

**The enum's name.** `Shape` is a value usable in three places, and called in none:

* `x.is("Shape")` is true for a value of any of its variants, and false for anything else;
  like every `is` it answers by name (§7.8).
* `Shape` as a `match` arm (§5.3) matches a value of any of its variants — by identity, as a
  record arm does.
* `Shape.variants` is a new array of the variant names, in declaration order. The enum
  answers it ahead of a function named `variants` (`variants(Shape)` still calls that
  function); on any other receiver `.variants` is what it would be with no enum in sight.

It is a function value only so that no tenth kind is needed (§7.1): `type(Shape)` is
`"function"`, it prints as `#<enum Shape>`, and calling it is `type: Shape is an enum, not a
constructor: build one of its variants (Circle, Rect, Empty)`. A module may `export enum …`,
which exports the enum and every variant. `shapes.Shape` reads the member rather than
calling it, since an enum cannot be called; `shapes.Shape()` is the same expression, as
`x.f` and `x.f()` always are (§8.7), so it reads the member too. Given arguments, it is a
call, and refused as above.

**The checked `match`.** A `match` *with a subject* and *without `else`*, whose every arm
pattern is a variant of one enum — bare (`Circle`) or a record shape (`Circle {r}`, §8.15),
with or without an `if` guard — or that enum's own name, is checked at compile time. Each
variant must be named by an arm that **matches every value of that variant**, and only two
arm shapes can promise that: the bare variant with no guard, and the enum's name with no
guard, which covers every variant. A record shape never counts — a variant is a mutable dict,
`c.delete("r")` keeps the label, and a missing key does not match — and a guarded arm never
counts, since its guard may be false. A variant left uncovered is a syntax error at the
`match`:

```
t.mzs:7:3: syntax: match over Shape does not cover Empty: add an arm, or 'else ->' to say the rest is deliberate
```

The rule is syntactic and reads only the arms. A match with an `else`, with a literal, `in`,
`if`, array or plain dict arm, with variants of two enums, with a plain record, without a
subject, or naming a variant or enum through a binding the compile pass cannot pin down — a
local that shadows the name (an arm's guard that binds it included, since the arms after it
see what it bound), or a name another declaration in its scope replaces (a second enum, a
`record` or a `fn` of that name) — is the ordinary match of §5.2. So is one where a
variant's name does not reach that variant where the match stands, since no arm could name
it.

At run time, a checked match that no arm takes raises instead of yielding `nil`: its arms
claimed to be every variant, so there is no honest value to return. The error is a `type`
error at the `match`, naming what came in — `type: match over Shape got string`, or `type:
match over Shape got Color.Red` for a variant of another enum.

**JSON.** A variant serialises as its fields, like any record; the label is not content
(§7.8). Reading one back needs a tag the program chooses (`{kind: "circle", r: 2}`), and
dict patterns (§8.15) are how it is read.

---

## 8. Evaluation semantics

### 8.1 Program result

Evaluating a `Program` evaluates its statements in order; the program's value is the value of
the **last statement executed**. An empty program evaluates to `nil`. A `return` at top level
ends the program with that value.

### 8.2 Scopes and environments

* One `Env` per closure invocation. `Env` chains to its parent.
* **Every `{ … }` is a closure, so every `{ … }` is a scope** (D2). A variable first created
  inside an `if`, `while`, `for` or `match` body is not visible after it.
* `=` assigns to an existing binding found anywhere in the chain; if none exists it
  **creates** the binding in the current scope. So `x = 0; if c { x = 1 }; x` sees the
  assignment, while `if c { y = 1 }; y` is `undefined variable 'y'`.
* `:=` always **creates or shadows** a binding in the current scope.
* `$name` never resolves through the chain: it reads and writes the **globals table** of the
  interpreter run (§10).
* Top-level `fn`, `record` and `enum` declarations are hoisted: they are bound before the
  first statement runs, so `f(1,2)` may appear above `fn f(a, b) { … }` and `Money(1500)`
  above `record Money(amount, currency)` (§7.8); an enum's name and every variant are bound
  together (§7.9). A declaration `export` wraps is **not** — for
  either keyword — because it is the `export` statement that stands at the top level, and
  that one binds where it is written like any other statement (§12.8).

### 8.3 Arithmetic

| Expr | Rule |
|---|---|
| `Int op Int` | Int arithmetic; `+ - *` promote to Float on overflow; `/` truncates toward zero; `%` takes the sign of the **divisor**, i.e. `-7 % 3 == 2`, and its partner quotient is the floored `div` (§12.5) |
| any Float | Float arithmetic |
| `x / 0` (Int) | error `divided by 0` |
| `x / 0.0` | `±Inf` / `NaN` (IEEE, no error) |
| `Str + Str` | concatenation |
| `Arr + Arr` | new array, concatenation |
| `Dict + Dict` | new dict, right side wins — **unless both carry a record label**, which is an error (§7.8) |
| `Str * Int` | repetition (`"ab" * 3`) |
| `Arr * Int` | repetition |
| `Str % (Arr\|Value)` | `format` (§12.7) |
| `Arr - Arr` | set difference (order preserved) |
| `Str + Number`, `Number + Str` | **error** `cannot add int to string` — convert explicitly (§9.1) |
| `**` | Int**Int→Int (negative exponent → Float); otherwise Float |
| unary `-` | Int/Float only; error otherwise |

### 8.4 Match operators

Let `R` be a regex and `S` a string.

| Expr | Result |
|---|---|
| `S ~ R`, `R ~ S` | `true` if the pattern matches, else `false` |
| `S !~ R`, `R !~ S` | `!(S ~ R)` |
| `S.index(R)` | Int **rune** index of the first match, or `nil` |
| `S.captures(R)` | `nil`, or an Array whose element 0 is the whole match and 1..n the groups |
| `S.matches(R)` | every match; with groups, an array of group-arrays |
| `S == R` | **compile error** when either side is a regex literal (D5, §6.3) |

A `captures` result is an ordinary Array — every array method, `json`, `==` and `dup` treat
it as one — except that it additionally carries the pattern's group names, so a named group
is reachable as `m["name"]`. This is the **only** value for which a string subscript on an
Array is legal; `[1,2]["k"]` remains `array index must be an int, got string` (§8.8).

`~` with a non-string, non-regex operand is an error; there is no `str` coercion.
`nil ~ R` is `false`. Matching sets no side-channel variables (`$~`, `$1` do not exist).

### 8.5 Logical operators

`&&` returns the left operand if it is falsy, else the right operand. `||` returns the left
operand if it is truthy, else the right operand. `??` returns the left operand unless it is
`nil`, in which case it returns the right one — note that `false ?? x` is `false` while
`false || x` is `x`. All three short-circuit. `!` always returns a Bool.

`a ||= b` assigns only if `a` is currently falsy; `a &&= b` only if it is truthy; `a ??= b`
only if it is `nil`. In each case the right side is not evaluated otherwise. An undefined
local on the left of `||=`/`??=` is treated as `nil`, not as an error.

**`in`** asks the right operand whether it holds the left one, and always returns a Bool:

```
if code in 200..<300 { … }
if name in ["да", "yes"] { … }
if "key" in order { … }             # a dict answers about its keys
if "вет" in "привет" { … }          # a string about its substrings
ready = flag in allowed             # an ordinary value, like any other expression
```

It is the `in` of a `match` arm written infix (§5.3) and it is answered the same way — by
dispatching `has` on the right operand — so `x in xs` and `xs.has(x)` are one operation
under two spellings, and a kind that grows a `has` row grows `in` with it (I6, D18). A
right operand of a kind that answers membership nowhere is an error naming `in`, not the
`has` the source never wrote.

Both operands are evaluated, left first; `in` does not short-circuit and there is no `not
in` — the negation is `!(x in xs)`.

### 8.6 Ranges

`a..b` (inclusive) and `a..<b` (exclusive) over Int endpoints produce a lazy `Range`, an
Array-like iterable exposing `each`, `map`, `filter`, `array`, `has`, `first`, `last`, `len`,
`sum`, `min`, `max`, `step`, `each_slice`, `reverse`, `reduce`. String ranges are not
supported. A descending range (`5..1`) is empty. A Range is materialised to an Array whenever
an array-only method is called; materialising a range longer than `Options.MaxCollection`
(default 1e6) is an error.

Both bounds are required, except as the whole index of `x[…]` (§8.8): there is no endless
range value, and the lazy, possibly endless iterable is `seq` (§12.14).

### 8.7 Calls

Argument evaluation is strictly **left to right**.

**Named arguments.** An argument written `name = value` binds the callee's parameter of
that name instead of the next free position. **Named arguments come last** — every
positional argument precedes every named one — and that single rule is what the rest of
this section is made of:

```
fn area(w, h = 2, unit = "cm") { "${w * h} ${unit}²" }

area(3)                    # "6 cm²"
area(3, 5)                 # "15 cm²"
area(3, unit = "m")        # "6 m²"      — the defaulted `h` is skipped, not shifted
area(h = 5, w = 3)         # "15 cm²"    — every argument may be named, in any order
```

The rules, and where each is caught:

| Rule | Diagnosed |
|---|---|
| Named arguments follow every positional one | parse time (§5.6) |
| A name is given at most once | parse time (§5.6) |
| The name must be a parameter of the callee | run time, `has no parameter named 'z'` |
| A parameter filled by position may not also be named | run time, `got two values for parameter 'a'` |
| A `*rest` parameter collects positions and cannot be named | run time |
| A parameter no rule reached is the arity error, by name | run time |
| A parameter given twice through `**` is an error, never last-wins | run time (§8.16) |
| An argument must meet its parameter's contract, if it has one | run time, at the argument |

A default is an ordinary expression evaluated **at each call**, never once when the
declaration is read, so `fn f(xs = [])` hands out a fresh array every time rather than one
array that accumulates. Binding runs in declaration order, so a default may also read a
parameter bound before it — by position or by name alike: `fn f(a = 1, b = a * 2)` called
as `f(a = 5)` gives `b` the value 10.

**Parameter contracts (RFC 0010).** A parameter may name the kind it accepts, `fn
pay(amount: int, to: string)`, and the call checks it as the parameter is bound. This is a
run-time check at the door of the function, not a type system: nothing is inferred and
nothing is checked after the call starts.

* **The names** are those `is` accepts (§7.2) except `nil`, which a trailing `?` stands for: `int`, `float`, `string`, `bool`,
  `array`, `dict`, `regex`, `function`, `range`, `seq`, `time`, `task`, `number` (an int
  or a float), or the name of a record, a variant or an enum declared in the run. They are
  the `type()` spellings, so it is `function`, not `fn`. A trailing `?` also admits nil:
  `to: string?`. `array` takes a range, as `is("array")` does.
* **When.** Parameter by parameter, in declaration order: a contract is checked right after
  its parameter receives its argument, its named argument or its default, and before the
  next parameter's default runs. So `fn f(x: int, y = x + 1)` called as `f("a")` fails on
  `x`, not inside `y`'s default. A default is checked like an argument. On `*rest: int`
  every collected element is checked; when none is collected the name is still resolved,
  so an unknown one is an error at the call. A closure that a library function calls with fewer
  values than it has parameters gets nil for the rest (§7.7), and that nil is checked too.
* **No coercion.** `"5"` where an `int` is expected is an error, never a conversion (§9.1).
  A host value from the flow storage is a string (D8; an embedder may bind values of any
  kind), so `pay($amount)` on one is caught here, where `pay($amount.int)` was meant.
* **The error** is an `argument` error positioned at the argument that broke the contract —
  the receiver, for a UFCS call, and the written value of a `name = value`. It is at the
  call when the value has no argument of its own that the source shows: a default, an
  entry of a `**` spread, a value from a `*` splat or any positional argument after one, a
  call made by a library function, and a call through a module (`m.f(x)`), named argument
  or not. It names the function, the parameter, what was expected and what arrived — for a
  string, int, float or bool its `inspect` form cut to 24 runes, for anything else its type
  only:

```
-e:1:37: argument: pay: 'amount' expects int, got string ("1500")
  fn pay(amount: int) { amount }; pay("1500")
                                      ^
```

A name that is neither a kind nor a shape declared in the run is reported the same way, at
the call that reached it: `f: 'x' expects "integer", which is not a kind or a record or
enum declared in this run`. Return contracts, generics, unions other than `number` and `?`,
and structural dict types are deliberately absent: a contract that cannot be checked is a
comment.

Only a script function has parameter names. A builtin, a host function and a stdlib method
take their arguments by position, so a name there is an error rather than a guess — which
is also what makes `xs.map(f = …)` say something useful instead of binding nothing.

`f(a: 1)` is **not** a call form: `:` builds a dict, and a dict argument is written
`f({a: 1})` (§3.11, §5.6). Nor is `f(x = 5)` an assignment any more — write `f((x = 5))`
when the assignment is the point.

**Order.** Left to right across both halves: positional arguments first, then named ones,
which *is* source order because a positional argument may not follow a named one. A
trailing closure is an ordinary last argument (§4.2) and is evaluated — that is,
constructed as a `KFunc` — in that same order.

That last rule is why a trailing closure may not be combined with a named argument at all.
The closure is positional and is written *after* the parentheses, so "a trailing closure
is the last argument" and "a positional argument may not follow a named one" would name
different parameters and the call would have no single reading. It is refused instead
(§5.6), and both unambiguous spellings stay available:

```
fn retry(times = 1, body) { … }

retry(3) { … }                  # every argument by position, closure included
retry(times = 3, body = { … })  # every argument by name
retry(times = 3) { … }          # ERROR: a trailing closure cannot follow a named argument
```

Dispatch for `recv.name(args)` is UFCS (§4.3), resolved at compile time (§6.3) where the
answer is static and at run time where it depends on a value:

1. a field of that name, when `recv` is a record that has one (§7.8);
2. a function the program can see under that name — a binding in lexical scope holding a
   function, or else a host function — → `name(recv, args…)`;
3. the stdlib method table for `recv`'s kind (§12) — an exact name match;
4. a builtin of that name (§12.1) → `name(recv, args…)`;
5. otherwise `undefined method 'name' for string`, with a did-you-mean suggestion.

So a program that writes `fn len(x) { … }` has replaced `len` in both spellings, and the
stdlib row is not reachable under that name from where the function is visible — the
ordinary consequence of shadowing, and the reason to choose another name.

A Dict never dispatches `.` to its own keys: dict values are read with `[]`, `.get` or
`.dig`, never with `.`. This keeps UFCS unambiguous.

`?.` short-circuits: if `recv` is `nil` the whole postfix chain is `nil` and the arguments are
**not** evaluated.

Calling a non-function (`5(…)`) is `not a function: int`.

### 8.8 Indexing

| Receiver | `x[i]` | `x[i] = v` | `x[i, n]` | `x[a..b]` |
|---|---|---|---|---|
| String | rune at `i` as a 1-rune String; negative `i` counts from the end; out of range → `nil` | error (immutable) | substring of `n` runes | substring |
| Array | element; negative from end; out of range → `nil` | sets, extending with `nil`s if needed | sub-array | sub-array |
| Range | element, as for an Array | error | sub-array | sub-array |
| Dict | value for key, `nil` if absent | sets (inserting at the end if new) | error | `nil`: a range is never a key |
| Regex | error | error | error | error |
| nil | error `cannot index nil` | error | — | error |

**A range index** `x[a..b]` or `x[a..<b]` selects a slice. Each bound is resolved against
the length first — a negative bound counts from the end, as a negative scalar index does —
and only then is the slice taken, so `xs[0..-1]` is the whole array and `xs[..<-1]` all
but the last element. A bound past either end clamps; a selection that is empty is `""` or
`[]`, never `nil` or an error. As the whole index, a range may leave one bound out
(RFC 0006): `x[a..]` runs from `a` through the last element, and `x[..b]` and `x[..<b]`
start at the first. An open range indexes only a String, an Array or a Range; on any other
receiver it is an error, a dict included. `x[a..<]` is refused, since with no bound there
is nothing to exclude, and so is an open range anywhere but the whole index of a read,
`x[a..] = v` included.

`x[i] += 1` works: the target is evaluated once. An ordinary assignment evaluates the
receiver, then the index, then the value, so `xs[i()] = v()` calls `i` before `v`; a
destructuring assignment evaluates its right side first (§8.15). A record's field is also
written `m.f = v` (§7.8), which is `m["f"] = v` except that it never adds a key.

Indexing `nil` is an error rather than `nil`, because a silently-nil chain hides the real
failure. Use `?.get(k)` for one nil-safe step or `.dig(k1, k2, …)` for a nil-safe path — the
latter is the idiom for digging through parsed JSON (§16.1 rows 38–39).

### 8.9 Closures and `it`

A closure literal with no parameter list implicitly declares one parameter named `it`
(§4.1). These are equivalent, and the first is the one-liner form:

```
xs.map { it * 2 }
xs.map { (x) -> x * 2 }
xs.map(double)              # where double = { (x) -> x * 2 }
```

`it` is an ordinary local inside the closure and is shadowed by an explicit parameter.

### 8.10 `return`, `break`, `next`

* `return v` unwinds to the nearest enclosing **named function** (`fn`). Inside a closure
  literal, `return` returns from the function that lexically encloses it; at top level it
  ends the program.
* `next v` ends the current closure invocation or loop iteration with value `v`.
* `break v` ends the nearest enclosing loop **or** the call the closure was passed to, so
  `xs.each { break 1 }` evaluates to `1`.
* A `while` or `for` may carry a **label**, glued to its keyword (§3.4): `for@rows r in grid
  { … }`. `break@rows v` ends that loop with value `v`, and `next@rows v` starts its next
  iteration, abandoning every loop inside it; each `ensure` on the way runs (§8.11), and no
  `try` catches either. An unlabelled `break` or `next` keeps meaning the nearest loop.

  ```
  for@rows r in [[1, 2], [3, 0]] { for c in r { break@rows c if c == 0 } }   # => 0
  ```

  A label is in force in its loop's body — not in the `while` condition or the `for`
  iterable — and is resolved by the compile pass, so each misuse is a `syntax` error before
  the program runs:

  | Written | Error |
  |---|---|
  | `break@x` with no enclosing loop labelled `@x` | `no enclosing loop is labelled '@x'` |
  | a loop labelled `@x` inside another the same function labels `@x` | `label '@x' is already in use at 1:4` |
  | `break@x` inside a closure, a `fn` or a parameter default, for a loop outside it | `'@x' labels a loop outside this function; a closure or 'fn' cannot break it` (for `next`: `… cannot start its next iteration`) |

  A label does not cross a function boundary, for the reason an unlabelled `break` ends the
  call instead: a closure runs whenever its callee calls it, perhaps after the loop is over.
  Inside a closure the outer label is out of reach, so the closure may label a loop of its
  own the same way. `if`, `match`, `try` and loop bodies are transparent. A label no `break`
  or `next` names draws the warning `label '@x' is never used` (`unused-label`, §17). The
  `while` modifier takes no label: it has no body for one to name.
* All three are implemented as sentinel control values returned up the eval chain (a `ctrl`
  field on the evaluator or a typed error), **never** as Go panics, so cost stays predictable
  and the step budget stays accurate.

### 8.11 Errors, `raise`, `try`, `ensure`

* Runtime errors (undefined method, type error, division by zero, index type errors, budget
  exhaustion) and a `raise` are the same kind of value.
* `try X else Y` evaluates `Y` if `X` raises. `try X else (e) -> Y` additionally binds `e` to
  a Dict while `Y` is evaluated, with these keys in this order: `message`, `kind`, `file`
  (the program or module the error was raised in: `"-e"`, `"cart.mzs"`), `line`, `col` (in
  runes, as diagnostics count), `stack`, and `data` when the error carries a payload.
* `try` catches **script errors only**. It does **not** catch timeout, step-budget,
  depth-limit, context cancellation or `exit` (§12.1); those propagate to the host.
* Errors carry the script name, line, column and a short call stack.

**The stack.** `e["stack"]` is an array of `{fn, file, line, col}`, innermost first, and
`[]` for an error raised at the top level. Each entry is a **call site**: function `fn` was
called from `file:line:col`. The error's own position is where it failed, so no entry
repeats it — in `fn f() { 1 / 0 }; f()` the one entry is the `f()` on the last line, and the
`raise` (or `xs.fetch`, or the call with the wrong arity) whose call *is* the failure is not
an entry of its own. A closure literal is `"{}"`; a stdlib row that called back into the
script (`map`, `each`) is an entry under its own name, because the path went through it. A
function exported by a module records the module as its file wherever it is called from:
its errors are positioned in the module, and the entry for the call names the caller's
file. The stack is the one the Go API reports (§13.5), and how long it may grow is
`MaxDepth`'s business, not a promise of this one (§21.2). Limit errors carry a stack too,
and are positioned at the statement that ran out — the loop, the literal — rather than at
the program's start.

```
fn inner() { raise("boom") }
fn outer() { inner() }
try outer() else (e) { e["stack"].map { "${it["fn"]} ${it["line"]}:${it["col"]}" } }
# => ["inner 2:14", "outer 3:5"]
```

**The braced form.** `try` and `else` take either an expression or a block; `ensure`
takes a block and nothing else, since its value is discarded either way:

```
try { a; b } else { "-" }
try { a } else (e) { e["message"] }         # before a brace the binder needs no arrow
try { take() } ensure { release() }
try { … } else { … } ensure { … }
```

A block is a body and not a value: it holds statements, its value is its last statement
(§8.1), and its braces are a scope like every other pair (§8.2) — a name first bound inside
one does not outlive it, which is the only difference from the `try (a; b)` grouping that
predates it. §3.12 is unaffected and runs first, so `try {a: 1} else 0` and `try {} else 0`
are the dict operands they always were. A braced clause may not open a header, where the
brace is already the body's (§3.11): write `if (try { … } else { … }) { … }`.

**`ensure`.** The clause runs on every way out of the `try` that leaves the Run alive:

| Leaving by | `ensure` runs | Then |
|---|---|---|
| the body's value | yes | the value is the body's; the `ensure`'s own value is discarded |
| a caught error | yes, after the `else` | the value is the `else`'s |
| an uncaught error (no `else`, or an error the `else` re-raised) | yes | the error keeps unwinding |
| `return`, `break`, `next` out of the body | yes | the signal keeps travelling |
| a limit, a cancellation, `exit` | **no** | the Run is over |

`ensure` does not catch: `try { … } ensure { … }` with no `else` releases and lets the
failure through. Nor does it survive what `try` cannot catch — a timeout, the step budget,
the depth limit, a cancelled context and `exit` end the Run, and running script code after
that is exactly what the limit forbids (§14.1). An `ensure` that leaves by any way of its
own — a raise, a `return`, a `break` — replaces whatever was pending: a release that itself
broke is not something to swallow, and a release that decides where control goes has said
so last.
`e` is not in scope in an `ensure`; the binder belongs to the `else`.

**Kinds.** Every error carries a `kind` from the closed list of §13.5 —
`syntax`, `name`, `type`, `argument`, `index`, `key`, `zero-division`, `regex`, `json`,
`decimal`, `csv`, `http`, `io`, `timeout`, `canceled`, `raise`, `limit`, `exit`, `internal` —
stamped where the failure is born, so a
handler decides on a value rather than on the wording of a message:

```
try f() else (e) {
  match e["kind"] {
    "json" -> "bad payload"
    "io"   -> "no file"
    else   -> raise(e)
  }
}
```

**`raise`.** `raise("msg")` raises with kind `raise`. `raise("msg", kind)` names the kind
instead; a script may invent any name — `"user"`, `"billing"` — except the four the runtime
keeps for itself, `syntax`, `limit`, `exit` and `internal`, each of which is a claim only
the runtime can make truthfully (§13.5). Raising one of those, or an empty kind, is an
`argument` error.

`raise(dict)` reads three keys — `message`, `kind` and `data` — and is the spelling for an
error with a payload:

```
raise({message: "insufficient funds", kind: "billing", data: {short_by: 30}})
```

A dict that names neither a `kind` nor a `data` key is a payload and is carried whole as
`data`, with its JSON as the message: `raise({code: "limit", id: o})` means what it always
did.

**Re-raising.** `raise(e)`, where `e` is the dict an `else (e)` bound, keeps the file, line
and call stack of the *original* failure — the arm that does not know what to do passes the
error on, and the diagnostic still names the line that broke rather than the handler that
declined it. `message`, `kind` and `data` are read from the dict as it stands, so editing it
before re-raising works. A dict built by hand has no such origin and is positioned at the
`raise`, like any other value.

### 8.12 String interpolation

`"$name"` reads the global `$name`; `"${e}"` evaluates `e` (§3.7). Both convert the result
with `str` (§12.7): `nil` → `""`, Bool → `"true"`/`"false"`, Int → decimal, Float → shortest
round-trip decimal (never an exponent for |x| < 1e21, so `1.5` → `"1.5"` and `2.0` → `"2.0"`),
String → itself, Array/Dict → JSON, Regex → `/src/flags`, Func → `#<fn name>`.

This is the only place where a conversion is implicit.

### 8.13 Determinism

Given the same source, same `$vars`, same host functions and the same `Options`, evaluation
is deterministic. Dict iteration is insertion-ordered. No hash-order dependence anywhere.
`rand`/`now`/`uuid` are only available when the host installs them (§14.3). A program that
starts tasks (§8.14) orders their interleaving no further than that section says.

### 8.14 `async fn` and tasks (D19)

```
async fn fetch(u) { http.get(u)["body"] }

a = fetch(u1)          # started; the request is on its way
b = fetch(u2)          # started too, alongside the first
[a.await, b.await]     # …and this is where they are read
```

Calling an `async fn` **starts a task** and returns it; it never runs the body to a value
the way `fn` does. A task is an opaque value (`type(t) == "task"`) that answers exactly four
names — `await`, `done`, `timeout` and `cancel` (§12.12); by UFCS each is also a prefix call,
`await(t)` and the rest (D18), and every other name is `undefined method 'x' for task`.

`async` is positional, not a keyword (§3.5), and it is legal in exactly one place: directly
before a `fn`. Before a named one it is a declaration, and `export async fn f(…)` is that
declaration exported (§12.8); before an anonymous one it is a value, `f = async fn(u) { … }`
(§4.1), and calling it starts a task exactly as calling the named form does. There is no
`async` closure literal: `{ … }` is a closure and stays one.

**The body.** It is an ordinary function body: same scope rules, same frame, same hoisting,
same arity checks, and `return` ends it with a value. Default arguments are evaluated by the
*caller*, before the task starts, because they are the caller's code.

**One evaluator at a time.** A task is a goroutine, and a Run holds one lock that whichever
goroutine is evaluating must hold. A task releases it at exactly three points:

1. at `await` — and at `t.timeout`, `tasks.all`, `tasks.race` and `sleep` (§12.12), which
   are the same wait with a different thing to wait for;
2. inside a blocking host call — `http.get`/`post`/`request` are the ones in the box
   (§12.11), and `Ctx.Blocking` is how a host adds its own;
3. when it finishes.

So two tasks never touch one Array, one Dict or one `$var` at the same time: **a script
cannot write a data race**, and mzs values need no locks. What overlaps is the waiting, which
is the point — N slow requests in N tasks cost about one of them.

Nothing is preemptive: a task that only computes runs to its end once it holds the lock.
Which *runnable* task takes over at a release point is unspecified, so two tasks that both
`println` may print in either order. Code outside a task is as ordered as it ever was.

**Waiting.** `await` is one task; `tasks.all` and `tasks.race` are several, and `sleep` is
none (§12.1, §12.12). All four release the interpreter exactly as `await` does, which is what
makes them useful rather than merely present: five tasks each sleeping a second cost about a
second, and a poll loop that sleeps between attempts does not stop the requests that are
already on the wire. `t.timeout(d)` bounds a wait without ending the task; `t.cancel` ends
the task.

**Limits.** One Run, one budget: the steps a task spends are the Run's steps and the
deadline is the Run's deadline (§14.1). Waiting honours both, so a task awaiting one that can
never finish — a cycle, or a task the host cancelled — ends on the clock rather than never.
`Options.MaxTasks` (default 64) bounds how many tasks of a Run may be unfinished at once;
exceeding it is a limit error at the call, and `MaxTasks: -1` refuses `async` calls outright.

**The end of a Run.** A Run is over when the program *and* its tasks are over: a task that
nobody awaited still runs, because `notify(user)` on the last line is a use, not a mistake.
That waiting is bounded by the same deadline and context; what is still going when they run
out is cancelled and joined. **No goroutine outlives the `Run` that made it** (A5), so
`Result.Globals` is handed back with nothing still writing to it. A failure in a task nobody
awaited is written to `Options.Stderr` — never into the value, never silently.

**Errors.** They surface at the `await`, with the position and the call stack of where they
happened, and are catchable there like any other (`try t.await else …`, §8.11). Limit errors
stay uncatchable wherever they are reached, and the two waits a script can end itself — a
`t.timeout(d)` that ran out and an await of a task it cancelled — are catchable errors of
their own kinds (§12.12). A task that awaits itself is a named error, not a hang.

### 8.15 Destructuring

One shape rule, three places to write it: an assignment, a `match` arm, and the
two-variable `for`.

```
a, b = pair                      # an array of exactly two
[a, b] = pair                    # the same thing, with the brackets written
a, b, c = 1..3                   # a range has positions too
[a, [b, c]] = [1, [2, 3]]        # nesting is recursive
name, price = [item["name"], item["price"]]  # a dict, taken apart by name
d["x"], $y = pair                # an index and a $var are targets like any other
a, b = [b, a]                    # a swap needs no temporary
```

* Only an **Array** or a **Range** has positions. A Dict does not: key order is insertion
  order (D11), not a positional contract, so `a, b = {x: 1, y: 2}` is a type error and
  taking a dict apart is a **dict pattern**, `{x, y} = d` (below), which goes by key.
* The lengths must be **equal**, unless the pattern has a rest element (below). Too few
  values and too many are both run-time errors — never a silent `nil` in the extra name,
  never a silently dropped value:

  | Input | Error |
  |---|---|
  | `a, b = [1, 2, 3]` | `index: destructuring expects 2 values, got 3` |
  | `a, b = [1]` | `index: destructuring expects 2 values, got 1` |
  | `a, b = 1` | `type: cannot destructure int: the right side must be an array` |
* A target is a name, a `$var`, an index, a record's field (§7.8), or a nested pattern;
  anything else is `cannot assign to this expression` at parse time.
* `=` and `:=` mean per position exactly what they mean alone (§8.2): `=` writes the
  nearest existing binding and creates one here when there is none, `:=` always creates
  or shadows here. No compound operator destructures — `a, b += xs` is a diagnostic.
* The value of the expression is the **right side**, as it is for `a = 1`; the positions
  are filled left to right, and the right side is evaluated — and read — exactly once:
  every value the pattern reaches, at every depth, is read before any target is written,
  so a target that writes into the array being taken apart cannot change what a later
  position reads — `xs[1], xs[0] = xs` swaps in place — and a shape that does not fit
  writes nothing at all.
* **A rest element** `*name` takes the positions no other target takes, as a **new array**
  — possibly empty, never a view of the one taken apart. Targets before it read from the
  front and targets after it from the back, so in `a, *mid, z = xs` the `z` is always the
  last element, and the length rule becomes "at least the other targets":

  ```
  head, *tail = [1, 2, 3]          # 1, [2, 3]
  *init, last = [1, 2, 3]          # [1, 2], 3
  a, *mid, z = 1..5                # 1, [2, 3, 4], 5
  h, *t = [1]                      # 1, []
  [a, [b, *c], *d] = [1, [2, 3, 4], 5, 6]   # a nested pattern has its own
  a, *mid, z = [1]                 # index: destructuring expects at least 2 values, got 1
  ```

  One rest per level (`a, *b, *c = xs` is `a pattern takes one rest element` at parse
  time), and it is a name: `*$g` and `*xs[0]` are refused. `*rest = xs` alone has no
  neighbour to be the rest *of* and is a diagnostic naming `rest = xs.array`; the bracketed
  `[*all] = xs` is a copy and is allowed.

**A dict pattern** `{key: target, …}` takes a dict apart by key (RFC 0002). It is the
form JSON wants — the data a program handles is dicts inside arrays inside dicts:

```
{name, age: a} = user            # name = user["name"], a = user["age"]
{"content-type": ct} = headers   # a key that is not a word is a plain string
{data: {reason}} = event         # nesting, by key
[id, {name}] = row               # inside an array pattern, and the other way round
{id, **rest} = user              # rest: a new dict of the entries no key names
```

* `{name}` is `{name: name}`. A key is a word or a plain string — a pattern names the keys
  it takes, so an interpolated key is refused — and each key is named once.
* The right side must be a **Dict**; a record is one. Anything else is a `type` error that
  names its kind: `cannot destructure array with a dict pattern`,
  `cannot destructure nil with a dict pattern`.
* Every key named must be **present**: the array form is strict about length, the dict
  form about presence, and a missing key is the `key` error `fetch` raises —
  `key: destructuring: key not found: "a"`. Keys the pattern does not name are
  **ignored**: a dict pattern is open, because JSON objects grow.
* `**rest`, last in the pattern, binds a **new dict** of the entries no key names, in the
  order the source holds them — possibly empty, never a view, and a plain dict even when
  the source is a record, as `{**p}` is (§8.16).
* A value position is a target exactly as in an array pattern: a name, a `$var`, an index,
  a field or a nested pattern. A literal there is `a destructuring target binds …` at parse time —
  comparing is what a `match` arm is for — and `{} = d` binds nothing and is refused.
* Every value is read before the first is written, as in an array pattern, so
  `{a: d["b"], b: x} = d` reads `"b"` as it was.

The bare `a, b = …` form is a **statement**, not an expression: a comma at bracket depth
zero means something else inside a call, a collection, a `for` header and a `match` arm.
The bracketed form is an ordinary expression and works anywhere one does.

In a `match` arm the same shape asks a question instead of asserting one (§5.3): a subject
of the wrong kind or the wrong length does not raise, it moves to the next arm. That is
the whole difference between the two sides — `=` says "this is the shape", `match` asks
"is it?".

```
match order {
  [x, [y, z]] -> x + y + z
  [x, y]      -> x + y
  []          -> 0
  else        -> -1
}
```

A rest element in an arm makes the length rule "at least": `["GET", *path] ->` fires on an
array of one or more whose first element is `"GET"` and binds the rest to `path`, and a
bare `*` skips the positions without binding them — `[first, *] -> first`. A bare `*`
anywhere else has nothing to spread and is a compile error.

A dict pattern in an arm fires when the subject is a dict, every key it names is present,
and every value position fits: a bare name binds, a nested pattern recurses, `key: in expr`
fires exactly when `subject[key] in expr` (§8.4), and any other expression compares as an
arm pattern does — so a regex matches. A missing key is **no match**, not an error: an arm
is a question. `**rest` binds the other entries, a bare `**` says nothing about them, and
`{}` fires on any dict.

```
match event {
  {kind: "paid", total: t} if t > 0  -> credit(t)
  {kind: "refund", data: {reason}}   -> log(reason)
  {kind: /^test\./}                  -> nil
  {age: in 18..65}                   -> "adult"      # {age: 18..65} would compare with a range
  else                               -> raise("unknown event")
}
```

**A record shape** `Money {amount, currency: "RUB"}` fires when the subject was built by
that `record` declaration — the question the bare `Money ->` arm asks (§7.8) — and the dict
pattern after the name fits it. The keys are checked against the declaration at compile
time, so a misspelt field is a diagnostic and not an arm that never fires:

```
record Money(amount, currency = "RUB")
match m {
  Money {amount, currency: "EUR"} -> "€${amount}"
  Money {amout} -> …            # syntax: record Money has no field 'amout'; it has amount, currency
  Money {} -> "some money"      # the shape alone
}
```

It stands where a dict pattern does — as an arm, alone in it and with a subject, or nested
in another pattern — but not on the left of `=`, where a record is taken apart as the dict
it is: `{amount} = m`.

`Name {…}` is a record shape only when `Name` resolves to a `record` declaration (they
hoist, §8.2). The shape is asked of the constructor the name holds when the arm runs, as
for the bare `Money ->` arm; when a `record` in a block rebinds a name an enclosing scope
declared, which declaration that is depends on the path taken, so the keys of a pattern
on that name are not checked at compile time and the shape test alone decides. Anything else keeps the reading it always had: `choose {it} ->` is a call with
a trailing closure, compared as any arm pattern is, and a local variable that shadows a
record name is not a record. Only `Name {}` and `Name {x}` read both ways; a shape no
closure has, `f {a, b}`, is a diagnostic when `f` is not a record.

`money.Money {…}` is the same pattern on a record the included module `money` exports,
checked against the fields the compile step read under `Options.CompileIncludes` (§7.8),
and asked of the module's member `Money` when the arm runs — a qualifier that no longer
holds that module has no such member, and the arm does not fire. When the module exports
no record of that name, or was not read, `money.Money {}` and `money.Money {x}` keep the
reading they always had — a method call with a trailing closure — and any other shape is
a diagnostic that says which of the three it was.

A name binds even when one of that spelling is in scope, as in an array pattern; to compare
with a variable's value, parenthesise it — `{k: (limit)}`.

`for k, v in xs` is the same rule with the pattern written in the loop header: every item
must be an array (or range) of exactly two. A Dict iterates as `[key, value]` pairs, which
is why `for k, v in d` reads the way it does; an item that is not a pair is an error, not
a `nil` in `v`.

Either loop variable may be a **pattern** instead of a name, taking each item apart under
the rules of `:=`: `for [id, row] in pairs`, `for {name, age} in users`,
`for k, {total} in by_user`. The names are fresh for each iteration and live in the loop's
scope, as a loop variable does, so a loop pattern holds names, rests and nested patterns
only — a `$var`, an index or a field target is refused. An item of the wrong shape is the error the
same pattern raises on the left of `:=`.

### 8.16 Splat and spread

`*` and `**` take a value apart where a list of values is written (RFC 0001): `*` an array's
elements, `**` a dict's entries. They are prefixes only at the start of an element (§4),
so they never compete with multiplication and power.

```
fn area(w, h = 2, unit = "cm") { "${w * h} ${unit}²" }

dims = [3, 5]
area(*dims)                      # "15 cm²"  — the elements as positions
area(3, **{unit: "m"})           # "6 m²"    — the entries as named arguments
[*dims, 7, *(8..9)]              # [3, 5, 7, 8, 9]
defaults = {unit: "cm", h: 2}
{**defaults, unit: "m"}          # {"unit": "m", "h": 2}
```

**`*` at a call** passes the elements of an Array or a Range as positional arguments where
it stands, so `f(1, *xs, 2)` is `f(1, xs[0], …, 2)`. The callee checks its arity on the
expanded list, with the ordinary message. **`**` at a call** passes each entry of a Dict as
`name = value`; it is part of the named half of the argument list and may stand among the
names in any order. Keys must be strings naming parameters — an unknown one is the ordinary
`has no parameter named '…'` — and a parameter given a value twice, by two spreads or by a
spread and a written `name = …`, is an `argument` error, **never last-wins**. A builtin and a
stdlib row still take no names (§8.7), so `len(**{})` is fine and `len(**{a: 1})` is not.

**`*` in an array literal** puts the elements there: `[*a, x, *b]` concatenates. **`**` in a
dict literal** writes the entries of a Dict where it stands, in its order; a later entry —
written or spread — overwrites an earlier one's value **in the earlier one's place**, as
assigning to an existing key does (D11). The result is a new plain dict: a literal never
carries a record label, so `{**money, amount: 0}` is a dict even when `money` is a record —
unlike `m + {…}` and `dup`, which keep the label, and unlike `a + b` between two records,
which refuses (§7.8).

**Operands.** `*` takes an Array or a Range, materialised under `Options.MaxCollection`; the
limit is checked on what the literal or the call lays out — every position, written or
spread, and every named argument a `**` produces — not on what the source says. A `**`
also charges one step per entry, as `merge` does. A Seq is
refused rather than drained, because it may be endless and the limit that would stop it
cannot be caught: `cannot splat seq: it may be endless; write *s.take(n).array, or
*s.array for one you know ends`. `**` takes a Dict. Anything else is a `type` error that
names the kind and the operator: `cannot splat int; '*' takes an array or a range`,
`cannot splat array as named arguments; '**' takes a dict`, `cannot spread array into a
dict; '**' takes a dict`.

**Order.** Left to right, as every argument list and every literal is (§8.7): an operand is
evaluated once, when its position is reached, and its elements are taken **then** — a later
position that changes the array does not reach back into the spread, so
`a = [1, 2]; [*a, (a[0] = 9)]` is `[1, 2, 9]`.

`**name` as a *parameter* — collecting the named arguments a function did not declare —
does not exist and stays reserved (§20): it would turn every misspelled argument name from a
diagnostic into a silent entry.

### 8.17 `const` bindings

`const` makes a binding that nothing may write again (RFC 0004). It answers the cost of §8.2's
rule that `=` writes the nearest existing binding: a function that meant a local and wrote
the file's variable runs without complaint.

```
const rate = 0.2
const head, *tail = [1, 2, 3]
const {host, port} = {host: "db", port: 5432}
export const limit = 10            # §12.8: every name it binds is exported
```

* `const T = e` evaluates `e` once and binds every name in `T` in the **current scope**, as
  `:=` does. Only `=` spells it: `const x := 1` is a syntax error that names the fix.
* Every write that would reach the binding is a **compile error**, wherever it stands in the
  const's scope, before or after the `const` line: `=`, a compound operator (§8.5), a
  destructuring (§8.15), a `fn` or `record` declaration of the name, an `include` of it, and a
  `:=` of the name in the same scope. A function or closure body written **before** the
  `const` counts too, because it runs later and its `=` then finds the const (§8.2): in
  `fn set() { rate = 2 }; const rate = 1` the error stands at `rate = 2`. A parameter's or a
  field's default is such a body too. So is a const that shadows the binding a body
  resolved to: in `r = 0; fn outer() { fn inner() { r = 2 }; const r = 1; inner() }` the
  body's `=` reaches `outer`'s const once it runs. A body that binds the name first — a
  parameter, a `:=` or a `const` in a scope between, wherever in that scope it stands —
  writes its own and is not refused. The message is the same everywhere:

  ```
  syntax: cannot assign to const 'rate' (declared at 1:7); use ':=' for a new local
  ```
* A const must be the **first** binding of its name in its scope: `x = 1; const x = 2` and
  `fn f() { 1 }; const f = 2` are compile errors, since something already writes that
  binding. It must be the **only** one its own statement makes, too: `const x = (x = 1)` and
  `const y, y = pair` are compile errors.
* A `:=` in an inner scope, or a parameter of the same name, makes a new binding and is
  allowed. That is the spelling the message recommends.
* The binding also carries the flag at run time, and a write that reaches it raises the same
  `syntax` error without the declaration's position. The compile check makes that
  unreachable in the common cases; one it cannot see is a function whose own `:=` of the
  name has not run yet when it calls a body that writes it.
* `const` is about the **binding**, not the value: `const xs = []; xs.push(1)` is legal.
  There is still no frozen value (§7.8).
* It binds **names** only. A `$` name belongs to the host, and an index or a field is a
  write into a value, so `const $x = 1`, `const a, d["k"] = pair` and `const a, m.f = pair`
  are syntax errors. An array pattern is not a target: `const [i] = [7]` already means an
  index write (§3.5), and a nested one is a syntax error too (`const a, [b] = pair`, or
  `const {p: [a]} = d`); positions are bound with the comma form.
* The statement's value is the value bound, as an assignment's is.

A name a named `fn`, a `record` or an `enum` declared is constant as well (RFC 0004), and an
enum's variants with it (§7.9). A write the
compile pass resolves to that binding is a compile error — `=`, a compound operator, a
destructuring, an `include` of the name, or a `:=` of it in the declaration's own scope:
`syntax: cannot assign to function 'f' (declared at 1:4); a declared name is constant, so use
':=' in an inner scope or another name` (`record 'P'` for a record or a variant, `enum 'E'`
for an enum). A `:=` in an inner scope
and a parameter make new bindings and stay legal.

A second `fn` or `record` declaration of the name is not an assignment: it replaces the
first, with the `assign-to-declaration` warning (§17). Writing a definition again is how a
REPL session fixes a function, and the REPL compiles the session's history as one program
(§16). Unlike a `const`, a declaration's binding carries no flag at run time: the compile
pass refuses every write it resolves, and a run-time flag would refuse the hoisted
declaration's own second write (§8.2).

(0.7.0 warned on every such write; 0.8.0 completes the staged change of §21.4.)

---
## 9. One semantics — no modes

There is no strict mode, no compat mode and no `Options.Compat`. There is one lexer, one
grammar, one evaluator and one set of rules (G3). This section records what that costs and
why it is still the right trade.

### 9.1 Host values are strings; conversions are explicit

Values arriving from the bot engine (`$__sent`, `$price`, `$bot_check_attempts`, …) are
**strings**, because that is what the flow storage holds. mzs does not guess:

| Expression | Result |
|---|---|
| `$__sent == "yes"` | string comparison — works as written |
| `$n >= 2` where `$n` is `"3"` | **error** `cannot compare string with int` |
| `$n.int >= 2` | `true` |
| `$n + 1` where `$n` is `"2"` | **error** `cannot add int to string` |
| `$n.int + 1` | `3` |
| `"total: $n"` | `"total: 2"` — `str` conversion is implicit in interpolation only |

`.int` and `.float` never raise: `"".int == 0`, `"12abc".int == 12`, `"abc".int == 0` (§12.7).
This is what makes `$price.int + 1200` safe for an unset `$price`.

The previous draft of this document had a coercion mode that made `$n >= 2` work by guessing.
It was removed because guessing is only ever needed for input written against a different
language, and there is no longer any such input: the stored conditions are migrated once
(§19), and the migration inserts `.int` mechanically wherever a `$var` meets a number.

### 9.2 An unbound `$var` is `nil`

Reading a `$name` the host did not bind yields `nil` — not an error, and not its own source
text. `nil` is falsy, so an unbound variable in a condition means "no match", which is the
behaviour the bot engine wants. Writing `$name = v` inserts into the globals table.

### 9.3 An unresolved bare identifier is an error

`Compile` reports `undefined variable 'x'` for any identifier that is not a local, a
parameter, a declared `fn`, a builtin or a module. There is no bareword-to-string shim: a
plain-text answer template is not a program, and the host must not evaluate it as one. The
`String` entry point of §13.6 returns the literal text when compilation fails, which is
where that behaviour belongs.

A name counts as bound where the code that binds it has run, in evaluation order. An
ordinary assignment's index or field target runs before its value (§8.8), so
`xs[x := 0] = x + 1` reads the `x` the index declares, and the index does not see a name
only the value binds: in `xs[x] = (x = 0)` the index's `x` is undefined, and so is the
body's `x` in `xs[(f = fn() { x }; 0)] = (x = 1)`, as it is in `f = fn() { x }; x = 1`. A
destructuring assignment runs its value first and then its targets in order (§8.15), so a
name its value binds is bound in every target.

---

## 10. `$variables` and host binding

`$name` is a first-class token and AST node (D7). At `Run` time the host passes
`map[string]Value` (or `map[string]string`, auto-lifted). Reads and writes go to that table.

```go
res, err := in.Eval(ctx, `$__sent.lower.trim == "оператор"`, map[string]mzs.Value{
    "$__sent": mzs.Str("  ОПЕРАТОР "),
})
```

Rules:

* `$name` is a **separate namespace** from local variables and is never resolved through the
  scope chain. A local named `sent` and a global named `$sent` are unrelated.
* An unbound `$name` reads as `nil` (§9.2).
* Writing `$name = v` inserts into the globals table; after `Run` the host reads the mutated
  table back via `Result.Globals` (this is how `set_var` blocks get their value).
* Keys may be given with or without the leading `$`; the interpreter normalises to the
  `$`-prefixed form.
* Binding is **per-Run**. Two concurrent dialogues never share globals; `*Program` is
  immutable and shared, `*Env` and the globals table are not.
* Inside a double-quoted string, `$name` interpolates the same global (§3.7). Inside a
  single-quoted string it is literal text.

Values are never parsed, only bound. A value containing spaces, quotes, an apostrophe
(`О'Брайен`), an emoji (`EN 🇬🇧`) or a newline cannot affect the parse, because it never
reaches the parser. There is no textual pre-substitution pass in mzs — the `Translate`
function of earlier drafts is gone, along with the entire class of bugs that
`$__sent.gsub(/'/, '')` was invented to work around.

---
## 11. Regular expressions

### 11.1 Syntax accepted

The full observed corpus subset, which is also the specified surface:

alternation `|`; grouping `( )`, non-capturing `(?: )`, named `(?<name> )`; character
classes `[…]` with ranges, negation, and Unicode contents (`[а-яА-Я]`, `[её]`); escapes
`\d \D \w \W \s \S \b \B \A \z \Z \n \r \t \\ \/ \. …`; Unicode classes `\p{L}`, `\p{Cyrillic}`;
quantifiers `* + ? {n} {n,} {n,m}` and their non-greedy `?` forms; anchors `^ $`;
lookahead `(?= )` `(?! )`; lookbehind `(?<= )` `(?<! )`; backreferences `\1`…`\9`;
inline flags `(?i)`, `(?i: … )`; flags `i m/s x u`.

`^`/`$` are **line** anchors (Ruby semantics), always.

### 11.2 Two backends, one interface

```go
package rx

type Regexp struct { /* opaque */ }
func Compile(pattern, flags string) (*Regexp, error)
func (r *Regexp) FindIndex(s string) (start, end int, ok bool)   // rune indices
func (r *Regexp) Match(s string) bool
func (r *Regexp) FindSubmatch(s string) ([]Group, bool)
func (r *Regexp) FindAll(s string, limit int) [][]Group
func (r *Regexp) Replace(s, repl string, all bool) string
func (r *Regexp) Split(s string, limit int) []string
func (r *Regexp) String() string
type Group struct { Start, End int; Text string; Name string; Ok bool }
```

Backend selection, decided at `Compile` time and fixed thereafter:

* **RE2 backend** (`regexp` from the stdlib) when the pattern contains **no** lookaround,
  **no** backreference, and **no** `\b`/`\B`. The pattern is translated: `(?m)` is always
  prepended (line anchors), `m`→`(?s)`, `i`→`(?i)`, `x` is expanded by stripping whitespace
  and `#`-comments outside classes, `\Z` → `(?:\n?\z)`, `\z`/`\A` pass through.
* **Backtracking backend** (bundled, `internal/rx/bt`) otherwise. It is a straightforward
  recursive matcher over a parsed pattern tree with:
  * **Unicode-aware `\b`**: a boundary between a word rune (`\p{L}`, `\p{N}`, `_`) and a
    non-word rune or a string edge. This is mandatory: `\bменю\b`, `\bеда\b`, `\bмрп\b` all
    ship today and Go's ASCII-only `\b` silently never matches them.
  * a **step budget** (`Options.RegexSteps`, default 200 000) and memoisation of
    `(node, pos)` pairs to bound catastrophic backtracking. Exceeding the budget is an
    error, not a hang: a catchable `regex` error wrapping `ErrRegexLimit` and `ErrBudget`.
    The budget is **per call**, not per match: a `~`, a `replace` with every match it
    makes, a `split`, `matches`, `count` and `index` each spend one. A fresh budget per
    match would let a pattern that scans the rest of the subject at every match —
    `/a(?=[^z]*z|)/` over `"a" * n` — cost O(n²) steps for the price of one.
  * **metering**. The steps a call takes are charged to the Run's `StepBudget`, one
    interpreter step per 16 backtracking steps, as they are taken, so the deadline, the
    context and the step budget of §14.1 interrupt a search in the middle. RE2 cannot be
    interrupted, but its work is linear in the subject and is charged before it runs, one
    step per 64 bytes.
  * case-insensitive matching via `unicode.SimpleFold`, so `И`/`и` fold correctly.

Both backends MUST agree on every pattern in §16.2 (a cross-check test compares the two on
the RE2-safe subset).

### 11.3 Indices

All regex results use **rune** indices, so `index` returns a rune index. This matters
because `"привет".index(/вет/)` must be `3`, not `6`.

### 11.4 Compilation and caching

`RegexLit` nodes compile once at `Compile` time, and cost what the source costs. A pattern
built while a Run runs — `regex(str, flags)`, and `Ctx.Regex` and `Ctx.RegexOf` for a host —
is bounded and paid for:

* a pattern longer than `Options.MaxRegexBytes` (default 4 KiB) is a catchable `regex` error
  wrapping `ErrRegexLimit` and `ErrBudget`, refused before any of it is compiled;
* compiling costs a step per byte of pattern, and the program it compiled to is charged to
  `MaxMemory` (§14.2) — a short pattern that unrolls, `a{1000}`, is charged what it unrolled to;
* the result goes through an LRU cache shared per `*Interp` and guarded by a mutex, bounded
  in entries (`Options.RegexCacheSize`, default 256) and in bytes (8 MiB of the estimate
  above). A pattern whose program is over an eighth of that is compiled and not cached, so
  what one Run compiled cannot pin more than that after it.

A string pattern to `replace`, `split`, `count` and `index` matches literally and is found
with a plain string search: nothing is compiled for it.

### 11.5 The `\\b` gotcha

`main.mzs` line 12 contains **literal double backslashes** (`\\bеда\\b`, verified in hex).
In Ruby and in mzs, `\\b` inside a `/…/` literal matches a backslash followed by `b` — not a
word boundary. mzs does not "fix" this silently. Instead:

* the regex compiler emits a **warning diagnostic** (`Program.Warnings`) for any `\\b`,
  `\\d`, `\\w`, `\\s` inside a regex literal: `"\\\\b" matches a literal backslash; did you
  mean "\\b"? (pattern probably came from a JSON string)`;
* `mzs --check file.mzs` prints warnings; `Options.StrictWarnings` promotes them to errors.

---
## 12. Standard library

Conventions used in the tables:

* Signature notation: `name(arg: type = default) -> type`. `any` is any Value.
* `str` receivers are rune-based. Negative indices count from the end.
* **There are no aliases** (D17). Every operation has exactly one name. A name that used to
  exist under a different spelling produces a did-you-mean diagnostic (§5.6, §19.2).
* Because of UFCS (D18) there is **one namespace**, not a global-function namespace plus a
  per-kind method namespace. Every row below is callable both ways: `len(s)` ≡ `s.len`,
  `json(x)` ≡ `x.json`, `filter(xs, f)` ≡ `xs.filter(f)`. The tables are grouped by the kind
  of the first argument purely for readability.
* Every function raises `wrong argument type` on a type mismatch. There is no coercion (§9.1),
  except where a row explicitly says otherwise.

### 12.1 Core — any first argument

| Name | Signature | Semantics | Example |
|---|---|---|---|
| `print` | `print(*args) -> nil` | writes `str` of each arg to `Options.Stdout`, no separator, no newline | `print(a)` |
| `println` | `println(*args) -> nil` | like `print` but appends `\n` after each arg; `println()` writes one `\n`; an Array arg prints one element per line | `println("hi")` |
| `eprint` | `eprint(*args) -> nil` | `print`, to `Options.Stderr`; a nil `Stderr` discards | `eprint("…")` |
| `eprintln` | `eprintln(*args) -> nil` | `println`, to `Options.Stderr` — the same rules for arrays and for no argument; a nil `Stderr` discards | `eprintln("skipped ${n} rows")` |
| `debug` | `debug(*args) -> any` | writes the `inspect` form + `\n`; returns the first arg | `debug(x)` |
| `input` | `input(prompt: any = nil) -> string \| nil` | writes `str(prompt)` to `Options.Stdout` with no newline, then reads one line of `Options.Stdin` without its terminator (CRLF like LF). The end of the input — and a host that installed no reader — is `nil`, never an error. It is one pull of the reader `io.stdin` and `io.lines` share (§12.13) | `input("Имя: ")` |
| `len` | `len(x) -> int` | rune length of a String, element count of Array/Dict/Range; `nil` → 0 | `s.len > 2` |
| `empty` | `empty(x) -> bool` | `len(x) == 0` | `xs.empty` |
| `type` | `type(x) -> string` | §7.2 names, or the record's name (§7.8) | `type(1) == "int"` |
| `is` | `is(x, name: string) -> bool` | kind test (§7.2), including `"number"` (int or float) and `"task"` — for these two alone, a record or enum of that name declared in this run answers instead; also answers a record name declared in this run (§7.8), and an enum's name for any of its variants (§7.9). An unknown name is an argument error, never `false` | `x.is("array")` |
| `str` | `str(x) -> string` | §12.7 | `str(1) == "1"` |
| `int` | `int(x) -> int` | §12.7, never raises | `"12abc".int == 12` |
| `float` | `float(x) -> float` | §12.7 | `"1.5".float` |
| `bool` | `bool(x) -> bool` | truthiness of `x` | `"".bool == true` |
| `array` | `array(x) -> array` | Array→itself, Range→materialise, Dict→`[[k,v],…]`, nil→`[]`, else `[x]` | `(1..3).array` |
| `dict` | `dict(x) -> dict` | from an Array of `[k,v]` pairs; Dict→itself | `[[1,2]].dict` |
| `json` | `json(x) -> string` | compact JSON, keys in insertion order; under `include json` only the method spelling (§12.8) | `{a: 1}.json` |
| `inspect` | `inspect(x) -> string` | §12.7 | |
| `hash` | `hash(x) -> int` | FNV-1a over the **kind** and the inspect form, stable across runs. It is not the equality of §7.4: the rendered form separates `1` from `1.0` and two dicts built in different orders | |
| `dup` | `dup(x) -> any` | shallow copy for Array/Dict, identity otherwise; a record's label survives the copy (§7.8) | |
| `tap` | `tap(x) { (v) -> … } -> any` | runs the closure, returns `x` | |
| `pipe` | `pipe(x) { (v) -> … } -> any` | runs the closure, returns **its** value | `x.pipe { it * 2 }` |
| `regex` | `regex(pattern: string, flags: string = "") -> regex` | compiles at runtime (cached); at most `MaxRegexBytes` (§11.4) | `regex('\bменю', "i")` |
| `range` | `range(a: int, b: int = nil, step: int = 1) -> array` | half-open: `range(0,3) == [0,1,2]`, `range(3) == [0,1,2]` | `range(3)` |
| `seq` | `seq(x: array \| range \| seq \| fn) -> seq` | the lazy sequence over `x` (§12.14); a function is a generator called with the index, ended by returning `nil` | `(1..1e9).seq`, `seq { (i) -> i * i }` |
| `sum` | `sum(xs: array) -> number` | numeric sum; empty → `0` | `[1,2].sum` |
| `min` / `max` | `(xs: array \| *args) -> any` | by `<=>`; empty → `nil` | `max(1,2,3)` |
| `abs` | `abs(x: number) -> number` | | `(-2).abs` |
| `round` | `round(x: number, digits: int = 0) -> number` | half away from zero; `digits == 0` → Int | `round(1.256, 2)` |
| `ceil` / `floor` | `(x: number, digits: int = 0) -> number` | | `1.2.ceil` |
| `sort` | `sort(xs: array) [{ (a, b) -> int }] -> array` | stable, new array | `xs.sort { (a,b) -> b <=> a }` |
| `format` | `format(fmt: string, *args) -> string` | §12.7 | `format("%.2f", x)` |
| `raise` | `raise(msg: any, kind: string = "raise") -> never` | raises a script error; a dict reads `message`/`kind`/`data`, and the dict an `else (e)` bound re-raises with its original position (§8.11) | `raise("bad")`, `raise("no funds", "billing")` |
| `exit` | `exit(code: int = 0) -> never` | ends the Run with that status; not catchable, and never touches the process (§13.5) | `exit(1)` |
| `assert` | `assert(cond: any, msg: string = "assertion failed") -> nil` | raises when falsy | |
| `defined` | `defined(name) -> bool` | true if the identifier or `$var` is bound (parser-level special form) | `defined($price)` |
| `sleep` | `sleep(d: number) -> nil` | waits `d` **seconds** (`0.25` and `5.minutes` are both durations, §12.15) and answers nil. It hands the interpreter back while it waits, so the tasks of §8.14 run during the pause, and it is spent from the Run's clock rather than added to it: a `sleep(5)` under a one second timeout ends the Run on time (§14.1) | `sleep(0.2)` |
| `rand` | `rand(n: int = 0) -> number` | **only if `Options.Rand` is set**, else `undefined function` | |
| `uuid` | `uuid() -> string` | **only if `Options.Rand` is set** | |
| `now` | `now() -> time` | **only if `Options.Now` is set** | |

**Two streams.** `print`, `println` and `debug` write to `Options.Stdout`; `eprint` and
`eprintln` write to `Options.Stderr`, which is also where compile warnings go. That is the
one rule a filter in a pipeline has — data on stdout, everything else on stderr — so a
warning, a progress line or a "3 rows skipped" summary does not corrupt the data stream. A
nil `Stderr` discards, as it does for warnings: the zero `Options` stay silent (D15). Writes
to one stream keep their order; the order *between* the two streams is the terminal's
business. `debug` stays on stdout.

### 12.2 Strings

| Method | Signature | Semantics | Example |
|---|---|---|---|
| `lower` | `-> string` | Unicode lowercase | `"ПРИВЕТ".lower == "привет"` |
| `upper` | `-> string` | Unicode uppercase | `"да".upper == "ДА"` |
| `capitalize` | `-> string` | first rune upper, rest lower | |
| `swapcase` | `-> string` | | |
| `casefold` | `-> string` | Unicode **full** case folding: the key two texts are equal by when case is not to be looked at. Stronger than `lower` — `ß` folds to `ss`, `ς` and `Σ` both to `σ`, `K` (U+212A) to `k` — and longer than what it folded, so it is a comparison key and not a rendering | `a.casefold == b.casefold` |
| `trim` | `(cutset: string = nil) -> string` | trims Unicode whitespace **and NBSP (U+00A0), U+200B, U+FEFF**. With a cutset it trims the runes in it instead — a set, not a prefix: `"-=a=-".trim("=-")` is `a`. `nil` is whitespace, as with no argument, and `""` trims nothing | `"  ОПЕРАТОР ".lower.trim` |
| `trim_start` / `trim_end` | `(cutset: string = nil) -> string` | one end, as `trim` | |
| `chomp` | `(suffix: string = "\n") -> string` | | |
| `chop` | `-> string` | drops the last rune | |
| `squeeze` | `(set: string = "") -> string` | collapses runs of repeated runes | |
| `len` | `-> int` | rune count | `s.len` |
| `width` | `-> int` | display columns: a CJK ideograph and an emoji are 2, a combining mark and a control character are 0, everything else is 1. What a terminal, a Markdown table and a fixed-width report align by. The unit is the **code point**, as in Unicode's own width property: an emoji sequence joined with U+200D counts each of its emoji, because whether a terminal draws such a sequence as one glyph or two is the terminal's decision and not the text's | `"日本".width == 4` |
| `empty` | `-> bool` | `len == 0` | |
| `blank` | `-> bool` | empty after `trim` | |
| `has` | `(sub: string) -> bool` | substring test | `"hello".has("lo")` |
| `starts_with` | `(*prefixes: string) -> bool` | any prefix matches | `s.starts_with("/")` |
| `ends_with` | `(*suffixes: string) -> bool` | | |
| `index` | `(needle: string \| regex, from: int = 0) -> int \| nil` | rune index | `s.index(/оператор/i)` |
| `last_index` | `(needle) -> int \| nil` | | |
| `count` | `(sub: string \| regex) -> int` | non-overlapping occurrences | |
| `split` | `(sep: string \| regex = " ", limit: int = -1) -> array` | `" "` splits on runs of whitespace; `""` splits into runes | `$__sent.split(":")[1]` |
| `replace` | `(pat: string \| regex, repl: string \| fn) -> string` | replaces **all**; `\1`/`\k<name>` in `repl`; a closure receives the match array **spread** | `s.replace(/'/, "")` |
| `replace_first` | `(pat, repl) -> string` | replaces the first occurrence | |
| `matches` | `(re: regex) -> array` | every match; with groups, an array of group-arrays | `d.matches(/(Mon\|Tue)/).first` |
| `captures` | `(re: regex) -> array \| nil` | element 0 is the whole match, 1..n the groups; named groups also reachable as `m["name"]` | |
| `chars` | `-> array` | one-rune strings | |
| `bytes` | `-> array` | integer byte values; `array.pack_bytes` (§12.3) puts them back | |
| `lines` | `-> array` | split on `\n`, terminator dropped | |
| `reverse` | `-> string` | rune-wise | |
| `first` / `last` | `(n: int = 1) -> string` | first/last `n` runes | |
| `first_and_last` | `-> string` | `first(1) + last(1)` | |
| `take` / `drop` | `(n: int) -> string` | the first `n` runes, or all but them, as on an array; a negative `n` is an argument error | `s.take(2) + s.drop(2) == s` |
| `truncate` | `(width: int, tail: string = "…") -> string` | at most `width` **display columns**, ending in `tail` when anything was cut. The tail counts toward the width, and a tail wider than the width is an argument error. A combining mark stays with its letter | `"日本語テキスト".truncate(7) == "日本語…"` |
| `wrap` | `(width: int) -> array` | words filled into lines of at most `width` display columns. Any whitespace, newlines included, separates two words, so the text is reflowed as one paragraph; a word wider than `width` gets a line of its own and is never split. No empty lines; text with no words gives `[]` | `"the quick brown fox".wrap(10)` |
| `indent` | `(prefix: string) -> string` | `prefix` before every line that has something on it; a line that is empty or only whitespace is left alone, and line endings are kept | `body.indent("    ")` |
| `ljust` / `rjust` / `center` | `(width: int, pad: string = " ") -> string` | pads to `width` **display columns** (`width` above), so a table stays aligned where the data is CJK or emoji. Padding wider than one column stops a column short rather than overrunning, and padding of no width at all is an argument error | `name.ljust(20)` |
| `slice` | `(i: int, n: int = 1) -> string` | same as `s[i, n]` | |
| `ord` | `-> int` | code point of the first rune | |
| `each_char` | `{ (c) -> … } -> string` | iterates, returns the receiver | |
| `%` (operator) | `(*args) -> string` | `"%s-%d" % ["a", 1]` | |

A closure passed to `replace`/`replace_first` receives the match array spread over its
parameters, following the convention of §7.7: `s.replace(/\d+/) { it.int + 1 }` gets the
matched text in `it`, and `s.replace(/(\w)(\w)/) { (m, a, b) -> b + a }` gets the match and
its groups. Passing the array as a single argument instead would make the one-liner form a
type error, which G1 does not allow.

`center` puts the odd column on the right: `"ab".center(7, "-")` is `--ab---`.

Strings are immutable. There are no in-place string operations under any spelling.

### 12.3 Arrays

| Method | Signature | Semantics |
|---|---|---|
| `len` | `-> int` | |
| `empty` | `-> bool` | |
| `count` | `(v) \| { (x) -> … } -> int` | counts equal elements, or matches |
| `first` / `last` | `(n: int = nil) -> any \| array` | element, or first/last `n` |
| `push` | `(*v) -> array` | appends, mutates, returns the receiver |
| `pop` / `shift` | `-> any` | removes and returns; `nil` when empty |
| `unshift` | `(*v) -> array` | prepends |
| `insert` | `(i: int, *v) -> array` | |
| `delete_at` | `(i: int) -> any` | |
| `delete` | `(v: any) -> array` | removes all equal elements |
| `has` | `(v) -> bool` | uses `==` |
| `index` | `(v) \| { (x) -> … } -> int \| nil` | |
| `join` | `(sep: string = "") -> string` | `str` of each element |
| `map` | `{ (x) -> … } -> array` | |
| `each` | `{ (x) -> … } -> array` | returns the receiver |
| `each_with_index` | `{ (x, i) -> … } -> array` | |
| `each_slice` | `(n: int) [{ (chunk) -> … }] -> array` | without a closure returns an array of chunks |
| `each_cons` | `(n: int) -> array` | sliding windows |
| `filter` | `{ (x) -> … } -> array` | |
| `reject` | `{ (x) -> … } -> array` | |
| `find` | `{ (x) -> … } -> any \| nil` | |
| `any` / `all` / `none` | `[{ (x) -> … }] -> bool` | without a closure, tests truthiness |
| `reduce` | `(init: any = nil) { (acc, x) -> … } -> any` | |
| `sum` | `[{ (x) -> … }] -> number` | |
| `min` / `max` | `[{ (x) -> … }] -> any` | |
| `min_by` / `max_by` / `sort_by` / `group_by` / `partition` | `{ (x) -> … } -> …` | |
| `sort` | `[{ (a, b) -> int }] -> array` | stable; the closure returns a `<=>`-style int |
| `reverse` | `-> array` | |
| `uniq` | `[{ (x) -> … }] -> array` | preserves the first occurrence |
| `flatten` | `(depth: int = -1) -> array` | |
| `flat_map` | `{ (x) -> … } -> array` | |
| `dig` | `(*keys) -> any` | nested lookup through Arrays and Dicts, nil-safe at every step |
| `compact` | `-> array` | drops `nil`s |
| `tally` | `-> dict` | element → count |
| `to_set` | `-> dict` | the distinct elements as keys, every value `true`; elements must be hashable (§7.6) |
| `union` | `(*others: array) -> array` | every element of the receiver and of each argument, once each |
| `intersect` | `(*others: array) -> array` | the elements every argument has too, once each |
| `difference` | `(*others: array) -> array` | the elements no argument has, once each |
| `subset` | `(other: array) -> bool` | is every element of the receiver in `other` |
| `seq` | `-> seq` | a lazy view of the receiver (§12.14) |
| `slice` | `(i: int, n: int = 1) -> array` | |
| `take` / `drop` | `(n: int) -> array` | |
| `take_while` / `drop_while` | `{ (x) -> … } -> array` | |
| `zip` | `(*others: array) -> array` | |
| `pack_bytes` | `-> string` | the inverse of String#`bytes`: one element, one byte; each must be an int in `0..255` |
| `concat` | `(other: array) -> array` | mutates |
| `sample` / `shuffle` | `-> any \| array` | require `Options.Rand` |
| `sort_in_place` / `reverse_in_place` | `-> array` | the mutating variants, named so at the call site |
| `mean` | `-> float \| nil` | the arithmetic mean, always a float; `nil` for no elements |
| `median` | `-> number \| nil` | the middle element of the sorted numbers, or the mean of the middle two (a float) for an even count; `nil` for no elements |
| `product` | `[{ (x) -> … }] -> number` | `sum`'s partner; `[]` multiplies to `1` |
| `transpose` | `-> array` | rows to columns; every row an array of one length, or an `argument` error naming the ragged row |
| `rotate` | `(n: int = 1) -> array` | a new array with the first `n` elements moved to the end; negative `n` the other way |
| `chunk_while` | `{ (a, b) -> bool } -> array` | runs of neighbours: `b` joins `a`'s run while the closure says yes |
| `accumulate` | `(init: any = nil) { (acc, x) -> … } -> array` | `reduce` with every step kept: as long as the receiver, last element the `reduce` |
| `bsearch` | `{ (x) -> int } -> int \| nil` | an index in a sorted array: the closure is `x <=> target`, negative before, 0 on a match |

**The four set rows answer with a set**: the first occurrence of each element wins and
nothing repeats. `intersect`, `difference` and `subset` read the receiver and keep its
order; `union` has elements the receiver never had, so it is the receiver's order first and
then each argument's, in the order the arguments were given (§8.13). That is what tells
them from `+` and `-`, which are the *sequence* operations and keep every element they were
given — two operations, two names, which is what D17 asks for:

```
[1, 1, 2] + [2]              # [1, 1, 2, 2]   concatenation
[1, 1, 2].union([2])         # [1, 2]         the set of both
[1, 1, 2] - [2]              # [1, 1]         removal
[1, 1, 2].difference([2])    # [1]            the set of what is left
```

There is no `set` **kind** and no `set` module: a set is a dict whose values are `true`,
which is what a script writes by hand the moment it needs "have I seen this", and `to_set`
is that dict — `xs.to_set.has(x)` is the O(1) form of `xs.has(x)`. The row is not spelled
`set` because `set(k, v)` is the dict row of §12.4, and one name may not mean two things.
Membership in the four rows is `==` (§7.4), so an array of arrays works; `to_set` is the
one that needs hashable elements, because a dict key does.

`pack_bytes` works in bytes, not runes, so it can build a string that is not valid UTF-8 —
the same thing `io.read` of a binary file produces (§12.13). Nothing raises: the rune-based
rows of §12.2 then see U+FFFD where a byte does not decode, and `json` escapes it the same
way. An element that is not an int in `0..255` **is** an error, and it names the index:
a byte silently truncated from 300 to 44 would surface as corruption much later.

**Statistics, reshaping and running folds** (RFC 0016). `mean` exists because `xs.sum /
xs.len` is integer division on ints (D9). `mean` and `median` take numbers only, and an
empty receiver is `nil` rather than an error or `NaN`. `product`, like `sum`, keeps ints
ints until the result overflows. `accumulate` is the running `reduce`, the one Python
calls `itertools.accumulate`: `[1, 2, 3].accumulate { (a, b) -> a + b }` is `[1, 3, 6]`,
and with an initial value the answer still has one element per input. It is not spelled
`scan` because `scan` is Ruby's name for `matches` (§19.2), and that table's names are not
the library's (D17). `bsearch` costs a step per probe, not per element; which index it
answers when several match is unspecified. `avg` and `average` are diagnostics that say
`mean`.

```
[1, 2, 3, 4].mean                                   # 2.5
[[1, 2], [3, 4]].transpose                          # [[1, 3], [2, 4]]
[1, 2, 4, 5, 7].chunk_while { (a, b) -> b == a + 1 } # [[1, 2], [4, 5], [7]]
[1, 3, 5, 7].bsearch { it <=> 5 }                    # 2
```

### 12.4 Dicts

| Method | Signature | Semantics |
|---|---|---|
| `keys` / `values` | `-> array` | insertion order |
| `len` | `-> int` | |
| `empty` | `-> bool` | |
| `has` | `(k) -> bool` | key test |
| `has_val` | `(v) -> bool` | value test |
| `get` | `(k, default: any = nil) -> any` | `nil` (or the default) when absent |
| `fetch` | `(k) -> any` | raises `key` when absent (§13.5) |
| `set` | `(k, v) -> dict` | mutates, returns the receiver; inserts at the end when new |
| `delete` | `(k) -> any` | returns the removed value |
| `merge` | `(*others: dict) -> dict` | new dict, later wins |
| `merge_in_place` | `(*others: dict) -> dict` | mutating |
| `dig` | `(*keys) -> any` | nested lookup, nil-safe |
| `each` | `{ (k, v) -> … } -> dict` | |
| `map` | `{ (k, v) -> … } -> array` | |
| `filter` / `reject` | `{ (k, v) -> … } -> dict` | |
| `find` | `{ (k, v) -> … } -> array \| nil` | the `[k, v]` pair |
| `any` / `all` | `{ (k, v) -> … } -> bool` | |
| `invert` | `-> dict` | |
| `sort_by` | `{ (k, v) -> … } -> array` | |
| `reduce` | `(init: any) { (acc, k, v) -> … } -> any` | `init` is required: a dict has no first element to seed it |
| `count` | `{ (k, v) -> … } -> int` | the entries the closure accepts; `len` is how many there are |
| `none` | `{ (k, v) -> … } -> bool` | `true` for `{}` |
| `sum` | `{ (k, v) -> number } -> number` | `{}` sums to `0` |
| `min_by` / `max_by` | `{ (k, v) -> … } -> array \| nil` | the `[k, v]` pair, the first on a tie; `nil` for `{}` |
| `group_by` | `{ (k, v) -> … } -> dict` | closure value → a dict of the entries that gave it, both in first-seen order |
| `partition` | `{ (k, v) -> … } -> array` | `[accepted, rest]`, two dicts in the receiver's order |
| `map_values` | `{ (v) -> … } -> dict` | the same keys in the same order, each value replaced; **a record stays the record it was** (§7.8) |
| `pick` / `omit` | `(*keys) -> dict` | the entries named, or the rest, in the receiver's order; a named key that is absent is skipped |

**The collection rows arrays have** (RFC 0016). Every row from `reduce` down takes the
key and the value, as `filter` and `each` do, except `map_values`. Its closure takes the
value alone, because the key is not changing. That is also what lets it keep the record
label that `d.map { … }.dict` drops, since that rebuilds through pairs. `pick` and `omit`
change the shape, so they give a plain dict. Each row walks the entries as they were when
it started, so a closure that writes to the dict changes what the next row sees, not this
walk.

```
{a: 1, b: 2, c: 3}.reduce(0) { (acc, _, v) -> acc + v }   # 6
{a: 1, b: 2}.max_by { (_, v) -> v }                       # ["b", 2]
{a: 1, b: 2, c: 3}.pick("c", "a")                          # {"a": 1, "c": 3}
Money(5).map_values { it * 2 }                             # a Money
```

### 12.5 Numbers (Int and Float)

| Method | Signature | Semantics |
|---|---|---|
| `int` | `-> int` | Float truncates toward zero |
| `float` | `-> float` | |
| `str` | `(base: int = 10) -> string` | |
| `abs` | `-> number` | |
| `round` / `ceil` / `floor` | `(digits: int = 0) -> number` | |
| `clamp` | `(lo, hi) -> number` | |
| `zero` / `positive` / `negative` | `-> bool` | |
| `even` / `odd` | `-> bool` | Int only |
| `is_nan` | `-> bool` | the IEEE test, which `==` cannot be: NaN equals nothing. An Int is never NaN |
| `is_inf` | `-> bool` | true for both infinities. An Int is never infinite |
| `div` | `(b) -> number` | **floored** division, the partner of `%`: `div(a, b) * b + a % b == a` while every step stays an Int, so `div(-7, 2) == -4` where `-7 / 2 == -3`. Two Ints give an Int; with both operands Ints a divisor of 0 is the `zero-division` error `/` raises, and `div(MinInt64, -1)` promotes to Float (D9). So does a product `div(a, b) * b` past the int64 range — `a = 1, b = MinInt64` — and then the identity holds only to Float precision. A Float operand on either side gives the Float floor, IEEE on a zero divisor: `div(7.5, 0)` and `div(7, 0.0)` are `Infinity` |
| `sign` | `-> int` | `-1`, `0` or `1`, an Int for either kind; `sign(-0.0) == 0`, and NaN is an `argument` error |
| `gcd` | `(b: int) -> number` | greatest common divisor, never negative; `gcd(0, 0) == 0`. Int receiver and argument only (a Float is a `type` error). An Int, or a Float when the result is past MaxInt64 — which only a `MinInt64` operand can make, as in `gcd(MinInt64, 0)` and `gcd(MinInt64, MinInt64)`, both 2^63 (D9) |
| `lcm` | `(b: int) -> number` | least common multiple, never negative; `lcm` with a `0` is `0`. Int receiver and argument only (a Float is a `type` error). An Int, or a Float when the result overflows int64 (D9) |
| `times` | `[{ (i) -> … }] -> array` | `3.times` without a closure → `[0,1,2]` |
| `upto` / `downto` | `(n: int) [{ (i) -> … }] -> array` | |
| `step` | `(limit, by) [{ (i) -> … }] -> array` | |
| `pow` | `(e) -> number` | same as `**` |
| `chr` | `-> string` | code point → string |
| `days` / `hours` / `minutes` / `seconds` / `weeks` | `-> duration` | only with the `time` module installed (§12.8) |

**Bit operations.** Functions, not operators, and that is normative: `&` and `|` one
keystroke away from `&&` and `||` is the ambiguity D16 refuses to introduce, and `<<`/`>>`
are reserved (§20). Writing one of the operators is a diagnostic naming the function
(§5.6). Under UFCS each row is also a method, which is how they are meant to be read:
`flags.band(0xff)`.

| Name | Signature | Semantics |
|---|---|---|
| `band` / `bor` / `bxor` | `(a: int, b: int) -> int` | and, or, xor, bit for bit |
| `bnot` | `(a: int) -> int` | one's complement; `bnot(0) == -1` |
| `shl` | `(a: int, n: int) -> int` | left shift; bits past 63 are dropped |
| `shr` | `(a: int, n: int) -> int` | **arithmetic** right shift: the sign bit is copied in, so `shr(-8, 1) == -4` |
| `popcount` | `(a: int) -> int` | set bits in the two's-complement form; `popcount(-1) == 64` |
| `bit` | `(a: int, i: int) -> bool` | is bit `i` set; `i` outside `0..63` is an error |

These rows are **pure `int64` and never promote**. D9's rule that an overflowing Int
becomes a Float stops here: `shl(1, 63)` is the most negative int64 and `shl(1, 64)` is `0`,
because a bit shifted out is gone — that is what makes masks and checksums come out right.
Two consequences follow, and both are errors rather than guesses (§9.1, I5):

* a Float argument does not truncate — `2.9.band(1)` says so and points at `x.int`;
* a negative shift count is not a shift the other way — each direction has its own name.

A shift count above 63 saturates instead of wrapping: `shl` and `shr` of a non-negative
value give `0`, and `shr` of a negative value gives `-1`.

Building a number out of bytes is the pair `"…".bytes` (§12.2) and `array.pack_bytes`
(§12.3).

### 12.6 Regex

| Method | Signature | Semantics |
|---|---|---|
| `captures` | `(s: string) -> array \| nil` | §8.4 |
| `matches` | `(s: string) -> array` | every match |
| `index` | `(s: string) -> int \| nil` | rune index of the first match |
| `source` | `-> string` | the pattern text |
| `flags` | `-> string` | |
| `str` | `-> string` | `/src/flags` |

Matching itself is the `~` operator, not a method (D5).

### 12.7 Conversions and formatting

`str(x)`: `nil`→`""`, Bool→`"true"`/`"false"`, Int→decimal, Float→shortest round-trip
(always with a `.` or an exponent, so `2.0` → `"2.0"`), String→itself, Array/Dict→JSON,
Regex→`/src/flags`, Func→`#<fn name>`.

`inspect(x)`: like `str` but Strings are double-quoted and escaped, and `nil` → `"nil"`.

`int(x)`: Int→itself, Float→truncate, Bool→`1`/`0`, `nil`→`0`,
String→leading optional sign + digits (underscores allowed, leading whitespace skipped),
`""`→`0`, `"abc"`→`0`, `"12abc"`→`12`, `"0x1f"`→`0` (base 10 only).
**Never raises** — this is what makes `$price.int + 1200` safe when `$price` is unset.
To ask whether a string *is* a number, use `parse_int` or `parse_float` below: `int` is a
conversion that always answers, they are a question that can answer `nil` (D17).

**Strict parsing.**

| Name | Signature | Semantics |
|---|---|---|
| `parse_int` | `(s: string, base: int = 10) -> int \| nil` | the integer the whole of `s` spells, or `nil` |
| `parse_float` | `(s: string) -> float \| nil` | the float the whole of `s` spells, or `nil` |

`parse_int` accepts surrounding whitespace (Unicode `White_Space`), an optional `+` or
`-`, then one or more ASCII digits of `base`, letters in either case, with `_` allowed only
*between* two digits: `"1_000"` is `1000`, while `"_1"`, `"1_"` and `"1__0"` are `nil`.
`base` is 2–36, or `0`, where the prefix decides as in a literal (§3.6): `0x`, `0o`, `0b` in
either case, else decimal, and the sign comes before the prefix (`"-0x1f"` is `-31`). An
explicit base takes no prefix, so `"0x1f".parse_int(16)` is `nil`. A value outside `int64` is
`nil`, not a Float: D9's promotion is for arithmetic, and a parse that lost digits would be
the guess this row exists to refuse.

`parse_float` accepts surrounding whitespace, an optional sign, then the decimal spelling of
an int or float literal: digits with `_` between them, optionally `.` and more digits, and
optionally an exponent `e`/`E`, a sign and digits with no separators. A digit is required on
both sides of the `.` (`".5"` and `"1."` are `nil`, as they are not literals). The result is
always a Float — `"12".parse_float` is `12.0`. Hex, `inf`, `nan` and a value past the range of
`float64` are `nil`; a value too small to represent is `0.0`, as the literal is.

Anything other than the whole string being such a number — trailing text, an empty string,
a non-ASCII digit — is `nil`. The argument must be a String: `parse_int(nil)` is a `type`
error, because a missing value is a bug in the caller, not a malformed number; `x?.parse_int`
is the spelling for "x may be nil". A base that is not an Int is a `type` error, and one
outside 0, 2–36 an `argument` error. Neither row ever raises on the *content* of the string.

```
port = $PORT?.parse_int ?? raise("PORT must be a number")
n = s.parse_int ?? 0
rows.filter { it[2].parse_float != nil }
```

`format` verbs: `%s %d %i %f %g %e %x %X %o %b %c %% %j` with the flags `- + 0 space #`,
width, `.precision`, and `%<name>s`/`%{name}` when the single argument is a Dict. `%j` emits
JSON. Implemented by delegating to `fmt.Sprintf` after verb translation; `%i`→`%d`,
`%j`→JSON string.

### 12.8 Modules, `include` and `export`

A module is an ordinary value reached with `.` like anything else (D18), and **nothing is
ambient**: a name becomes reachable only when the program says so.

```
include json                       # a built-in module of the table below
include time                       # …still gated by Options: EnableTime or it is an error
include cart from "./cart.mzs"     # another script, through Options.ModuleLoader
```

`include NAME` binds NAME in the scope the statement stands in, exactly like an
assignment; it is a statement, not a declaration that floats to the top. Using the name
above its include is `undefined variable`. Two things are checked before anything runs: a
built-in module must exist and be enabled — the diagnostic names the option, not the
symptom — and a path form needs `Options.ModuleLoader`, or it is an error that says the
host did not enable module loading.

**A module is never callable.** `json` is both a module and the §12.1 function, and the
include decides which one the name means for the rest of the file: after `include json`,
`json(x)` is a compile error naming the two ways to write what was meant — a member
(`json.parse(s)`) or the method form `x.json`, which UFCS makes the very same call.
Calling a name is therefore always calling a function, and reaching into a module is
always naming one of its members; no position of a name switches between the two.

```
include json
json.parse(s)                      # a member of the module
{total: 1500}.json                 # the §12.1 function, spelled as a method
json({total: 1500})                # error: 'json' is a module, not a function
```

The same holds for a script module, where there is no function half at all: `cart(order)`
after `include cart from "./cart.mzs"` is the same compile error, not the runtime `not a
function: dict` it used to be.

**`export` (script modules).** A file included by another exposes what it marks and
nothing else:

```
export fn total(items) { … }       # inline, before the declaration
export rate = 0.2                  # inline, before an assignment
export const limit = 10            # inline, before a const (§8.17)
helper = { (x) -> x * 2 }
export helper                      # or afterwards, naming a binding that exists
```

Exporting a name that does not exist is a compile error, and so is exporting something
that has none — `export fn(…) { … }` and `export async fn(…) { … }` report that `export`
needs a name and print the two spellings that give it one. The module's value is a dict of
its exported names in declaration order, so `cart.total(x)` and `json.parse(s)` are the
same operation (§8.7) and `cart.keys` lists what a module offers. A name the module never
exported is simply absent — `defined(cart.sep)` is false.

Running a file directly ignores its exports, so one file is both a program and a module.

**The path is the host's to read.** `Options.ModuleLoader` receives the file doing the including
and the string that was written, and every rule about what that string means is the host's (§14.3).
The CLI reads two forms — `"./cart.mzs"` is a file next to the including one, a bare `"money"` is a
library on `$MZSPATH` — and confines each to the tree it was found in; §15 has the table. An
embedder that installs no loader has neither form: `include x from "…"` is then an error naming
the host.

**How a script module runs.** It is part of the Run that included it: same globals table,
same step budget, same deadline (§10, §14.1). Its locals are its own. It runs **once per
Run** — a diamond loads the shared module a single time — and a second Run runs it again,
because caching across Runs would share mutable state between two dialogues. A cycle is a
named error, not a hang, and includes nest at most 64 deep.

Module names are lowercase; there is no `CONST` kind and no `::` operator.

| Module | Member | Signature | Semantics |
|---|---|---|---|
| `json` | `parse` | `(s: string) -> any` | objects→Dict (insertion-ordered), arrays→Array, numbers→Int when integral else Float, `null`→nil. Raises on malformed input. |
| `json` | `pretty` | `(x: any) -> string` | 2-space indent |
| `math` | `pi`, `e` | constants | π and Euler's number, as float64 |
| `math` | `inf`, `nan` | constants | +Infinity and NaN, the two IEEE values with no literal (§3) |
| `math` | `sqrt cbrt sin cos tan asin acos atan sinh cosh tanh atan2 log log2 log10 exp pow hypot` | `(…) -> float` | angles in radians; an argument outside a function's domain gives NaN or an infinity, not an error |
| `time` | `now` | `-> time` | requires `Options.Now` |
| `time` | `parse` | `(s: string, layout: string = auto) -> time` | accepts RFC3339, `YYYY-MM-DD{ HH:MM[:SS]}`, `DD/MM/YY`, `DD.MM.YYYY` |
| `time` | `at` | `(unix: int) -> time` | |
| `time` | `mono` | `() -> float` | seconds on a monotonic clock, for measuring an interval; requires `Options.Now`. The origin is the Run's first reading, so the first call is `0.0` |
| `date` | `today` | `-> time` (midnight) | requires `Options.Now` |
| `date` | `parse` | `(s: string) -> time` | |
| `http` | `serve stop json text get post request` | see §12.11 | no host option |
| `tasks` | `all race` | see §12.12 | no host option |
| `io` | `stdin lines read write append exists ls env stat walk rm mkdir mv` | see §12.13 | requires `Options.FS`; `walk rm mkdir mv` need optional interfaces, and `rm mkdir mv` `Options.FSMutations` |
| `decimal` | `of plus minus times div neg abs cmp round str float int sum split` | see §12.15 | no host option |
| `crypto` | `hex unhex base64 unbase64 sha256 sha512 sha384 sha1 md5 hmac crc32 equal random` | see §12.16 | no host option, except `random`, which requires `Options.CryptoRand` |
| `url` | `parse build encode decode query parse_query` | see §12.17 | no host option |
| `test` | `case eq ne near raises skip group` | see §12.18 | no host option |
| `csv` | `parse rows str line` | see §12.19 | no host option |
| `path` | `join dir base ext stem clean split rel is_abs match` | see §12.20 | no host option |
| `args` | `parse usage` | see §12.21 | no host option; reads `$ARGV` |

Encoding to JSON is the §12.1 function, written `x.json` wherever the module is included,
so `json.parse` and `x.json` are the two halves of the pair and no `generate` member is
needed — a second name for the second half is exactly what D17 forbids. Both halves fail
with kind `json` (§13.5): bad input on the way in, a cycle or too much nesting on the way
out.

Time values: `strftime(layout)` (C-style `%Y %y %m %d %H %M %S %a %A %b %B %j %p %z %Z %%`,
`%s` unix seconds, `%L` milliseconds and `%f` microseconds as 3 and 6 zero-padded digits,
plus `%-d`/`%-m` for no padding; any other directive, and a `%` that ends the layout, is an
`argument` error naming it), `to_date`, `int` (unix seconds), `ms` (unix milliseconds),
`in_time_zone(tz)` (uses
`time.LoadLocation` with the embedded `time/tzdata` — stdlib, still zero external deps),
`year month day hour min sec wday yday`, and `+`/`-` with a duration or an int (seconds).

`time` is an **internal kind** exposed as an opaque value whose `type()` is `"time"`. It
exists only when `Options.EnableTime` is true, and then still only after `include time`.
Scripts that never touch time are unaffected.

### 12.9 nil, bool and function receivers

| Receiver | Methods |
|---|---|
| nil | `str` → `""`, `int` → `0`, `float` → `0.0`, `array` → `[]`, `inspect` → `"nil"`, `json` → `"null"` |
| bool | `str`, `int` (`1`/`0`), `json` |
| function | `call(*args)`, `arity` → int, `str` |

There is no `nil?` predicate: write `x == nil`. There are no non-short-circuit boolean
operators: `&`, `|` and `^` are not lexemes (§3.9), so `&&`/`||`/`!` are the whole set.

### 12.10 Ranges

`len`, `array`, `each`, `map`, `filter`, `reject`, `has`, `first(n)`, `last(n)`, `min`, `max`,
`sum`, `step(n)`, `each_slice(n)`, `reverse`, `reduce`, the set rows of §12.3, and `seq`.

A Range answers `true` to `is("array")` but reports `type(r) == "range"`.

Every row but `len`, `has` and `seq` materialises the range under `MaxCollection` first,
which is why `(1..1e9).len` costs nothing and `(1..1e9).map { … }` is a limit error.
`(1..1e9).seq` is the third answer: it counts rather than materialising, and §12.14 is
what it can then do.

### 12.11 The `http` module

`http` is the one module that reaches outside the process. It needs no host option — it
is installed like `json` — but still only after `include http` like every other module
(§12.8): without the include the name does not exist. It is the single exception to
§14.3, and it is deliberate: the CLI's work is scripts that fetch and serve, and a flag
on every command line bought nothing. A host that must not allow a socket takes the name
away with `Unregister("http")`; do that for an interpreter that evaluates expressions
someone else authored.

| Member | Signature | Semantics |
|---|---|---|
| `serve` | `(addr: string, routes: dict, ready: fn?) -> nil` | binds `addr` and serves until `http.stop()` or context cancel |
| `stop` | `() -> nil` | ends the `serve` of this Run after the current request, or at once if it is waiting for one; an argument error outside one |
| `json` | `(body: any, status: int = 200, headers: dict = {}) -> dict` | response whose body is `body` encoded as JSON |
| `text` | `(body: any, status: int = 200, headers: dict = {}) -> dict` | response whose body is `str(body)` |
| `get` | `(url: string, opts: dict = {}) -> dict` | request; returns `{status:, body:, headers:}` |
| `post` | `(url: string, body: any, opts: dict = {}) -> dict` | a string body is sent as is, anything else as JSON |
| `request` | `(method: string, url: string, opts: dict = {}) -> dict` | `opts`: `body`, `headers`, `timeout` (seconds) |

**Routes.** A key is a `net/http` pattern — an optional method, a path, and `{name}`
wildcards (`{name...}` for a trailing segment) — and a value is a closure of one argument.
An unroutable pattern is an argument error before the listener is bound; an unmatched path
is 404 and an unmatched method 405, neither of which reaches a handler. The optional third
argument is a closure called with the base URL once the listener is up, which is what makes
`":0"` usable.

**Request.** The handler is called with
`{method:, path:, params:, query:, headers:, body:, host:, remote:}`. Header names are
lowercased and repeated header and query values collapse to the first. `params` holds the
pattern's wildcards. The body is read under `MaxStringBytes`; a larger one is 400.

**Response.** What the handler returns is what the client gets:

| Returned | Response |
|---|---|
| `nil` | 204, no body |
| a string | 200, `text/plain; charset=utf-8` |
| a dict with an int `status` | that status, its `body`, its `headers` |
| anything else | 200, `application/json; charset=utf-8` |

`http.json` and `http.text` build the third form. A `return` inside a handler answers with
its value; `body` may itself be a string (sent as is) or any other value (sent as JSON).

**Concurrency.** Handlers run on the goroutine that called `serve`: one runState is one
Run's private state (§10), so requests are queued and answered one at a time. A host that
needs parallelism runs several Runs, each with its own listener, or keeps HTTP in Go and
calls mzs per request.

A **client** call is the other side of that coin: `http.get`/`post`/`request` release the
interpreter while the request is on the wire (§8.14), so the tasks of one Run overlap their
waiting and N calls in N tasks cost about one of them. Nothing else about them changes —
same timeouts, same limits, same errors.

**Limits.** Waiting for a connection charges no steps. Each request starts from a fresh
`StepBudget` and a fresh `Timeout` deadline, so a slow handler fails that request only
(500) and the server keeps serving. Every step taken while it serves is added back to the
Run's counter when `serve` returns: the handlers', the `ready` closure's, and those of the
Run's tasks while it waits. A handler error is 500 with the diagnostic on `Stderr` and
never in the body (§13.5). The live set is not a request's: what a handler keeps outlives
it, so going over `MaxMemory` ends the Run with `ErrMemory` (§14.2), and a canceled context
ends it with `ErrCanceled` (§14.1). Either takes the listener down with it, and that request
is answered 503. The server is the Run's, so any of its tasks reaches it with `http.stop()`,
and once it has stopped any of them may serve again.

Signing what goes out and checking what comes in is §12.16; taking a URL apart and putting
it back together is §12.17. Both were written for this section and neither needs it.

Client calls are bounded by `opts.timeout` (default 10 s) **and** by whatever is left of
the Run's own deadline, whichever is shorter. Running out of the Run's time is a limit
error and is not catchable; everything else — refused connection, DNS failure, the
per-call timeout — is an ordinary error of kind `http` (§13.5), so `try http.get(u) else …`
is how a script handles a service being down. A non-2xx status is a value, not an error. Responses are read
under `MaxStringBytes`.

### 12.12 Tasks and the `tasks` module

The receiver an `async fn` call produces (§8.14), and the two ways to wait for several at
once. A task answers four names and nothing else.

| Receiver | Name | Signature | Semantics | Example |
|---|---|---|---|---|
| task | `await` | `await(t) -> any` | waits for the task and yields the value of its body; raises here, at the await, whatever the body raised. Awaiting a finished task again is the same answer again. | `t.await` |
| task | `done` | `done(t) -> bool` | has the task finished — the one question about a task that never waits | `t.done` |
| task | `timeout` | `timeout(t, d: number) -> any` | `await` with a limit of `d` seconds. What runs out is the **waiting**, not the work: the task carries on and can still be awaited. Expiry is a catchable error of kind `timeout` (§13.5) | `t.timeout(2)` |
| task | `cancel` | `cancel(t) -> nil` | stop the task. One that has not yet held the interpreter never runs its body at all; one that is running ends at its next step or its next wait, and the context it was given ends with it, so a request already on the wire is aborted rather than waited out (§12.11). Always nil: cancelling a finished task changes nothing, and cancelling twice is the first cancel | `t.cancel` |

| Member | Signature | Semantics | Example |
|---|---|---|---|
| `all` | `(ts: array) -> array` | waits for every task and answers their values **in the order of the array**, never in the order they finished. The first failure in that same order is raised here; the siblings are counted as read, so nothing is reported to `Options.Stderr` afterwards | `tasks.all(ts)` |
| `race` | `(ts: array) -> any` | the value of the first task to finish — and `cancel` for every other one. An array that is empty is an argument error; an already-finished task wins by its position, so a race whose answer is already in is not decided by chance | `tasks.race(ts)` |

```
include tasks
async fn ask(host) { http.get("https://${host}/status")["body"] }

tasks.all(["a", "b", "c"].map { ask(it) })          # all three, in that order
tasks.race(["a", "b", "c"].map { ask(it) })         # the first answer; the others stop
```

**A cancelled task at an await.** The task itself ends on an uncatchable limit — a task that
could `try` its way out of its own cancel would not be cancelled — but the *await* raises an
ordinary catchable error of kind `canceled`: the program made that decision and may well
want to handle it. A cancelled task is never reported as "failed and was never awaited"
either; it did what it was told (§8.14).

Waiting for something that is not a task is a type error naming the position: `tasks.all` and
`tasks.race` take an array of tasks, and a task cannot wait for itself (§8.14).

### 12.13 The `io` module

`io` is stdin, files and the environment: the second and last part of the standard library
that reaches outside the process, and the mirror image of §12.11. `http` is installed with
no option asked for; `io` is installed **only** when the host supplies an
`Options.FS` (§13.2), because reading a file is the capability an embedder is most likely
to be embedding mzs in order to withhold. With the zero `Options` the name does not exist
and `include io` is a compile error that says which field is missing:

```
$ mzs -e 'include io'      # inside a host that installed no FS
-e:1:9: name: module 'io' needs a filesystem: the host did not install Options.FS
```

| Member | Signature | Semantics | Example |
|---|---|---|---|
| `stdin` | `-> string` | the whole of `Options.Stdin`, read once per Run and kept for the rest of it. No reader is `""`, not an error | `io.stdin.trim` |
| `lines` | `-> seq` | the input a line at a time (§12.14): the terminator is dropped, a CRLF file reads like an LF one | `io.lines.len` |
| `read` | `(path: string) -> string` | the file as a string | `io.read("a.txt")` |
| `write` | `(path: string, s: string) -> int` | truncates or creates; returns the bytes written | `io.write("a.txt", s)` |
| `append` | `(path: string, s: string) -> int` | creates when absent; returns the bytes written | `io.append("log", l)` |
| `exists` | `(path: string) -> bool` | a name that is not there is `false`; a filesystem that cannot answer raises | `io.exists("a.txt")` |
| `ls` | `(dir: string = ".") -> array` | the entry names of a directory, sorted (§8.13) | `io.ls(".").len` |
| `env` | `(name: string, default: any = nil) -> string \| nil` | an unset **or empty** name is the default | `io.env("HOME", "/tmp")` |
| `stat` | `(path: string) -> dict \| nil` | `{size: int, dir: bool}`, or `nil` when absent; follows links, as `FileSystem.Stat` does | `io.stat("a.txt")["size"]` |
| `walk` | `(dir: string = ".") -> seq` | every path under `dir`, depth-first, each directory's entries sorted (§8.13), lazily (§12.14): a directory with a trailing `/`, a link as a name and never entered. Needs `LinkStater` | `io.walk("src").array` |
| `rm` | `(path: string) -> bool` | removes a file, an empty directory or a link; `false` when it was not there. Not recursive. Needs `FileRemover` | `io.rm("tmp.txt")` |
| `mkdir` | `(path: string) -> nil` | creates the directory and its parents; one that exists is fine. Needs `DirMaker` | `io.mkdir("out/2026")` |
| `mv` | `(from: string, to: string) -> nil` | renames within the filesystem, replacing a file at `to`. Needs `FileMover` | `io.mv("a.tmp", "a.txt")` |

There is no `io.open`, and no member that takes a handle: a script reads a file, writes a
file and asks about names.

**The last five rows are optional, and some need consent.** `io.stat` needs nothing the
first eight do not. Each of the other four is backed by an optional interface the host's
`FileSystem` may implement (§13.2) — `FileSystem` itself never grows, so no host breaks —
and **a member whose interface is missing is absent**: using it is a compile error that
names what is missing, as `include io` is without an `FS`. (For a name the file also binds
some other way — an assignment, a parameter, a later `include io from "…"` — the check
waits for the line to run, since what the name holds then may have the member; the
message is the same.) The three that change the
shape of a tree, `rm`, `mkdir` and `mv`, need **`Options.FSMutations` as well**. Go
interfaces are satisfied implicitly, so a `FileSystem` that already had a `Remove` method
for reasons of its own must not hand scripts `io.rm` on upgrade; the field is the host's
deliberate act:

```
$ mzs --read-only -e 'include io; io.rm("x")'
-e:1:16: name: io.rm needs the host to allow structural changes: Options.FSMutations is off and Options.FS does not implement FileRemover (mzs without --read-only)
```

`io.rm` is not recursive and has no option that makes it so. A tree is removed by walking
it, deepest first — `for p in io.walk(d).array.reverse { io.rm(p) }`, then `io.rm(d)` —
where the script has to spell out what it deletes.

**`io.walk`.** A directory is yielded with a trailing `/` and then entered; a symbolic link
is yielded as a name and **never entered**, whatever it names, so a walk of a tree that does
not change while it runs cannot follow a link out of the tree or round a cycle of links.
Paths are the root joined with what is under it — `io.walk("src")` yields `src/a.mzs` — and
under the default root `.` they are bare relative names, the ones `io.ls` answers. The root
is the path the script named with its trailing `/`s removed (`/` stays `/`), because
`link/` would ask the host for the directory the link names; nothing else about it is
touched, and `..` in it reaches the host unresolved. A root that is a link, is not a
directory or does not exist is a catchable `io` error. The guarantee is about links met
**below** the root: the root is a path the script named, and a link among its parent
components — `io.walk("safe/link/sub")` — resolves as it would for `io.read` of a name under
it, because which names a script may reach is the host's path policy (above), not the
walk's. An entry listed and gone before it
is looked at is not yielded. Telling a link from a directory without following it is what
`LinkStater` is for; what happens when a directory is replaced by a link *while* the walk
runs is up to the host's `List` (§13.2). A path longer than `MaxStringBytes`, a
directory's `/` included, is a catchable `io` error naming the root rather than a string
the script could not have built. Each `List` and each `Lstat` costs 1000 steps,
like every other filesystem operation. A walk keeps the listing of every directory it is
inside, so `MaxCollection` bounds the names held down the current branch — the directory
being listed and all its open ancestors together — not one directory's count.

**The host resolves paths.** Nothing in the module joins, cleans or judges a name: what a
script writes reaches `Options.FS` verbatim, and whether `"../../etc/shadow"` is allowed is
the policy of the code that implemented the interface — exactly as it already is for
`include … from` and `ModuleLoader` (§12.8). The library ships no implementation of
`FileSystem` at all. The CLI does, and its policy is the loosest one there is, because the
person typing `mzs -e` already owns the machine; an embedder writes the narrow one it
wants.

**Capabilities inside the module.** `Options.Stdin` and `Options.Env` are separately
optional. Without a reader `io.stdin` is `""` and `io.lines` is empty; without an `Env`
every name is unset. Neither is an error, so one script runs both in a pipe and out of
one. `io.stdin` is read **once per Run** and cached on the Run — a reader gives its bytes
away once, so a second `io.stdin` must answer what the first one read, and the tasks of
§8.14 share that one string rather than racing for the reader.

**`io.stdin` and `io.lines` are two ways of asking one reader**, and which is asked first
decides what the other can still have:

* `io.stdin` first is the lossless order. It reads the whole input and keeps it, and every
  later `io.lines` splits that string — as often as a script likes, in the main program and
  in a task alike.
* `io.lines` first takes the reader, a line at a time, and from then on the reader is what
  `io.lines` has. A later `io.stdin` **raises** — `io.stdin: the input has already been read
  line by line by io.lines` — rather than answering `""`, which a script would read as "no
  data was piped in". It is an ordinary catchable error of kind `io`.

**`input` is the third way of asking, and the same reader.** The global `input(prompt)`
of §12.1 needs no `include`, because a console is one thing with two directions and the
half that writes never needed one: `print` writes `Options.Stdout` and `input` reads
`Options.Stdin`. It pulls **one line**, so it takes the reader the way `io.lines` does —
after it, `io.stdin` raises the same error, naming `input` — and after an `io.stdin` it
walks the cached text from a cursor the Run shares, so consecutive prompts answer
consecutive lines and the whole text is still there for anything that asks again. A line
over `MaxStringBytes` is the same catchable error, and ends the source the same way.

That is what makes `io.lines` the member a file larger than `MaxStringBytes` arrives
through: it promises one line, so only one line is ever in memory, while `io.stdin`
promises the whole text and stops at the limit with a diagnostic (§14.2). A seq over a
reader is a seq over what is left of it, so a second traversal sees the rest — the
"stateful source" rule of §12.14, in the plainest form it has. A script that needs two
looks takes them with `io.lines.array`.

**Errors and limits.** Everything the outside world can refuse is an ordinary catchable
error of kind `io` naming the path, so `try io.read(p) else ""` is how a script meets a
missing file (§8.11, §13.5). Each member charges 1000 steps before it starts, and file waits release the
interpreter for the Run's other tasks the way `http` does (§8.14) — neither the stdin drain
nor a line pull does, because "read once" is a promise across the whole Run and two tasks
pulling from one reader would take each other's lines. `io.read` and `io.stdin` stop at
`MaxStringBytes` and report it (§14.2); they never truncate. For `io.lines` that limit
bounds one **line**, which is the only bound a streaming read can have, and a line over it
is the same catchable error. It also ends the source: what is left of a line that overran
is not a line, and handing that back on the next pull would turn the diagnostic into silent
corruption, so every later pull of `io.lines` reports the same failure. The CR of a CRLF is
part of the terminator and is not measured, so a file off a Windows machine meets the limit
where any other file does.

### 12.14 Sequences (`seq`)

A `seq` is a source pulled one element at a time. `map`, `filter` and `take` describe the
work rather than doing it, and nothing is built until a **terminal** row asks for a value:

```
(1..1_000_000_000).seq.filter { it % 7 == 0 }.take(3).array   # [7, 14, 21]
io.lines.filter { it.has("ERROR") }.take(10).each { println(it) }
seq { (i) -> i * i }.take_while { it < 50 }.array             # [0,1,4,9,16,25,36,49]
```

Everything else in the library materialises, and `MaxCollection` caps that at a million
(§14.2). That is the right default for a dialogue condition and the wrong one for a log —
and after §12.13 a log is what arrives.

**Sources.** `seq(x)`, and therefore `x.seq` (D18):

| Source | Meaning |
|---|---|
| `xs.seq` | an array, read at the start of each traversal — an element pushed during one does not extend it, the rule `each` already follows |
| `(a..b).seq` | a range, **counted** rather than materialised: `(1..1e18).seq` is a value like any other |
| `seq { (i) -> … }` | a generator, called with the index of the element it is being asked for. **Returning `nil` ends the sequence**, which is the whole protocol — there is no `yield` (§20) and no coroutine — and is why a generated seq cannot contain `nil` |
| `s.seq` | itself |
| `io.lines` | the input, a line at a time (§12.13) |

**Rows.** The two groups are the feature. A **lazy** row returns another seq and evaluates
nothing:

| Method | Signature | Semantics |
|---|---|---|
| `map` | `{ (x) -> … } -> seq` | |
| `filter` / `reject` | `{ (x) -> … } -> seq` | |
| `flat_map` | `{ (x) -> … } -> seq` | flattens one level; an array, a range or a seq the closure returns is pulled through, anything else is one element |
| `take` / `drop` | `(n: int) -> seq` | |
| `take_while` / `drop_while` | `{ (x) -> … } -> seq` | |
| `zip` | `(*others) -> seq` | `[x, y, …]` rows, **stopping with the shortest** — unlike the array row, which pads with `nil`, because a seq may be endless. Each argument is anything `seq(x)` accepts. The receiver is pulled first, and an argument only once the receiver has given an element |
| `concat` | `(*others) -> seq` | the receiver, then each argument in turn; a new seq, where the array row appends in place. A later part is opened only when it is reached |
| `uniq` | `[{ (x) -> key }] -> seq` | the first element of each key, by `==`. The one lazy row whose memory is not constant: it keeps every key it has seen, charged to `MaxCollection` |
| `each_slice` | `(n: int) [{ (batch) -> … }] -> seq` | arrays of `n`, the last one short |
| `each_cons` | `(n: int) [{ (window) -> … }] -> seq` | every window of `n` neighbours; none when there are fewer than `n` |

`each_slice` and `each_cons` given a closure walk the sequence instead, call it with each
batch, and return the receiver, as the array rows do.

A **terminal** row pulls:

| Method | Signature | Semantics |
|---|---|---|
| `each` / `each_with_index` | `{ … } -> seq` | returns the receiver |
| `array` | `-> array` | the materialisation, and the row that charges `MaxCollection` |
| `len` | `-> int` | pulls everything and counts it |
| `empty` | `-> bool` | pulls exactly one element |
| `count` | `(v) \| { (x) -> … } -> int` | every element, the equal ones, or the ones a closure accepts |
| `first` | `(n: int = nil) -> any \| array` | the first element, or the first `n` |
| `has` | `(v) -> bool` | membership by `==`, and therefore what `x in s` asks (§8.5) |
| `find` | `{ (x) -> … } -> any \| nil` | stops at the first hit |
| `any` / `all` / `none` | `[{ (x) -> … }] -> bool` | each stops at the element that decides the answer |
| `reduce` | `(init: any = nil) { (acc, x) -> … } -> any` | seeds with the first element when no initial value is given |
| `sum` | `[{ (x) -> … }] -> number` | |
| `min` / `max` | `[{ (a, b) -> int }] -> any` | the optional comparator of §12.3 |
| `join` | `(sep: string = "") -> string` | `str` of each element |
| `last` | `(n: int = nil) -> any \| array` | the last element, or the last `n`; keeps `n` elements, not the sequence |
| `min_by` / `max_by` | `{ (x) -> key } -> any` | the element with the least or greatest key, the first on a tie; `nil` when empty |
| `tally` | `-> dict` | each distinct element and how often it came, in first-seen order |
| `group_by` | `{ (x) -> key } -> dict` | arrays of the elements, by key, in first-seen order |

A row that needs every element before it can give its first — `sort`, `reverse`,
`shuffle`, `sample` — is reached by materialising first: `s.array.sort`. That is
deliberate; a row that quietly buffered a gigabyte would defeat the point of asking for a
seq. The diagnostic names the receiver's kind either way, and which of the two shapes it
takes is UFCS (§4.3): a name that is also a §12.1 builtin falls through to it and reports
`sort expects an array, got seq`, while a name that is only an array row reports
`undefined method 'reverse' for seq`. The fix is one row long in both cases. The rows that
only *remember* — `uniq`, `tally`, `group_by`, `last(n)`, a batch of `each_slice` or
`each_cons` — are seq rows, and they keep what they remember, not the sequence.

**A seq is a recipe, not a cursor.** Every terminal opens the source again, so `s.len` and
then `s.array` both see the whole sequence. Where the source has state of its own — a
generator over a counter, a reader that has already given its bytes away — a second run
sees what that state left, because that is what state means. Nothing is cached: caching a
sequence is `.array`, spelled out.

**Limits reach inside the chain.** Every source charges one step per element, so the
deadline and the step budget of §14.1 interrupt a lazy pipeline exactly as they interrupt a
`while` — including the runaway loop that lives *inside* a row, where a `filter` whose
predicate never fires pulls without ever returning to the terminal. An endless seq is a
`while true` with better manners and never a way around §14.1. `array` charges
`MaxCollection` and `join` charges `MaxStringBytes`. The rows that remember charge what
they keep to `MaxCollection` as it grows — `uniq` its keys, `tally` its dict, `group_by`
its dict and each bucket, `last(n)` and `each_slice` / `each_cons` their `n` — so `uniq`
over an endless source of distinct keys ends on the cap. The rows that only count charge
neither, because they keep nothing.

**A seq is not an array.** `type(s) == "seq"` and `s.is("array")` is **false** — the one
place a range and a seq disagree (§12.10), and deliberately: host code that accepts an
array must not silently accept a value that refuses to become one. A seq is not compared
(`==` is identity, §7.4), not ordered, not a dict key (§7.6), and has no JSON form: `json`
**raises** rather than writing `null` as a function does, because a sequence *has* a
document form and it is the one `.array` produces. The refusal reaches every encoder and
reaches *inside* a value — `{items: s}` is refused as flatly as `s` — so a host's
`MarshalJSON`, an http response body (§12.11) and `mzs --json` (§15) all answer the way a
script does, and a forgotten `.array` is never a field that quietly disappeared. `str(s)`
is `#<seq>`; `str` of a collection holding one still renders `null` there, because a
rendering that cannot fail has nothing else to write.

**`for` pulls.** `for line in io.lines { … }` iterates without materialising, and `break`
and `next` mean what they always do (§8.10) — a `break` stops the pull. A trailing closure
in a loop header belongs to the loop (§3.11), so a generator written there takes its own
parentheses: `for x in (seq { (i) -> i }) { … }`.

**Both spellings reach the row.** UFCS makes `len(s)` and `s.len` one operation (§12), and
for a seq the row is the implementation of both: the builtins of §12.1 read a value that is
already there, and a lazy sequence holds nothing until it is pulled.

### 12.15 The `decimal` module

Neither numeric kind can hold money. A Float is binary, so `0.1 + 0.2` is
`0.30000000000000004` and `1.005.round(2)` is a question about the *nearest double*; an Int
that overflows is promoted to Float rather than raised on (D9), so the digits go without a
word. `decimal` is the exact one: base-ten digits, no rounding that was not asked for, and
an edge that is an error.

```
include decimal

price = decimal.of("1500.35")
total = decimal.plus(price, decimal.times(price, decimal.of("0.20")))
decimal.str(total, 2)                         # "1800.42"
```

`decimal` needs no host capability — like `json` and `math`, the include is the whole of it.

**A decimal is not a fourteenth kind.** It is a **dict of two entries** carrying the record
label of §7.8, the same move §12.3 makes for sets: the value is `units × 10 ** -scale`, the
label is what `type` reports, and every row of §12.4, `json`, `==` and `hash` go on meaning
exactly what they meant.

```
decimal.of("1500.35")             # {"units": 150035, "scale": 2}
type(decimal.of("1.5"))           # "Decimal"
decimal.of("1.5").is("dict")      # true — it never stopped being one
```

The form is **canonical**: the trailing zeros of the fraction are shed when a value is
built, so one number has exactly one form and `decimal.of("1.50") == decimal.of("1.5")` is
**true** — the dict equality of §7.4 *is* the numeric question, which is why there is no
`decimal.eq` to be a second spelling of `==` (D17). Scale is therefore a fact about the
number and never about the column it is printed in: how many places to *show* is
`decimal.str(d, 2)`.

| Member | Signature | Semantics |
|---|---|---|
| `of` | `(x: string \| int \| decimal) -> decimal` | the one way in; a Float is a **type error** naming the fix |
| `plus` | `(a, b, *rest) -> decimal` | `+`; exact |
| `minus` | `(a, b) -> decimal` | `-`; exact |
| `times` | `(a, b, *rest) -> decimal` | `*`; the places add |
| `div` | `(a, b, places: int = nil, mode: string = "half_up") -> decimal` | `/`; **exact or an error** without `places` |
| `neg` / `abs` | `(a) -> decimal` | |
| `cmp` | `(a, b) -> int` | `-1`, `0`, `1` — the `<=>` a dict does not have |
| `round` | `(a, places: int, mode: string = "half_up") -> decimal` | `places` may be negative, as in §12.5 |
| `str` | `(a, places: int = nil) -> string` | canonical, or padded and rounded to exactly `places` |
| `float` | `(a) -> float` | the way out, lossy and saying so |
| `int` | `(a) -> int` | truncates toward zero, as `.int` does to a Float (§12.7) |
| `sum` | `(xs: array) -> decimal` | exact total; `[]` is `0` |
| `split` | `(a, ways: int, places: int) -> array` | `ways` parts at `places` places that add back up to `a` |

Every row but `of` takes a decimal **or an Int** — an Int is exact and needs no conversion —
and refuses a String, because conversions are explicit (§9.1) and `of` is the one that reads
text. `of` reads digits, one dot and an optional sign, and nothing else: no exponent, no
thousands separator, no decimal comma, because a price that arrives as `"1 500,35"` is a
column that needs a decision and not a guess.

**Why the four are named after the operators.** `add`/`sub`/`mul`/`div` is the obvious set
and `sub` is a name this language has already spent: §5.6 gives it to the did-you-mean for
`replace_first`, so a member spelled `sub` would be a parse error in every file that wrote
it. One story for four names beats three names and an exception.

**Division says when it cannot.** With `places`, `div` rounds to that many. Without, it
insists on an exact answer and raises when there is none — `1/3` has no decimal form, and a
default precision nobody asked for is the silent reading D16 exists to prevent:

```
decimal.div(decimal.of(10), decimal.of(4))          # 2.5
decimal.div(decimal.of(1), decimal.of(3))           # decimal: … no exact decimal form within 18 places
decimal.div(decimal.of(1), decimal.of(3), 4)        # 0.3333
decimal.div(decimal.of(1), decimal.of(0))           # zero-division: divided by 0
```

**Rounding.** Two modes, `"half_up"` (away from zero on a tie) and `"half_even"` (the
banker's rounding a ledger asks for by name). The default is `half_up` because that is what
`round` already does to a number (§12.5) — one language, one default. Any other spelling is
an `argument` error naming both.

**The width.** The digits live in an Int, so `-2**63 <= units < 2**63` and `scale` is
`0..18`. Past either edge the module **raises**, kind `decimal` (§13.5), where an Int would
have promoted to Float. That is the whole difference: an exact number that cannot say the
answer says so.

**What the dict form costs.** A dict has no ordering (§7.5), so `a < b` on two decimals is
`cannot compare dict with dict` and `decimal.cmp` is the operation — which is also what
`sort`'s comparator wants (§12.3):

```
xs.sort { (a, b) -> decimal.cmp(a, b) }
```

and a decimal is not a dict key (§7.6). Both are loud, and that is the point of choosing a
dict: a decimal carried as a string would answer `"9.00" < "10.00"` with `false` and never
say a word. The one operator that *would* have answered quietly is `+`, and it no longer
does — `+` between two labelled dicts is a type error (§8.3, §7.8).

**Storing one.** `json` writes the dict — `{"units":150035,"scale":2}` — and `of` reads that
dict back, label or no label, so a decimal survives a round trip through a store or an HTTP
body. What `json` does *not* do is write `1500.35`, so a money field in a document is
`decimal.str(d, 2)`, written out where a reader can see the places being chosen.

### 12.16 The `crypto` module

`http` has had both halves since the beginning — a server whose routes are closures and a
client whose answers are dicts (§12.11) — and the webhook arriving at one of those routes
could not be checked: there was no hex, no base64, no digest and no hmac anywhere in the
language. `crypto` is the missing pair of hands, and like `json` and `decimal` it needs no
host capability: a digest reaches nowhere the process is not already (§14.3).

```
include crypto
include http

http.serve(":8080", {"POST /hook": { (req) ->
  signed = crypto.hmac($SECRET, req["body"])
  if !crypto.equal(signed, req["headers"]["x-signature"]) { {status: 401} }
  else { {ok: true} }
}})
```

| Member | Signature | Semantics |
|---|---|---|
| `hex` / `unhex` | `(s: string) -> string` | the string's bytes as lowercase hex, and back; `unhex` reads either case |
| `base64` | `(s: string, alphabet: string = "std") -> string` | RFC 4648 §4, or §5 under `"url"`: `-_` and no padding |
| `unbase64` | `(s: string) -> string` | one decoder: either alphabet, padded or not |
| `sha256` / `sha512` / `sha384` / `sha1` / `md5` | `(s: string) -> string` | the digest, in hex |
| `hmac` | `(key: string, msg: string, alg: string = "sha256") -> string` | the signature, in hex; `alg` is `"sha256"`, `"sha512"`, `"sha384"`, `"sha1"` or `"md5"` |
| `crc32` | `(s: string) -> int` | the IEEE checksum, `0..4294967295` |
| `equal` | `(a: string, b: string) -> bool` | `==` in time that does not depend on where the two differ |
| `random` | `(n: int) -> string` | `n` bytes from `Options.CryptoRand`, in hex, so `random(16)` is a 128-bit token of 32 digits. **Absent unless the host sets `Options.CryptoRand`**; a negative `n` is an `argument` error, and so is a source that fails or runs short |

**The name is `crypto`, not `hash`.** §12.1 spends `hash` on the FNV-1a of a value, and an
include gives a name to its module for the whole file (§12.8): `include hash` would make
`hash(x)` a compile error in every file that wanted a signature, which is a price no other
module charges. The contents are honestly wider than hashing anyway.

**Bytes in, text out.** A string is bytes underneath (§7.1), so every row reads the bytes
of its argument and the digests answer in lowercase hex — the form a header carries and the
form two of them can be compared in. The decoders go the other way and may well answer with
bytes that are not valid UTF-8; nothing raises over it, exactly as nothing raises for
`pack_bytes` (§12.3) or for `io.read` of a binary file (§12.13). The rune rows of §12.2
then see U+FFFD, and `s.bytes` is how a script looks at what really came back.

**Two spellings of base64, one reader.** `crypto.base64(s, "url")` is RFC 4648 §5 as it is
actually sent — `-_` and no `=` — because a token in a URL or a JWT is written that way and
stripping the padding afterwards is the step everyone forgets. `unbase64` takes no alphabet
argument at all: the script did not choose how the token it received was spelled, so the
alphabet is read off the text (`-_` is §5, `+/` is §4) and the padding off its end. Text
carrying both alphabets is refused by name rather than half-decoded. Both decoders shed the
blanks around their input, as `decimal.of` does (§12.15); a blank *inside* is data.

**`equal` is not a nicety.** `signed == header` leaks, one byte at a time, how much of a
forged signature is right, and `==` is exactly what a script reaches for. What the row does
not hide is the length, and it need not: the length of a digest is a fact about the
algorithm. Without this row the check that everybody writes is the check that leaks, which
is why it stands next to `hmac` rather than in a note.

**`md5` and `sha1` are for reading what already exists.** A webhook signed with sha1 is
still a webhook that has to be verified. Neither is a choice worth making today, and there
is no other algorithm: what `crypto.sha256` computes is what `hmac` signs with, and the
digest members *are* the algorithm list (D17).

**`random` is not `rand`.** `Options.Rand` may be seeded, which is what a test that replays
a run wants and exactly what a token must never come from: a secret a seed can replay is not
a secret. So the secure source is a capability of its own, `Options.CryptoRand`, an
`io.Reader` the host fills with `crypto/rand.Reader`. Without it the member is absent, as
`io.rm` is without `FSMutations` (§12.13), and `crypto.random` fails as an unknown member
whose message names the option. The answer is hex because a token travels as text, and
`crypto.unhex` gives the bytes back when a script needs them.

**Limits.** Every row charges the walk over its bytes against the step budget, so hashing a
megabyte is interruptible like any other loop (§14.1), and every row that builds a string
asks `MaxStringBytes` before it builds one — `hex` doubles a length and `base64` grows it by
a third (§14.2). A failure of either is a limit error and is not catchable.

### 12.17 The `url` module

The other half of the same pair: `http.get` takes a URL and `http.serve` hands a request
over, and a script could neither take one apart nor put one together. `parse` and `build`
are inverses, and what stands between them is an ordinary dict (§12.4).

```
include url

u = url.parse("https://api.example.com:8443/v1/orders?page=2#top")
u["host"]                                       # "api.example.com"
u["query"]["page"]                              # "2"
url.build(u.dup.set("path", "/v1/invoices"))     # "https://api.example.com:8443/v1/invoices?page=2#top"
url.query({q: "счёт 7", tag: ["a", "b"]})       # "q=%D1%81%D1%87%D1%91%D1%82%207&tag=a&tag=b"
```

| Member | Signature | Semantics |
|---|---|---|
| `parse` | `(s: string) -> dict` | the eight keys below, every one of them decoded |
| `build` | `(d: dict) -> string` | the inverse; every key is optional and an unknown key is an error |
| `encode` / `decode` | `(s: string) -> string` | RFC 3986 percent-encoding; a space is `%20`, a `+` is a plus |
| `query` | `(d: dict) -> string` | a query string, in the dict's own order |
| `parse_query` | `(s: string) -> dict` | a query string back; a leading `?` is allowed |

| Key | Type | |
|---|---|---|
| `scheme` | string | `"https"`; `""` for a relative URL |
| `user` / `password` | string | the userinfo, decoded; `""` when there is none |
| `host` | string | no port, and no brackets around an IPv6 literal |
| `port` | int | **`0` when the URL names none** — the scheme's default is not filled in |
| `path` | string | decoded; an opaque URL (`mailto:ivan@example.com`) keeps its body here |
| `query` | dict | parsed, in the order it was written |
| `fragment` | string | decoded, without the `#` |

**Decoded going in, escaped coming out.** `parse` answers with text a script can compare
against what it was going to write — `path` is `/счета/1`, never
`/%D1%81%D1%87%D0%B5%D1%82%D0%B0/1` — and `build` escapes each part by the rule of the half
it sits in, which is the only place that knows which half a character is in. A URL that goes
through both comes back the same URL, spelled the way `build` spells it: an over-escaped
character comes back plain (`/a%41b` → `/aAb`), which RFC 3986 §6.2.2.2 calls the same URL.

**The one shape that does not survive the trip is an encoded slash.** `%2F` decodes to the
character that separates segments, so `parse` reads `/a%2Fb` as the path `/a/b` and `build`
writes it back as two segments — a URL naming something else. That is the price of a decoded
`path`, and it is paid deliberately: keeping the path escaped would make every comparison in
every script a percent-decoding exercise, and refusing such a URL outright would put an API
that identifies things by encoded path (`/api/v4/projects/group%2Fproject`) out of reach of
even reading its host. A script that must forward such a URL forwards the text it received.

**Two encodings, and the `+` tells them apart.** `encode`/`decode` are RFC 3986 and nothing
on top: a space is `%20` and a `+` is a plus, which is what a *path* segment means by it.
`query`/`parse_query` speak the form spelling over that, where a `+` read back **is** a
space — so a foreign `?q=a+b` reads as `a b`, while a value this module writes round-trips
exactly, plus and all, because writing escapes it as `%2B`.

**A repeated key keeps the first**, which is what `http` already does with a request's query
and its headers (§12.11): a script reaching for `q["page"]` wants the string, and one
convention across the two modules beats a shape that changes with the input. The cost is
stated rather than hidden: `?tag=a&tag=b` does not survive `parse`, and `build` writes what
`parse` saw. Writing repeats is the other direction and is supported — an **array** value in
`url.query` repeats its key, which is the only spelling `tag=a&tag=b` has.

**What `build` refuses.** An unknown key, because `{scheme: …, hots: …}` would otherwise
assemble a URL with no host in it and nothing downstream could see it (§17); a scheme that
is not one; a host holding `/`, `?`, `#`, `@` or a blank, since each would move the boundary
between the parts; a port outside `0..65535`, or one with no host to belong to; a password
with no user, and a user with no host to sit in front of. A host may hold a colon or a bracket only as an
IPv6 literal (`::1`, `[::1]`, `fe80::1%eth0`, judged by `net.ParseIP`): `example.com:443` is a
host and a port written in the field for the host, and bracketing it would build
`[example.com:443]` and call it a URL. `port` is an **Int** — a Float is refused rather than truncated, the way a decimal's
`scale` is (§12.15), because `8080.9` has no reading as a port. A query value may be a string, a number, a bool, nil or an array of those — a
nested dict is a type error, because `a[b]=1` and `a.b=1` are two framework conventions and
neither is the standard (D16).

---
### 12.18 The `test` module

`assert` has been in §12.1 from the beginning and was never a runner. A file of assertions
stops at the first one that fails, says nothing about the ones after it, and has no name to
put in a report — which is why the whole acceptance corpus of this language lives in Go
(§16) and a script of your own had nothing to be tested with. `include test` is the missing
half, and `mzs test` (§15) is the command that runs it.

```
include test

test.case("нормализация") { assert("  ДА ".lower.trim == "да") }
test.case("деньги")       { test.eq(decimal.times(decimal.of("10.00"), 3), decimal.of("30.00")) }
```

| Member | Signature | Semantics |
|---|---|---|
| `case` | `(name: string) { … } -> bool` | runs the block, records the case, prints one line, and answers whether it passed (`true` for a skip; `nil` when a host's filter left it out) |
| `eq` | `(actual: any, expected: any) -> nil` | raises when the two differ, with `inspect` of both in the message |
| `ne` | `(actual: any, unexpected: any) -> nil` | raises when the two are `==`: `expected a value other than 3` |
| `near` | `(actual: number, expected: number, eps: number = 1e-9) -> nil` | raises unless the two are equal or `abs(actual - expected) <= eps`; NaN is near nothing. `eps` below 0 is an `argument` error |
| `raises` | `(kind: string = nil) { … } -> dict` | runs the block and raises if it completes (`expected an error, got 42`) or, when `kind` is given (`""` included, which no error has), if the error is of another kind (`expected kind "json", got "type": …`). Answers the error dict a `try` handler binds (§8.11) |
| `skip` | `(reason: string) -> never` | ends the current case as *skipped*, not failed. Outside every case it ends the file, whose remaining cases are not run |
| `group` | `(name: string) { … } -> nil` | runs the block; the cases declared in it are reported as `name › case`, and groups nest |

**A case catches; the file keeps going.** `test.case` runs its block and holds on to
whatever it raised, so the case after a failure still runs and the report names both. What
it does not catch is what `try` does not catch either (§8.11): a timeout, a step budget and
`exit` end the file, because a Run that ran out of time has not failed a test — it has
stopped.

**`eq` exists for its message.** `assert(a == b)` can only say `assertion failed`;
`test.eq(a, b)` says `expected "нет", got "да"` — the same `inspect` spelling §12.1 gives
every other value. Equality is the language's own (§7.4), so `test.eq(1, 1.0)` passes
exactly as `1 == 1.0` does: a test that disagreed with `==` would be testing something no
program can observe.

**`raises` answers the error.** It catches what `try` catches and nothing more — a limit or
`exit` in its block still ends the Run — and hands back the dict a handler would bind, so a
test goes on to the message and the data instead of stopping at "it raised":

```
test.eq(test.raises("billing") { pay(order) }["data"]["short_by"], 30)
```

**`near` is for floats.** `0.1 + 0.2 == 0.3` is false wherever floats are IEEE (§12.15), so a
test of float arithmetic says how close is close enough. Equal values are near whatever
`eps` is, which is how an infinity is near itself; NaN is near nothing, itself included. Two
ints are compared as ints, so integers past 2^53 that round to one float are not near. A
Decimal is not a number to `near` — Decimal arithmetic is exact, and `eq` is its comparison.

**A skip is not a failure, and not an error.** `test.skip(reason)` leaves the case the way
`return` leaves a function: an `ensure` on the way out runs, and no `try` catches it, since
a skip that a handler swallowed would be a case that went on after it said it would not.
Outside a case it ends the file — a file that needs something the host did not provide says
so once at the top — and the file is not counted as broken.

**A group is naming, not isolation.** `test.group` prefixes the names of the cases in its
block and nothing else: there are no setup or teardown hooks — shared setup is a function
the cases call, cleanup is `ensure` — and a failure in the block outside a case ends the file
exactly as it would without the group.

**The report is a value, not a print.** Every case is recorded on the Run and comes back in
`Result.Tests` (§13.3), which is what `mzs test` counts, what decides its exit status, and
what an embedder reads to run its own scripts' tests. Each entry carries the case's `Name`,
its `Group`, its `Status` (`"pass"`, `"fail"` or `"skip"`), the `Err` it failed with, the
skip's `Reason`, the `Line` and `Col` of the `test.case` call and its `Elapsed` time; an
entry with `RestOfFile` set is not a case but the rest of a file skipped (a case may itself be
named `""`, so the name does not tell). The lines on stdout are for the
person watching:

```
ok   rounding › half up
skip rounding › bankers  (not implemented)
FAIL totals › with discount
     expected 30.00, got 29.99 (money_test.mzs:7:5)
```

**A runner may narrow and redirect, never change what a case does.** `Options.Test` (§13.2)
is how a host such as `mzs test` asks for a subset of cases (`Filter`, given the full name
`group › case`: a case it refuses is neither run nor recorded), for the Run to stop at the
first failure (`FailFast`: the Run ends with an error that wraps `ErrFailFast`, which nothing
catches), for no report lines on stdout (`Quiet`), and for what a case prints to be kept in
its `Output` instead of printed as it happens (`Capture`; the output of a failed case — of
every case under `Verbose` — is then printed under its report line; a passing case keeps its
`Output` only under `Verbose`, and each case's capture holds at most `MaxStringBytes`, ending
with `… (output truncated at N bytes)` when more was printed). A task started inside a
case prints into that case, and two cases running in two tasks keep their own output; what a
task prints after its case has ended goes to the case around it, or to Stdout. A case that
fails in a task under `FailFast` stops the Run too: no later case starts, code resuming from a
wait (`sleep`, `await`, `tasks.all`) or from a host call that gave the lock up stops before
its next statement, and the Run ends with `ErrFailFast` even
when nothing awaits the task. The zero value is the module as
described above.

The module needs nothing from the host — like `json` and `decimal`, the include is all of it
(§14.3).

---
### 12.19 The `csv` module

CSV is the commonest shape of the data a script is handed, and `split(",")` is not a parser
of it: it breaks on a quoted comma, on a `""` escape and on a line break inside quotes. The
module reads and writes RFC 4180, and needs nothing from the host — like `json` and `url`,
the include is all of it (§14.3).

```
include csv

csv.parse("id,name\n1,Ann\n")                   # [["id","name"],["1","Ann"]]
csv.parse(text, {header: true})                 # [{"id":"1","name":"Ann"}]
csv.rows(io.lines, {header: true})              # the same records, one at a time
  .filter { it["paid"] == "yes" }.count
csv.str(users)                                  # "id,name\n1,Ann\n" — a header from the keys
csv.line(["a", "b,c"])                          # "a,\"b,c\"" — one record, for io.append
```

| Member | Signature | Semantics |
|---|---|---|
| `parse` | `(s: string, opts: dict = {}) -> array` | every record of `s`: an array of arrays, or of dicts under `header` |
| `rows` | `(src: seq \| array \| string, opts: dict = {}) -> seq` | the same records, pulled one at a time (§12.14). `src` is a sequence of **lines**, as `io.lines` gives them, or one string; a quoted field that holds a line break takes as many lines as it spans |
| `str` | `(rows: array \| seq, opts: dict = {}) -> string` | the document, each record on a line ending in `"\n"`; dict rows write a header first |
| `line` | `(row: array, opts: dict = {}) -> string` | one record, with no line break |

**Options** are a dict, as `http` takes them; a key the module does not know is an
`argument` error that names the near miss, because a misspelt `sep` read silently would
make a semicolon file one column.

| Key | Default | Meaning |
|---|---|---|
| `sep` | `","` | one character, not a quote or a line break: `"\t"` for TSV, `";"` for the Excel of half of Europe |
| `header` | `false` | reading: `true` makes the first record the field names, and every later record a dict in that order (D11); an array names the columns of a file that has no header line. Writing: `true` writes a header, `false` none, and unset writes one when the rows are dicts; an array is the column order and the header line |
| `strict` | `true` | reading: a record whose field count differs from the first record's (or the header's) is an error. Without it, a short record is padded with nil and a long one keeps its extras — under their column index as the key, in a dict. Writing: a dict row missing a column is an error; without it, an empty field |
| `trim` | `false` | reading: spaces and tabs around an *unquoted* field are dropped, and may stand between a closing quote and the separator; a quoted field is kept as written, and a separator that is a space or a tab is never taken for one |
| `comment` | nil | one character; a line that starts with it is skipped |

**Reading.** A record ends at a line break outside quotes; `"\r\n"` is one line break, and
inside a quoted field it reads as `"\n"`. A blank line is no record, and a byte-order mark
at the very start is dropped — Excel writes one, and kept it would sit invisibly inside the
first header name. **Every value is a string:** a field has no type, and guessing one
(`"007"`, `"1e3"`, `"NULL"`) is the coercion §9.1 refuses; `int` and `parse_int` (§12.7)
are the caller's. An empty field is `""`, not nil. A header that names a field twice, or
leaves one unnamed, is an error before any record is read: two fields cannot share one
key, and dropping either is data loss.

**Writing.** A field is quoted when the reader could not read it back otherwise: it holds
the separator, a quote, `"\r"` or `"\n"`, begins or ends with a space or a tab, or begins
with the `comment` character; a quote inside is doubled. A record of one empty field is
written `""`, since nothing at all would read back as a blank line. A string is written as
it is and nil as an empty field; a Decimal is written as `decimal.str` writes it (§12.15),
because `str` of one is the JSON of its dict and no spreadsheet reads that as money; any
other dict or array is an `argument` error naming the row and the column; everything else
goes through `str`. Rows are all arrays or all dicts. Dict rows are written in the key
order of the first one, or of `header` when it is an array, and a row with a key that order
does not have is **always** an error naming the row and the key, because writing it would
drop data. A column is named by its key's text, so two keys written alike — `1` and `"1"` —
are an error too, as an empty key in the first row is: the header they make could not be
read back (§12.19, reading).

**Errors.** Malformed input is kind `csv` (§13.5) — a bare quote in an unquoted field, a
quoted field never closed, text after a closing quote, a header problem, a record of the
wrong width under `strict` — and the message names the line and the column of the input,
which `data` carries too: `{line: 2, col: 1}`. Like every kind but `limit` and `exit`, it is
caught by `try`.

**Limits.** `parse` charges every record and the array of them against `MaxCollection` and
the memory budget, and every field against `MaxStringBytes`; reading charges the step
budget by the size of the input. `rows` builds one record at a time, so a file larger than
any collection limit is readable in a loop, bounded by the step budget and the deadline
(§14.1).

### 12.20 The `path` module

`path` takes file names apart and puts them together. It is **purely lexical and always
`/`**: no member looks at a filesystem, the working directory or the platform, so every
answer depends on the arguments alone (D15), and the module needs no host option. How a
`/` name becomes the platform's own, and which names a script may reach at all, is the
`FileSystem`'s business (§12.13).

```
include path
path.join("in", name)            # "in/report.json" — one separator, cleaned
path.ext("a/b.tar.gz")           # ".gz"
path.stem("a/b.tar.gz")          # "b.tar"
```

| Member | Signature | Semantics | Example |
|---|---|---|---|
| `join` | `(*parts: string) -> string` | joined with `/` and cleaned; empty parts are dropped, and joining nothing is `""`. Built a part at a time, and refused as soon as the cleaned result so far passes `MaxStringBytes` | `path.join("a", "b")` |
| `dir` | `(p: string) -> string` | everything before the last element, cleaned; `"."` when there is none. The last element goes first, so `dir("a/b/..")` is `"a/b"` | `path.dir("a/b.txt")` |
| `base` | `(p: string) -> string` | the last element, without trailing `/`s; `"."` for `""` and `"/"` for `"/"` | `path.base("a/b.txt")` |
| `ext` | `(p: string) -> string` | the last `.suffix` of `base`, with the dot; `""` when there is none or the name's only dot is its first character (`.gitignore`) | `path.ext("b.tar.gz")` |
| `stem` | `(p: string) -> string` | `base` without `ext`, so `stem(p) + ext(p) == base(p)` | `path.stem("b.tar.gz")` |
| `clean` | `(p: string) -> string` | `.`, `..` and doubled separators resolved lexically; `"."` for `""` | `path.clean("a//b/../c")` |
| `split` | `(p: string) -> array` | the elements of `clean(p)`: `"a/b/c"` → `["a","b","c"]`, `"/a"` → `["/","a"]`, `"."` → `[]` | `path.split("a/b")` |
| `rel` | `(p: string, base: string) -> string \| nil` | `p` relative to `base`, so `join(base, rel(p, base)) == clean(p)`; `nil` when one is rooted and the other is not, or `base` climbs further with `..` than `p` does | `path.rel("a/b/c", "a")` |
| `is_abs` | `(p: string) -> bool` | starts with `/` | `path.is_abs("/etc")` |
| `match` | `(pattern: string, name: string) -> bool` | a shell glob over one name: `*`, `?` and `[a-z]` within an element, an element `**` across any number of them | `path.match("**/*.mzs", p)` |

**`match`.** `*` and `?` match within one element, `[a-z]` and `[^a-z]` are character
classes and `\` escapes, as in Go's `path.Match`; an element that is exactly `**` matches
any number of elements, none included, so `**/*.mzs` matches `a.mzs` and `src/lib/a.mzs`.
The name is matched as written, not cleaned: a directory `io.walk` yields as `src/lib/`
ends in an empty element, which `**` matches and `*.mzs` does not. A malformed pattern is
an `argument` error whatever the name is. The match never backtracks across elements, and
it is charged before it starts: a step per pair of pattern and name elements, plus one per
64 pairs of pattern and name bytes for the work inside an element. Because `match` is a keyword it is only ever
reached as `path.match(…)`, which `MethodName` admits (§4).

`io.walk(dir).filter { path.match("**/*.mzs", it) }` is the glob, lazily; there is no
`io.glob`.

### 12.21 The `args` module

`args` turns `$ARGV` (§15) into a dict of typed flags, from one dict that declares them,
and prints `--help` from the same dict. It reads `$ARGV` and nothing else, so it needs no
host option. A host that binds no `$ARGV` gets the defaults back.

```
include args
opt = args.parse({
  width:   {default: 800, help: "target width in pixels"},
  quality: {default: 0.85, short: "q"},
  force:   {default: false, short: "f"},
  tag:     [],
}, {usage: "resize [flags] <file>…", min: 1})
opt["width"]            # 800, or what --width said, as an int
opt["rest"]             # the positionals
```

| Member | Signature | Semantics | Example |
|---|---|---|---|
| `parse` | `(spec: dict, opts: dict = {}) -> dict` | parses `$ARGV`, or `opts["argv"]`, against `spec`. The result has every flag by its spec key, in spec order, then `rest`, the positionals | `args.parse({n: 1})["n"]` |
| `usage` | `(spec: dict, opts: dict = {}) -> string` | the text `--help` prints | `eprint(args.usage(spec))` |

**The spec.** Each key is a flag, letters, digits and `_` starting with a letter. On the
command line `_` is written `-`, so `dry_run` is `--dry-run`. `rest` and `help` cannot be
flags. The value is the flag's entry, a dict with any of `default`, `help` (a string),
`short` (one letter or digit, not `h`) and `required` (a bool). Any other value is
shorthand for `{default: value}`, so `{width: 800, force: false}` is a whole spec. The
**kind of the default decides the conversion**:

| Default | On the command line | Value |
|---|---|---|
| `false` / `true` | `--force`, `--no-force`, `--force=true`, `--force=false` | bool |
| an int | `--width 800`, `--width=800` | int, read as `parse_int` reads it (§12.7) |
| a float | `--quality 0.5` | float, read as `parse_float` reads it |
| a string | `--name x` | string |
| an array of strings | `--tag a --tag b`, each occurrence appended | array of strings; the default when the flag is absent |
| `nil`, or no default | `--out x` | string, or `nil` when absent |

A `required` flag has no default, takes a string, and its absence is a usage error. Any
other default kind is a `type` error. A mistake in the spec or the options, such as an
unknown key, a duplicate `short`, a bad kind, or a flag `no_x` beside a bool `x` (both
would answer to `--no-x`), is an ordinary error of the script's,
`argument` or `type`. The person at the command line cannot fix it, so `exit` (below) does
not apply to it.

**The command line.** Flags and positionals may be mixed, and `--` ends the flags. A
non-bool flag takes the next argument as its value whatever it looks like, so
`--width -5` and `--out --x` work. A positional that starts with `-` is written after
`--`. A short bool combines with the ones after it (`-fv`); the last short in a cluster
may take a value, attached (`-q0.5`, `-q=0.5`) or as the next argument. A flag given twice
keeps the last value, except a repeated flag, which collects them all. `-h` and `--help`
are always there.

**The options.** `argv` (an array of strings, in place of `$ARGV`), `usage` (the synopsis
after `usage: `), `name` (the program name that starts an error line; by default the first
word of `usage`), `min` and `max` (how many positionals), and `exit` (default `true`). An
unknown option is an `argument` error with the near miss, as in csv (§12.19).

**Failure.** A usage error is an unknown flag (with the near miss: `unknown flag --widht
(did you mean --width?)`), a value that does not convert, a flag missing its value, a
value given to `--no-x`, an absent required flag, or a positional count outside
`min`..`max`. By default `parse` writes `name: message`, then the usage, to stderr and
ends the Run with `exit(2)`; `--help` writes the usage to stdout and ends it with
`exit(0)`. Those are the CLI's own statuses (§15), so a script's usage errors read like
mzs's own. With `{exit: false}`, `parse` writes nothing and raises an `argument` error
instead, whose `data` is `{flag, reason}`. `flag` is the flag as typed, the long spelling
(`--out`) of a required flag that was not given, or `nil` for a positional count. `reason` is one of `unknown`, `bad_value`, `needs_value`,
`takes_no_value`, `required`, `too_few`, `too_many` and `help`, so a host or a test can
tell them apart.

**The usage text** is the synopsis (`usage: <usage>`, or `usage: <name> [flags]` when
only a name is known), then `flags:` and one aligned row per flag, `-h, --help` first. A
row shows the short, the long spelling with `<int>`, `<number>` or `<string>` for a flag
that takes a value, `--[no-]x` for a bool whose default is `true`, and then the help text
and the default.

## 13. Go API

Import path `mzs` (module root). Everything below is the **normative public surface** for
*embedders*: a host program uses only these names.

The root package additionally exports the standard-library registration seam that §18
mandates — `Method`, `RegisterMethod`, `LookupMethod`, `HasMethod`, `MethodNames`,
`Builtin`, `RegisterBuiltin`, `LookupBuiltin`, `BuiltinNames`, `RegisterModuleFunc`,
`RegisterModuleConst`, `SetModuleGate`, `ModuleNames`, `KAny`, `KRange`, and the wider
`Ctx` the method tables need. Those exist so each stdlib file installs its own rows from
an `init()` without any file owning a shared table by hand. They are stable, but they are
an implementation seam, not part of the embedding contract, and a host has no reason to
call them — extend the language with `Register`/`RegisterModule` instead.

### 13.1 Values

```go
package mzs

type Kind uint8

const (
    KNil Kind = iota
    KBool
    KInt
    KFloat
    KString
    KRegex
    KArray
    KDict
    KFunc
    KTime
    KRange   // §12.10: type(r) == "range", but r.is("array") is true
    KTask    // §8.14: what an `async fn` call returns
    KSeq     // §12.14: type(s) == "seq", and s.is("array") is false
    KAny     // not a value kind; the key of the universal method table (§12.1)
)

func (k Kind) String() string // "nil","bool","int","float","string","regex","array","dict","function","time","range","task","seq"

// Value is an immutable handle. Copying a Value is free and safe.
// Array/Dict/Func values are references: copies alias the same underlying data.
type Value struct{ /* unexported */ }

// Constructors
func Nil() Value
func Bool(b bool) Value
func Int(i int64) Value
func Float(f float64) Value
func Str(s string) Value
func Regex(pattern, flags string) (Value, error)
func Array(elems ...Value) Value
func Dict(pairs ...Value) Value             // pairs: k1, v1, k2, v2, ... (panics on odd count)
func Fn(name string, arity int, f HostFunc) Value

// Inspection
func (v Value) Kind() Kind
func (v Value) IsNil() bool
func (v Value) Truthy() bool                 // §7.3
func (v Value) Bool() bool                   // false unless KBool
func (v Value) Int() int64                   // int() semantics, never panics
func (v Value) Float() float64               // to_f semantics, never panics
func (v Value) Str() string                  // str() semantics, never panics
func (v Value) String() string               // == Str(); implements fmt.Stringer
func (v Value) Inspect() string
func (v Value) Len() int                     // 0 for scalars
func (v Value) TypeName() string             // what type(x) returns: the kind, or the record's name (§7.8)
func (v Value) Equal(o Value) bool           // §7.4 ==

// Collections (nil-safe; no-ops / zero values off-kind)
func (v Value) Index(i int) Value            // Array/String
func (v Value) Get(key Value) Value          // Dict
func (v Value) Set(key, val Value)           // Dict (mutates)
func (v Value) Append(vals ...Value)         // Array (mutates)
func (v Value) Keys() []Value                // Dict, insertion order
func (v Value) Elems() []Value               // Array (copy-on-return is NOT performed; do not retain)

// Go interop
func (v Value) Interface() any               // nil,bool,int64,float64,string,*regexp-ish,[]any,map[string]any(ordered→dict),func
func From(x any) (Value, error)              // reflect-based; supports scalars, []T, map[string]T, json.RawMessage, encoding/json-compatible structs
func MustFrom(x any) Value
func (v Value) MarshalJSON() ([]byte, error)
func (v *Value) UnmarshalJSON(b []byte) error
```

`From` maps every Go integer kind to `Int`, with one exception that D9 decides: a `uint`
or `uint64` above `math.MaxInt64` has no `Int`, so it becomes a `Float` — the same
promotion an overflowing `+` performs, and never a wrap into a negative. `uint8`,
`uint16` and `uint32` always fit.

### 13.2 Options

```go
type Options struct {
    // Semantics
    StrictWarnings  bool          // promote Program.Warnings to compile errors
    AllowWarnings   []string      // warning codes (§17) dropped before StrictWarnings sees them
    Coverage        *Coverage     // counts the statements and branches each Run executes (§15.2)
    Profile         bool          // record where each Run's steps go, as Result.Profile (§15.5)

    // Resource limits (0 means "use the default")
    Timeout         time.Duration // wall clock per Run. Default 1s. 0 disables (not recommended).
    StepBudget      int64         // interpreter steps per Run. Default 5_000_000. -1 disables.
    MaxDepth        int           // call/recursion depth. Default 200.
    MaxTasks        int           // tasks of one Run unfinished at once (§8.14). Default 64. -1 forbids them.
    MaxCollection   int           // max elements materialised by one operation. Default 1_000_000.
    MaxStringBytes  int           // max size of a single produced string. Default 8 << 20.
    MaxMemory       int64         // bytes held live in script values at once (§14.2). Default 64 << 20; <0 disables.
    RegexSteps      int           // backtracking budget per regex call (§11.2). Default 200_000.
    MaxRegexBytes   int           // longest pattern a Run may compile while it runs (§11.4). Default 4096.
    RegexCacheSize  int           // runtime regex cache entries, per *Interp; also bounded to 8 MiB. Default 256.
    ProgramCache    int           // compiled-source LRU for Eval(). Default 512. 0 disables.

    // Capabilities (all nil/false by default => deterministic, sandboxed)
    Stdout          io.Writer     // print/say/debug sink. nil => discard.
    Stderr          io.Writer     // warnings. nil => discard.
    Now             func() time.Time // enables now()/time.now/date.today
    Rand            *rand.Rand       // enables rand()/uuid()/sample/shuffle
    CryptoRand      io.Reader        // enables crypto.random (§12.16); never the same source as a seeded Rand
    EnableTime      bool             // installs the time/date modules (needs Now for now/today)
    ModuleLoader    ModuleLoader     // enables `include x from "path"` (§12.8); nil => error
    CompileIncludes bool             // Compile reads top-level includes for their records' fields (§7.8); false => never
    FS              FileSystem       // installs the io module (§12.13); nil => `include io` is an error
    FSMutations     bool             // lets io.rm/io.mkdir/io.mv exist when FS can do them (§12.13); false => absent
    Stdin           io.Reader        // what io.stdin drains, io.lines streams and input() pulls (§12.13, §12.1). nil => ""
    Env             func(string) string // answers io.env. nil => every name is unset
    Location        *time.Location   // default zone for in_time_zone/strftime. Default time.UTC.
    Test            TestOptions      // how a test runner wants the test module to report (§12.18); zero => as a script sees it
}

type TestOptions struct {
    Filter   func(name string) bool // run only the cases whose full name it accepts; nil => every case
    FailFast bool                   // end the Run at the first failed case, with an error wrapping ErrFailFast
    Quiet    bool                   // no report lines on Stdout; Result.Tests is the report
    Capture  bool                   // keep what a case prints in TestCase.Output (at most MaxStringBytes), not on Stdout
    Verbose  bool                   // under Capture, print a passing case's output under it too
}

func DefaultOptions() Options
```

There is **no** option that enables process access, and no `system`, `exec` or `spawn`
anywhere; such a capability can only be added by the host through `Register` (§13.4).
Filesystem access is an option — `FS` — but not an implementation: the interface is
declared here and the package contains no code that opens a real file, so *the host*
decides what a path may name and what it may read. `ModuleLoader` works the same way, and
for the same reason.

```go
type ModuleLoader func(from, path string) (resolved string, src string, err error)

type FileSystem interface {
    Open(name string) (io.ReadCloser, error)
    Create(name string) (io.WriteCloser, error)   // truncate or create
    Append(name string) (io.WriteCloser, error)   // create when absent
    Stat(name string) (exists bool, size int64, dir bool, err error)
    List(dir string) ([]string, error)
}

// Optional. Each backs one io member, which exists only when FS implements it — and, for
// the first three, only when FSMutations is also true (§12.13).
type FileRemover interface { Remove(name string) error }          // io.rm: a file, an EMPTY directory or a link
type DirMaker    interface { MkdirAll(name string) error }        // io.mkdir: and its parents; existing is fine
type FileMover   interface { Rename(from, to string) error }      // io.mv: replaces a file at to
type LinkStater  interface {                                      // io.walk
    Lstat(name string) (exists bool, size int64, dir, link bool, err error)
}
```

For `ModuleLoader`, `from` is the name of the including program and `path` is the string
the script wrote; the loader returns the resolved name — the key the per-Run module cache
uses, so two spellings of one file load once — and its source.

`CompileIncludes` makes the compile step call the loader too, once per `include … from` at
the top level of the file, and parse what it returns for the records the module exports
(§7.8). A program `Compile` returns from its cache (§13.3) was compiled already and is
reused as it is, so a cache hit calls nothing. A name the file includes more than once at
the top level is not read at all: which module it holds depends on when a body runs.
It is off by default because nothing promises that a loader answers a second read the
way it answered the first — one may hand out a one-time token, count reads, or fetch from
somewhere that changes. A host whose loader is a plain file read can turn it on.

For `FileSystem`, a name arrives exactly as the script spelled it (§12.13). A missing file
is an ordinary `error`, which the script sees as a catchable error; `Stat` reports a name
that is not there as `(false, 0, false, nil)`, because not being there is an answer and not
a failure.

The four optional interfaces never change `FileSystem`, so an implementation written
against it compiles unchanged and gains nothing it did not opt into. `Remove` reports a
name that is not there as an error for which `errors.Is(err, fs.ErrNotExist)` holds, as
`os.Remove` does, and `io.rm` answers `false` for it. `Lstat` is `Stat` for the name itself:
`link` is true when the name is a symbolic link, and then `dir` and `size` describe the
link, not its target. `io.walk` never descends into a name `Lstat` reported as a link, which
is the whole guarantee on a tree that does not change while the walk runs. A directory
replaced by a link between `Lstat` and `List` can still be entered if `List` follows links;
a host that must hold the rule against concurrent changes needs a `List` that follows no
link in **any** component of the path. `O_NOFOLLOW` covers the last component only, and an
`os.Root` confines a walk to its tree but still follows links that stay inside it, so
neither is enough alone; on Linux it means opening each component in turn with
`openat(…, O_NOFOLLOW | O_DIRECTORY)` from the one before, or `openat2` with
`RESOLVE_NO_SYMLINKS`. Other cycles — a bind mount of an ancestor — are not links, and are
the host's to bound.

`FSMutations` is separate from the interfaces on purpose: Go interfaces are satisfied
implicitly, and a `FileSystem` that has a `Remove` method for reasons of its own must not
hand scripts `io.rm` on upgrade. The field is the deliberate act, and false is the zero
value.

Network access is the one thing with no switch at all: `http` (§12.11) is installed
unconditionally, which is the one thing the zero `Options` grants beyond pure computation.
A host that must not grant it calls `Unregister("http")` — which also works on `io`, for a
host that installed an `FS` and wants to take it back for one interpreter.

### 13.3 Interpreter, programs, runs

```go
type Interp struct{ /* unexported; safe for concurrent use */ }

func New(opts Options) *Interp

// Compile parses and compiles. The returned *Program is immutable and may be run
// concurrently from many goroutines. name is used in diagnostics.
func (in *Interp) Compile(name, src string) (*Program, error)

// Eval compiles (via the program cache) and runs in one call.
func (in *Interp) Eval(ctx context.Context, src string, vars map[string]Value) (Value, error)

// Run executes a compiled program with a fresh, isolated globals table seeded from vars.
func (in *Interp) Run(ctx context.Context, p *Program, vars map[string]Value) (Value, error)

// RunResult additionally returns the mutated globals (for set_var-style blocks) and stats.
func (in *Interp) RunResult(ctx context.Context, p *Program, vars map[string]Value) (Result, error)

type Result struct {
    Value   Value
    Globals map[string]Value // final state of $vars, including ones the script created
    Steps   int64
    Elapsed time.Duration
    Tests   []TestCase       // one per `test.case`, in the order they ran (§12.18); empty otherwise
    PeakMemory int64         // the most any memory walk found live, in bytes (§14.2); 0 when none ran
    Profile *Profile         // where the steps went, when Options.Profile is set (§15.5); nil otherwise
}

type TestCase struct {
    Name      string        // "" for the rest of a file skipped (see RestOfFile)
    Err       error         // nil when the case passed or was skipped
    Elapsed   time.Duration
    Status    string        // TestPass, TestFail or TestSkip: "pass", "fail", "skip"
    Group     []string      // the test.group names around the case, outermost first
    Reason    string        // what test.skip said
    Line, Col int           // where test.case was called; for the rest of a file skipped, where test.skip was
    Output    string        // what the case printed, under Capture: a failed case's always, others' under Verbose; at most MaxStringBytes
    RestOfFile bool         // not a case: the rest of a file skipped by test.skip outside every case
}

func (t TestCase) Passed() bool    // not failed: a skipped case counts as passed
func (t TestCase) FullName() string // "group › case", as the report prints it

type Program struct{ /* unexported */ }

func (p *Program) Source() string
func (p *Program) Name() string
func (p *Program) Warnings() []Warning
func (p *Program) String() string // pretty-printed AST, for --ast
```

Concurrency contract: one `*Interp` may serve unlimited concurrent `Run`s and `Compile`s. `Register`,
`SetGlobal` and option mutation are **not** safe after the first `Run`, nor while a `Compile` runs on
another goroutine, because a compilation reads the names they change; do all setup first.

### 13.4 Host functions and globals

```go
type HostFunc func(c *Ctx, args []Value) (Value, error)

// Ctx is the per-call handle given to host functions.
type Ctx struct{ /* unexported */ }

func (c *Ctx) Context() context.Context
func (c *Ctx) Interp() *Interp
func (c *Ctx) Arg(i int) Value            // Nil() when out of range
func (c *Ctx) NArgs() int
func (c *Ctx) Global(name string) Value   // "$x" or "x"
func (c *Ctx) SetGlobal(name string, v Value)
func (c *Ctx) Call(fn Value, args ...Value) (Value, error) // invoke a script function (e.g. a closure argument)
func (c *Ctx) Errorf(format string, a ...any) error        // positioned script error
func (c *Ctx) Step(n int64) error                          // charge n steps; returns ErrBudget when exhausted
func (c *Ctx) Blocking(f func())                           // run f with the interpreter released (§8.14)

// Registration (before the first Run)
func (in *Interp) Register(name string, arity int, f HostFunc)      // global function; arity -1 = variadic
func (in *Interp) RegisterModule(name string, members map[string]Value) // e.g. "http"
func (in *Interp) SetGlobal(name string, v Value)                   // a default $var for every Run
func (in *Interp) Unregister(name string)                           // remove a builtin (e.g. drop eval)
```

Host functions must not block indefinitely; they receive `c.Context()` and are expected to
honour it. That context carries the Run's deadline (`Options.Timeout`) as its own, with
`ErrTimeout` as its `context.Cause`, so a request made with it ends when the Run's time does.
A host function that returns an error surfaces as a catchable script error unless it wraps
`ErrFatal` — or unless the Run's limits are what it ran into: a function that returns the
context's error after the deadline or a cancel ends the Run with that limit, which `try` does
not catch.

A host function that *does* wait — on a socket, on a queue — should wrap the wait in
`c.Blocking`, which hands the interpreter to the Run's other tasks until it returns
(§8.14). The closure must touch no `Value`, no global and no `Ctx` method: outside the
lock, that is the one data race the design cannot prevent. `http.get` is written this way,
which is why N requests in N tasks overlap. The limits of §14.1 are checked as soon as the
closure returns: a wait that outlived the deadline, or that the context ended, ends the Run
at that call, whatever the function then returns. Nothing can interrupt a closure that
ignores the context, but no statement of the script runs after it.

### 13.5 Errors

```go
var (
    ErrTimeout    = errors.New("mzs: execution timed out")
    ErrBudget     = errors.New("mzs: step budget exceeded")
    ErrDepth      = errors.New("mzs: max call depth exceeded")
    ErrMemory     = errors.New("mzs: memory budget exceeded") // MaxMemory, §14.2
    ErrCanceled   = errors.New("mzs: canceled")
    ErrRegexLimit = errors.New("mzs: regex limit exceeded")  // RegexSteps or MaxRegexBytes; catchable, §11
    ErrFatal      = errors.New("mzs: fatal")       // wrap to make a host error uncatchable
    ErrExit       = errors.New("mzs: exit")        // the `exit` builtin, §12.1
    ErrFailFast   = errors.New("mzs: a test case failed under fail-fast") // Options.Test.FailFast, §12.18
)

type Error struct {
    Kind    string // "syntax" | "name" | "type" | "argument" | "index" | "key" |
                   // "zero-division" | "regex" | "json" | "decimal" | "csv" | "http" | "io" |
                   // "timeout" | "canceled" | "raise" | "limit" | "exit" | "internal"
                   // — or a name the script chose, §8.11
    Msg     string
    File    string
    Line    int
    Col     int
    Stack   []Frame        // innermost first
    Data    Value          // payload from raise(dict); the status from exit(code)
    wrapped error
}

func (e *Error) Error() string  // "script.mzs:3:12: type: cannot add int to string"
func (e *Error) Unwrap() error

// ExitCode reports the status an exit(code) asked for, and false for every other error
// — including a script that failed on its own. A host that has a process to end asks
// here first; one that does not treats an exit as the end of the Run and nothing more.
func ExitCode(err error) (code int, ok bool)

type Frame struct { Fn, File string; Line, Col int } // a call site: Fn was called from File:Line:Col (§8.11)

func FormatTrace(stack []Frame) []string // the CLI's rendering of a stack (§15); diagnostic text, not a format

type Warning struct { Msg string; Line, Col int }
```

`Compile` returns `*Error` with `Kind == "syntax"` (and may return a multi-error joined with
`errors.Join` when recovery found several). `Run` never panics; a recovered internal panic
becomes `Kind == "internal"` and is reported with the Go stack in `Msg` when
`Options.StrictWarnings` is set.

`Kind == "exit"` is the one error that is not a failure: `exit(code)` (§12.1) ends the Run
the way a limit does — nothing catches it, and it always reaches the host — but it says the
program is finished rather than broken. Nothing in the library calls `os.Exit`; a script
inside a bot cannot end its process, and what the status means is the host's decision.

**The kinds, and where each is born.** The list is closed for the runtime: a failure the
language produces is always one of these, which is what makes `match e["kind"]` a decision
over a known set (§8.11).

| Kind | Born at |
|---|---|
| `syntax` | `Compile` — a parse or resolve failure; a script never sees one (§9.3) |
| `name` | an undefined variable, function, method or module member (§17) |
| `type` | an operand or receiver of the wrong kind (§8.3, §9.1) |
| `argument` | an arity or argument-shape failure, in a builtin, a stdlib row or a call (§8.7) |
| `index` | a position out of range, and a destructuring length mismatch (§8.15) |
| `key` | a key that is not in the dict — `fetch` (§12.4) |
| `zero-division` | integer `/` or `%` by zero (§8.3) |
| `regex` | a pattern that does not compile (§12.6); a call over its `RegexSteps`, a pattern over `MaxRegexBytes` (§11) |
| `json` | `json.parse` on bad input, and a value `json` cannot encode (§12.8) |
| `decimal` | text that is not a decimal, a result past the width, a division with no exact form (§12.15) |
| `csv` | input that is not well-formed CSV, a header that names a field twice or not at all, a record of the wrong width (§12.19) |
| `http` | a transport failure, and a body over the cap (§12.11, §14.2) |
| `io` | a filesystem or stream failure, and a read over the cap (§12.13, §14.2) |
| `timeout` | `t.timeout(d)` — the limit the *script* set on a wait ran out (§12.12) |
| `canceled` | awaiting a task the script cancelled, with `t.cancel` or by losing a `tasks.race` (§12.12) |
| `raise` | `raise` and `assert` (§12.1) |
| `limit` | a timeout, the step budget, the depth limit, a size cap, a cancellation (§14.1) |
| `exit` | `exit(code)` (§12.1) |
| `internal` | a recovered panic — a bug in mzs (A7) |

A script may put a kind of its own on an error it raises (§8.11), so a host switching on
`Kind` needs a default branch. Four are refused to a script and mean exactly what the table
says wherever a host sees them: `syntax`, `limit`, `exit` and `internal`.

**Which limit it was** is `errors.Is`. Every `limit` error wraps the sentinel of the limit
that ended the Run: `ErrTimeout` (the deadline), `ErrBudget` (the step budget, and a size
cap — `MaxCollection`, `MaxStringBytes`), `ErrMemory`, `ErrDepth`, and `ErrCanceled` for the
context, which also wraps what the context said (`context.Canceled`, `context.DeadlineExceeded`
or the host's own cause) — and a context whose deadline passed is `ErrTimeout` as well. The
regex limits of §11 end one call and not the Run, so they are catchable `regex` errors; they
wrap `ErrRegexLimit` and `ErrBudget`, and `ErrRegexLimit` is how a host tells one from the
Run's own budget.

### 13.6 `mzs/engine` — the morzebot adapter

```go
package engine // import "mzs/engine"

// Engine is safe for concurrent use and caches compiled programs.
type Engine struct{ /* unexported */ }

type Options struct {
    Timeout    time.Duration // default 1s (the ruby path used 5s)
    CacheSize  int           // compiled-expression LRU, default 1024
    Stdout     io.Writer     // for say/print inside scripts; default io.Discard
    Stderr     io.Writer     // for eprint/eprintln inside scripts (§12.1); default io.Discard
    Now        func() time.Time
    Rand       *rand.Rand
}

func New(o Options) *Engine
func Default() *Engine // Options{} zero value, i.e. 1s timeout, no clock, no rand

// --- the three functions morzebot's pkg/engine/eval must forward to ---

// Bool evaluates expr for a condition block. Any error (syntax, runtime, timeout)
// returns (false, err); condition.go treats a non-nil error as "no match".
func (e *Engine) Bool(ctx context.Context, expr string, vars map[string]string) (bool, error)

// String evaluates expr for need_eval_* fields and stringifies the result.
// A compile error returns the source text unchanged, so a need_eval accidentally
// enabled on plain text sends that text instead of failing (§9.3).
// A nil result is ErrNilResult, so an empty bubble is never sent.
func (e *Engine) String(ctx context.Context, expr string, vars map[string]string) (string, error)

// Value evaluates expr and returns the raw value, for need_eval_buttons
// (an array of dicts that the caller serialises into an inline keyboard).
func (e *Engine) Value(ctx context.Context, expr string, vars map[string]string) (mzs.Value, error)

// Package-level conveniences that use Default():
func Bool(ctx context.Context, expr string, vars map[string]string) (bool, error)
func String(ctx context.Context, expr string, vars map[string]string) (string, error)
func Value(ctx context.Context, expr string, vars map[string]string) (mzs.Value, error)
```

Behaviour of `engine.Engine`, precisely:

1. `mzs.Options{EnableTime: true, Timeout: o.Timeout, StepBudget: 5e6}`.
2. `vars` (`map[string]string`) is lifted to `map[string]Value` with `mzs.Str`; keys are
   normalised to the `$`-prefixed form. Values are therefore **strings**, and expressions
   convert explicitly (§9.1).
3. Compiled programs are cached by source text alone. Values never enter the cache key,
   because they are bound and never substituted — a hot dialogue compiles once.
4. `Bool` returns `res.Truthy()`.
5. `String` returns `mzs.Value.Str()`, returns `ErrNilResult` when the result is `KNil`, and
   returns the source text unchanged when `Compile` fails.
6. Timeouts return an error wrapping `mzs.ErrTimeout`; callers keep their existing
   "error ⇒ fall back" behaviour unchanged.

### 13.7 Usage sketch

```go
in := mzs.New(mzs.Options{Timeout: time.Second, Stdout: os.Stdout})
in.Register("http_get", 1, func(c *mzs.Ctx, a []mzs.Value) (mzs.Value, error) {
    return mzs.Str(fetch(c.Context(), a[0].Str())), nil
})
prog, err := in.Compile("cond#12", `$__sent.lower.trim == "оператор"`)
if err != nil { return err }
v, err := in.Run(ctx, prog, map[string]mzs.Value{"$__sent": mzs.Str("  ОПЕРАТОР ")})
// v.Truthy() == true
```

---

## 14. Resource limits, determinism, sandboxing

### 14.1 Interruption

The evaluator increments a step counter on every AST node visit, every loop iteration, every
method call, and every regex match attempt. Every `stepCheckInterval` (default 1024) steps it
checks:

1. `ctx.Err()` → return `ErrCanceled`;
2. wall clock against `Timeout` → `ErrTimeout`;
3. the step counter against `StepBudget` → `ErrBudget`.

Because the check is inside the node loop, a `while true { }` and a pathological regex are
both interrupted **mid-loop**, not merely between statements. A regex call is inside the
loop too: its backtracking is charged as steps while it searches (§11.2), so one call can
neither outlast `Timeout` nor spend more than `StepBudget`.

A host function is the one thing the loop cannot see into, so the deadline goes to it
instead: `Ctx.Context()` carries it, and the limits are checked again the moment a
`Ctx.Blocking` wait returns (§13.4). No timer per Run (one
`time.Time` deadline comparison), no `runtime.Goexit`, and no goroutine unless the script
asked for one with `async fn`.

Tasks change none of it and share all of it: one counter, one deadline, one context for the
whole Run (§8.14). The one addition is that *waiting* is checked too — an `await`, a `sleep`,
a `tasks.all`/`tasks.race` and the join at the end of a Run all wake on the deadline and on
`ctx.Done()`, so no wait can outlive the limits the host set. A pause is therefore spent from
the Run's clock rather than added to it, and a task carries a context of its own so that
`t.cancel` can end that one wait without touching the Run (§12.12).

A lazy sequence is inside all of this, not beside it: every source of §12.14 charges one
step per element it hands out, so a chain that never ends — an endless generator, a `filter`
whose predicate never fires — is interrupted exactly as a `while true` is, and by the same
three checks.

Limits are **not catchable** by `try` (§8.11).

### 14.2 Memory

`MaxCollection` bounds any single operation that materialises elements (`array`, `map`,
`*`, `flatten`, `range`, `split`, `matches`, `each_slice`). `MaxStringBytes` bounds string
construction (`*`, `+`, `join`, `replace`, interpolation). Exceeding either raises
`Kind == "limit"` and is not catchable.

A `seq` (§12.14) is the value that materialises nothing: its lazy rows allocate one element
at a time, and the cap is charged by the two terminals that build something — `array`
against `MaxCollection`, `join` against `MaxStringBytes`. That is what makes an input larger
than either limit processable rather than merely refusable, and it costs the limits nothing:
what bounds a lazy pipeline is §14.1, one step per element.

The two members that read from *outside* the process are the exception, and only in how
they report: an HTTP response (§12.11) and a file or a stdin bigger than `MaxStringBytes`
(§12.13) raise an ordinary catchable error of kind `http` or `io` naming what was too big.
Neither is `Kind == "limit"`, and that is the point. The size is a property
of what the world handed over rather than of the script's own arithmetic, so `try` is the
right tool for it, and nothing is evaded by catching it — the reader stops at the limit
either way and the bytes are never buffered.

Recursion is bounded by `MaxDepth`; the Go stack is never allowed to overflow.

**The live set is bounded too.** `MaxMemory` (default 64 MiB; negative disables) bounds the
bytes a Run holds *live* in script values at once, which is what the two per-operation caps
cannot: a million 1 MB strings in one array break neither of them. Exceeding it ends the Run
with `ErrMemory`, `Kind == "limit"` — not catchable, and no `ensure` runs (§8.11). In a task
it ends the Run too, whether or not the program awaits that task (§8.14):

```
-e:2:24: limit: memory budget exceeded (64.85 MiB live, the limit is 64 MiB)
```

The bound is enforced by **accounting**, never by asking the Go runtime, so it is the same on
every run of the same program (D15) and it is one Run's, not the process's:

1. **Charging** is pessimistic and cheap. Every step is charged a fixed allowance (64 bytes),
   because the stdlib already charges steps in proportion to its work (§14.1) and the work
   is what allocates. The operations that build something large in one go — `+` and `*` on
   strings and arrays, `push`, `concat`, `insert`, `unshift`, a range made into an array,
   interpolation, `replace`, padding, `json` encoding, writing past an array's end — are
   charged their exact size before they allocate.
2. **Release** is a reachability walk. When the charged total crosses a threshold, the Run
   sums what it can actually reach — the globals, the loaded modules, every executing scope
   (and so every closure's captured scope), the arguments of every call in progress, the
   values the evaluator and the stdlib hold while they call back into the script, and the
   same for every live task — and the total becomes that sum. A program that allocates and
   drops therefore runs forever under the budget; a program whose live set grows ends.
3. The walk runs with **slack**: after a walk that finds `L` live bytes, the next one waits
   until another `max(MaxMemory − L, MaxMemory / 8)` has been charged, so the live set may
   overshoot the budget by up to an eighth before the walk that ends the Run, and every walk
   is paid for by at least `MaxMemory / 8` charged bytes. A single charge that crosses the
   threshold walks *first*, so one allocation larger than what is left is refused without
   being made.

What a value weighs is an **estimate**, never less than its payload: a string its bytes; an
array its capacity × the size of a `Value` (48 bytes on a 64-bit host); a dict its keys and
values plus an index entry each; a scope its slots and names; a regex 64 bytes per byte of
pattern, or an estimate of the program it compiled to when that is more; a function, a task, a seq, a time and a range a fixed size plus what they reference.
Each object is counted once however many values share it, so a cycle (`d["self"] = d`) is
walked once. The values the host bound — `Interp` globals and the map passed to `Run` — are
reached but not charged: the first walk measures them as the Run's baseline. Go allocator
overhead and garbage the Go collector has not reclaimed yet are outside the estimate, so the
process's resident size can be a small multiple of `MaxMemory`; what the budget turns into a
bound is "unbounded". `Result.PeakMemory` is the most any walk found live (0 when none ran),
which is what a host reads to size the budget, and `mzs --stats` prints it.

### 14.3 Sandbox

Scripts get **no** process, reflection or timer access, and no filesystem or environment
either until a host hands one over. There is no `require`, no `import`, no `load`, no
`system`, no `File` and no `ENV`: what exists instead is `include` (§12.8) and the `io`
module (§12.13), and neither is ambient. The one thread-shaped thing a script may ask for
is a task (§8.14), and it buys concurrency without parallelism: `Options.MaxTasks` bounds
how many exist, they end when the Run does, and no two of them evaluate at once.
`Options.Now`, `Options.Rand` and `Options.CryptoRand` are the only sources of
nondeterminism, all off by default. Any capability beyond those is opt-in, host-supplied, and named by the host
(`in.Register("http_get", …)`).

Reading a **file** and reading another **script** are off by default and work the same way
when they are on: `Options.FS` and `Options.ModuleLoader` are interfaces the host
implements, so the host's own code decides what a path may name. Without them, `include io`
and `include x from "…"` are compile errors that say which field is missing. The package
itself contains no code that opens a file — the only implementation of `FileSystem` in this
repository is the CLI's, where the host is the person typing the command line. That is why
`mzs -e 'include io; io.read("/etc/hostname")'` works while the same program inside a bot
that evaluates stored conditions cannot even name the module.

Changing the **shape** of a filesystem is one step further again. `io.rm`, `io.mkdir`
and `io.mv` need the host's `FileSystem` to implement the interface behind each one *and*
`Options.FSMutations`, so a host that handed over a filesystem to read and write files has
not, by that alone, let a script delete one (§12.13). A host that wants a script to read
and nothing else implements `Create` and `Append` to fail, as `mzs --read-only` does.

`Options.Env` is the same shape one step smaller: a `func(string) string`, usually
`os.Getenv`, and `nil` means every name is unset rather than an error.

The **console** is not gated by the module, because it is not the filesystem: `print`
writes to `Options.Stdout` and `input` (§12.1) reads `Options.Stdin`, and a host that
installed neither has a script that prompts nobody and hears nothing — `input()` is `nil`
there, exactly as `io.stdin` is `""`. One field still grants one capability: a host that
wants a script to read no console hands over no reader, which is what `mzs --no-io` does
on the command line.

Network access is the single exception: the `http` module (§12.11) is installed with no
option asked for, so a script that says `include http` can open a listener and call out.
A host that evaluates expressions it did not write — a condition out of a dialogue store
(§19) — calls `Unregister("http")`, and then a script cannot even name it. Every other
sandbox rule, and every limit in §14.1–14.2, applies to `http` unchanged.

A module is a dict, and a script may write into it — `json["parse"] = 1` — but never into
anyone else's: each `include` binds a copy of its own, of a built-in module and of one a
host registered alike, so what one Run writes is gone for every other Run and every other
interpreter in the process. The copy is of the module, not of what its members hold: a
member a host registered that is itself a dict or an array is the host's value, shared
the way one bound with `SetGlobal` is, and a host that must not have it changed hands over
a fresh one or none.

There is no `eval` builtin: a script cannot compile new source at runtime.

### 14.4 Performance targets

| Operation | Target |
|---|---|
| `Compile` of a typical 40-char condition | ≤ 15 µs |
| `Run` of `$__sent.lower.trim == "оператор"` (cached program) | ≤ 5 µs, ≤ 3 allocations |
| `Run` of a `~ /…/i` condition, RE2 backend | ≤ 20 µs |
| `Run` of a `~ /…\b…/i` condition, backtracking backend | ≤ 120 µs |
| Steady-state allocation per `Run` | one frame slice + result only |

Hot-path rules for implementers: resolved locals are slice indices, not map lookups; regex
literals are pre-compiled; `Value` never escapes to the heap for scalars; the method
dispatch table is a `map[string]*method` per kind, looked up once per call site and memoised
on the AST node (inline cache keyed by receiver kind).

---

## 15. CLI

`cmd/mzs` builds the `mzs` binary.

```
mzs [flags] [file.mzs] [args...]
mzs [flags] -e '<source>' [args...]
cat script.mzs | mzs -
cat data | mzs -n -e '<source>'

mzs fmt [-w|-l] [path...]     format mzs source
mzs test [flags] [path...]    run the *_test.mzs files
mzs lsp                       the language server, started by an editor
mzs doc [--json] [path...]    print the declarations and their doc comments
```

The four subcommands are words rather than flags because none of them runs a program.
They are matched as a bare first argument, so a script of one's own is never shadowed: a
file is `fmt.mzs`, not `fmt`.

| Flag | Meaning |
|---|---|
| `-e <src>` | evaluate `<src>`; may be repeated (joined with `\n`); the first positional after it starts `$ARGV` rather than naming a file |
| `-p` | print the value of the last expression (default **on** for `-e`, off for a file) |
| `--json` | print the result as JSON instead of `str`; a `seq` is the one value with no JSON form, and the CLI says so and exits 1 (§12.14) |
| `-n` | run the program once per line of the data stream; the line is `$_` |
| `-l` | `-n`, and print each line's value when it is not `nil` |
| `--in <path>` | read the data stream from a file instead of stdin |
| `--io` / `--no-io` | install the `io` module (§12.13) or withhold it; **on** by default |
| `--read-only` | the `io` module reads but cannot change anything: `io.write` and `io.append` fail, and `io.rm`, `io.mkdir` and `io.mv` are absent |
| `-v k=v` | set `$k` to the string `v`; repeatable |
| `--vars <json>` | set all `$vars` from a JSON object (values may be any JSON type) |
| `--vars-file <path>` | same, from a file |
| `-t <dur>` | timeout (default `1s`; `0` disables) |
| `--steps <n>` | step budget |
| `--mem <size>` | live memory budget, `64m`, `1g` (§14.2); `0` disables |
| `--tasks <n>` | tasks running at once, for `async fn` (§8.14); `0` forbids them |
| `--time` | enable the `time`/`date` modules and a real clock |
| `--rand [seed]` | enable rand/uuid, with a seed for reproducibility, and `crypto.random` from the operating system (never from the seed) |
| `--stats` | print steps, elapsed time and peak live memory to stderr |
| `--profile` | print to stderr where the run's steps went, by function (§15.5) |
| `--profile-out <file>` | write the run's profile as folded stacks, for a flame graph (§15.5) |
| `--no-trace` | print a runtime error's three lines without the stack under them |
| `--tokens` | dump the token stream and exit |
| `--ast` | dump the AST and exit |
| `--check` | parse + compile only; print errors and warnings; exit 1 on error |
| `--repl` | interactive REPL (line-based, persistent env; `.exit`, `:q`, `exit(code)`, Ctrl-D or Ctrl-C twice to quit) |
| `--version` | print version |

A flag that takes a value accepts it as the next word or attached with `=` — `-t 5` and
`--timeout=5s` are one flag. A flag that takes no value refuses one attached with `=`:
`--read-only=false` is a usage error, not `--read-only`.

The CLI installs a `ModuleLoader` (§12.8), and sets `CompileIncludes` (§7.8) because that
loader is a file read. The loader reads a path in one of two forms, told apart by the
leading `./` or `../`:

| Written | Meaning | Where it is looked for |
|---|---|---|
| `"./cart.mzs"`, `"../shared/log.mzs"` | a **file** that travels with the program | next to the file doing the including; the working directory for `-e` and stdin |
| `"money"`, `"shop/cart"` | a **library** the program does not carry | `$MZSPATH`, in order |

`$MZSPATH` is a list of directories separated by `os.PathListSeparator`, and when it is unset
the search path is `~/.mzs/lib`. It replaces the default rather than extending it — a search
path that kept a directory the user took out of it is one nobody can predict — so somebody who
wants both writes both: `MZSPATH=/opt/team/mzs:$HOME/.mzs/lib`. Empty entries are dropped
rather than read as `.`.

A library name is a name, not a path: it carries no `.mzs` (the loader adds it), does not start
at the root of the disk and may not contain `..`, and each refusal names the spelling that was
meant. In each search directory two layouts are tried, in this order, so a library that outgrew
one file keeps its name:

```
~/.mzs/lib/money.mzs           # include money from "money"
~/.mzs/lib/money/main.mzs      # …the same include, once money is a directory
```

**Every file is rooted where it was found.** A path may not leave the directory tree it belongs
to: for a script that tree is the directory of the program that was run, and for a library it is
the search directory it was found under. So a script reaches its neighbours and their
subdirectories and nothing above them, a library reaches its own and nothing above them — a
vendored library inside a project cannot read the project — and a library included from anywhere
is confined the same way wherever it was included from. Absolute paths are refused in both forms.

**A symbolic link is a path too**, and the check is made by the read rather than by the spelling:
a link is followed while it stays inside the tree, and one that leads out of it is refused with
the same message as a written `../` that leaves. An **absolute** link is refused with it, for the
reason an include path may not be absolute either — the tree cannot see where it goes. A library
kept elsewhere is therefore reached by putting its own directory on `$MZSPATH`, not by linking it
into one that is already there.

It also installs an `FS` and an `Env`, so the `io` module (§12.13) is available with no flag:
`mzs -e 'include io; io.read("/etc/hostname").trim'` reads the file the shell would have read.
That policy is deliberately wider than the loader's above, and the reason is who wrote the
path: an include comes out of a file that may have travelled, while an `io.read` path is
being typed by the person running the command. An embedder gets neither unless it installs
them itself. `--no-io` withholds all of it for one command — no `FS`, no `Env`, no `Stdin` —
which is how the person typing runs somebody else's script and sees it the way an embedder
would: `include io` becomes the compile error of §12.13.

The CLI's filesystem implements all four optional interfaces of §13.2 and sets
`FSMutations`, so `io.walk`, `io.rm`, `io.mkdir` and `io.mv` are there too, each the `os`
call a shell command would make — `os.Remove`, `os.MkdirAll`, `os.Rename`, `os.Lstat`. The
person typing is the person who would have been asked. `--read-only` is the flag that
answers no for one command: the filesystem still reads, walk included, but `io.write` and
`io.append` fail with `the filesystem is read-only (mzs --read-only)` and the three
structural members are absent.

`--no-io` does **not** withhold the module loader, and that is deliberate: `include … from`
is its own capability (§12.8, the `ModuleLoader` row of §13.2), and it is not a way to read a
file. It reads *source*, runs it as part of the same program, and hands back the names that
source exported — the text never becomes a value the way `io.read` returns one — and it is
confined to the tree the including file belongs to. A script that may not reach its own second
file is a different script, so the flag that says "no files, no env, no stdin" leaves the
program's own parts alone. An embedder that wants neither installs neither.

**Stdin is either the program or its data, never both.** A reader has one set of bytes.
With `-e` or a file the program came from somewhere else, so stdin is free to be data and
reaches the script as `io.stdin`/`io.lines`; with neither, stdin is the program, as
`cat script.mzs | mzs` has always meant. `--in <path>` names the data explicitly and always
wins, which is what makes `cat script.mzs | mzs --in access.log -n` sensible — program on
the pipe, data in the file. No data at all is not an error: `io.stdin` is `""` and
`io.lines` is `[]`.

**Line modes.** `-n` runs the compiled program once for every line of that data stream,
with the line bound to `$_` (the terminator is dropped, CRLF like LF, as in §12.2). It is a
loop on the CLI's side and not a mode in the language: the same `*Program`, run again.

```sh
cat access.log | mzs -n -e '$_.split(" ")[0]' | sort | uniq -c
mzs -n --in access.log --bool -e '$_ ~ /ERROR/' && notify
```

* Lines are read as they arrive, so `tail -f | mzs -n …` prints as the file grows.
* Each line is its own **Run**: it gets its own timeout and step budget (§14.1), and its
  own frame. `$variables` carry from line to line — the CLI feeds `Result.Globals` back in,
  so `$n = ($n ?? 0) + 1` counts — and locals do not, because every Run gets a fresh
  environment (§10). Reach for `io.lines` when the program needs the whole input at once.
* Printing follows the ordinary rules: `-e` prints each line's value, a script file prints
  nothing unless asked, `-p` prints the nils too, `--no-print` silences everything. `-l` is
  `-n` plus "print the value when it is not `nil`", which is what makes a *file* speak.
* Under `-n` the CLI owns the reader, so `io.stdin` is `""` — the line is in `$_`.
* An error on a line ends the run with the usual exit code, after a `mzs: input line N:`
  telling which line it was; the diagnostic below it points into the program, which is
  where the fault is.
* `--bool` asks grep's question: exit `0` when **any** line was truthy, `1` when none was.
  Every line still runs, so the output of a program that prints does not depend on where
  the first match landed.
* `-n` with the program itself on stdin is a usage error, not a silent zero-line run:
  there is nothing left to read, and `--in` is the answer. So is `-n` with no program at
  all — there is no REPL to fall back to when the flag says "run this for every line".

**Everything after the script path is the script's.** mzs reads its own flags only
before the first positional argument. That argument is the script path, a file or `-` for
stdin, and every argument after it reaches the script untouched as the array `$ARGV`
(strings), flags included: `mzs resize.mzs --width 800 in.png` gives
`["--width", "800", "in.png"]`, and `mzs s.mzs --json` hands `--json` to the script. With
`-e` there is no script path, so the first positional starts `$ARGV`, except a lone `-`,
which is still the script path and is dropped. A `--` before the script path ends mzs's
flags, as usual. A `--` **immediately** after the script path is dropped, because that is
how a script that takes flags was invoked when mzs still read flags anywhere: `mzs s.mzs --
--width 800` gives `["--width", "800"]`. It is dropped only when no `--` before the script
path already ended mzs's flags, so `mzs -- s.mzs -- --width` gives `["--", "--width"]`. A
`--` further along reaches the script, which is what the `args` module (§12.21) needs:
`mzs s.mzs foo -- bar` gives `["foo", "--", "bar"]`. `$ARGV` is unbound, so `nil`, when there
are no arguments.

While the change is new, a script that exits with status 2 while one of its arguments
spells a long mzs flag (`--json`, `--timeout=5`, …) gets one line on stderr after it,
`mzs: note: --json after the script path is the script's argument, not mzs's; put mzs
flags before the script path`. A short flag does not count, because `-v` or `-n` is as likely
the script's own, and neither does an argument after the script's own `--`.

Exit code: `0` success;
`1` script error or `--check` failure; `2` CLI usage error; `3` timeout/budget. A script
that calls `exit(n)` (§12.1) sets the status itself: the CLI prints nothing for it, and in
`-n` mode the lines after it are never read.
Errors print to stderr as `file:line:col: kind: message` followed by the source line and a
caret — the line of the file the error was raised in, which for an error inside an included
module is the module's. A runtime error with a stack (§8.11) then prints its call sites,
innermost first, one per line:

```
st.mzs:3:10: raise: boom
  fn c() { raise("boom") }
           ^
  in c, called from st.mzs:2:10
  in b, called from st.mzs:1:10
  in a, called from st.mzs:5:1
```

An error at the top level has no stack and prints the three lines alone. A run of identical
entries — a recursion — is one line with a count, `in fact, called from x.mzs:1:30 (×197)`,
and after eight lines the rest is `… N more`. Limit errors print one as well: under
`max call depth exceeded` it is the most useful line there is. `--no-trace` keeps the output
to the three lines, for a tool that parses them; the first line is the same either way. In
`-n` mode the input line is named on the line before (`mzs: input line 3:`).

Reference one-liners (all must work):

```sh
mzs -e 'println("hi")'
mzs -v '__sent=  ОПЕРАТОР ' -e '$__sent.lower.trim == "оператор"'
mzs -e 's = $__sent.lower; s ~ /привет|hello/i' --vars '{"__sent":"Привет!"}'
mzs -e '(0..6).map { it * 2 }.each_slice(2).array' --json
mzs -e 'fn f(a, b) { a += b; return a }; f(1, 2)'
mzs -e 'match $__sent.lower.trim { in ["да","ага"] -> 1; else -> 0 }' -v '__sent=Ага'
```

### 15.1 `mzs fmt`

One spelling of a program, chosen by the tool so that nobody has to choose it in review.
There is nothing to configure, for the reason `gofmt` has nothing: a formatter with a knob
is a formatter you argue about.

```
mzs fmt a.mzs             print the formatted text
mzs fmt -w src/           write it back to every .mzs file under src/
mzs fmt -l .              name the files that are not already formatted
mzs fmt < a.mzs           a filter: stdin to stdout, for an editor's format-on-save
```

What it decides: four spaces per level; spaces around every binary operator; one space
after a comma and none before it; a collection, an argument list or a method chain that
does not fit inside **96 columns** breaks — the chain by its dots (§3.10 drops the newline
in front of a leading `.`), everything else one element to a line with the trailing comma
the grammar allows.

What it leaves alone, on purpose:

* **the text of a literal**, which is copied from the source: `0xff` does not become `255`,
  `1.50` does not become `1.5`, and `'raw'` gains no escapes;
* **a body written across lines**, which stays across them — `fn f(a) { a }` keeps its line
  and a body opened onto several keeps its shape. Where a program is cut into steps is a
  claim about the program, not about spacing;
* **a statement whose text includes a heredoc** (§3.7), which is moved sideways with the
  code around it and otherwise reproduced as written. The body's lines are the program's
  data, and re-flowing data is not formatting;
* **parentheses**, which are a node of their own in this grammar (§4) and therefore say
  what the author meant to say — the one spelling *not* kept is the arrow function, since
  `(a) -> { … }` and `fn(a) { … }` are one node (§4.1) and both come out as the second;
* **comments**, which keep the line they were written on, or the line above the statement
  they were written above, and are never re-wrapped. A comment inside a bracket keeps its
  place too — the broken form of a bracket has a line for every element and one more
  before the closing bracket, so there is somewhere to put it — and one written where the
  output has no line for it, between an operator and its operand for instance, is written
  out at the next place that does have one. It moves; it is never dropped, and the check
  below is what makes that a promise rather than an intention.

Every run reparses its own output and compares both the tree and the comment text with what
it started from. A mismatch is a **refusal** — the file is left alone and the error says so
— rather than a rewrite, because a formatter that quietly changed a program would be found
out by a test suite one day and by an incident the day before. `fmt(fmt(x)) == fmt(x)` is
asserted over the whole of `examples/`.

Exit codes: `0` ok, `1` a file that could not be read, parsed or written, `2` usage.

### 15.2 `mzs test`

Finds the `*_test.mzs` files, runs each one, and answers with a status.

```
mzs test                  every *_test.mzs under the working directory
mzs test lib/             …under one directory
mzs test money_test.mzs   one file, whatever it is called
```

Each file is its own **Run** (§10): its globals, its includes and its budget reach no other
file, so a test that leaves `$state` behind cannot make the next file pass and the order the
files run in is not something anybody has to know. The per-file limits are the ordinary ones
— `-t`, `--steps`, `--tasks` — and so are the capability flags, `--time`, `--rand`,
`--no-io` and `--read-only`: a test file is a script and the host is still the person typing.

The report is `Result.Tests` (§12.18, §13.3), counted per file and once at the end:

```
money_test.mzs
ok   sums stay exact
FAIL rounding
     expected 30.00, got 29.99 (money_test.mzs:7:5)
       in round_to, called from money_test.mzs:12:3

1 file, 2 cases, 1 failed  (3ms)
```

Under a failed case come the call sites inside it that led to the failure (§8.11), rendered as
the CLI renders a stack; the case's own block and the runner that called it are not shown,
so a failure written directly in the block has no lines under it. Under those comes what the
case printed, each line after `     | `: the runner keeps a case's output until the case is
over, prints a failed case's under its report, and a passing case's only under `-v`. Output
outside every case is printed as it happens.

The summary gains `, N skipped` when a case was skipped, and a skip is not a failure: a run
of passes and skips answers `0`.

| Flag | Meaning |
|---|---|
| `--filter <regex>` | run only the cases whose full name (`group › case`) matches. A case that does not match is not run and not counted; the file's own code still runs, since it is what declares the cases |
| `--fail-fast` | stop at the first failed case, or the first file that did not finish; the files after it are not run |
| `--json` | one JSON object per line on stdout: a case is `{"file", "name", "group", "status", "message", "line", "col", "ms"}` — `line` and `col` where the case was declared, `message` the failure with its position or the skip's reason, `null` for a pass — a file that did not finish has `"status": "error"` and `"name": null`, and a last object `{"summary": true, "files", "cases", "failed", "skipped", "broken", "ms"}` closes the stream. Nothing else is written to stdout: what the scripts print goes to stderr |
| `--now <rfc3339>` | `--time` with a fixed clock: every read of the clock answers that instant, so date logic is tested with the same answer on every run (D15) |
| `-v`, `--verbose` | print what each case printed under it, passing cases included |
| `--cover` | after the summary, the statement coverage of every file the tests loaded through `include … from`, with the lines that did not run. The test files it ran are left out, whatever they are called, and so is any `*_test.mzs`. Under `--json` it is one more object, `{"coverage": [{"file", "statements", "run", "branches", "taken", "missed"}], "total"}` |
| `--cover-out <file>` | `--cover`, and write an LCOV tracefile — `DA` per line, `BRDA` per branch — for a CI service or an editor |
| `--cover-min <pct>` | `--cover`, and exit `1` when the total share of statements that ran is below `pct` |

**Coverage** (RFC 0019 §3) counts every statement of a statement list — a file, a block, a
function body, a `( … )` group, a `match` arm — and every branch: each side of an `if`, with
an `else` or not, of a ternary and of `&&`, `||` and `??`, and each arm of a `match`. A file
is registered when a Run first starts it, so what never ran is counted too, and the counts of
all the files' Runs add up. A line is covered when its least-run statement ran.

```
lib/cart.mzs     87.5%   (28/32)   missed: 41-43, 57
lib/money.mzs   100.0%   (19/19)
total            92.2%
```

`Options.Coverage` is the same counter for a host: `mzs.NewCoverage()`, then `Files()` after
the Runs, each `FileCoverage` with its statement and branch totals, its `Lines` and its
`BranchHits`. A file is its name together with its text: the same text run again adds to
its counts, and different text under one name — every `Interp.Eval` is `eval` — is reported
as a file of its own. A nil `Coverage` costs one nil check per statement and one per branch
point.

A file that raises **outside** a case did not finish, and that is counted apart from a case
that failed: the fixes are different. Exit codes: `0` every case passed or was skipped, `1` a
case failed or a file did not finish, `2` usage.

### 15.3 `mzs lsp`

The language server. It speaks the Language Server Protocol on stdin and stdout, framed with
`Content-Length` headers, written on `encoding/json` alone — the protocol is a header, a
length and a JSON object, and a language whose promise is "the standard library and nothing
else" (I1) cannot buy a client for that.

| Request | Answer |
|---|---|
| `textDocument/publishDiagnostics` | the compiler's errors and warnings (§17, §11.5), on open, on change and on save |
| `textDocument/hover` | the signature and the meaning of the name under the cursor, from the generated §12 table; for the file's own declarations and the exports of an `include … from` module, the signature and the doc comment (§3.2) |
| `textDocument/definition` | the `fn`, `record` or `include` that bound the name; the file itself for `include … from` |
| `textDocument/completion` | members after a `.` — a script module's exports, with their doc comments, after its include name — and names, modules and keywords elsewhere |
| `textDocument/formatting` | the whole document through §15.1 |
| `textDocument/documentSymbol` | the outline: what the file declares, in source order |
| `textDocument/codeAction` | a `quickfix` for each diagnostic in the range that carries a fix-it (§17), its edits checked against the text first. A client that applies versioned edits gets them as `documentChanges` naming the document's version, so it refuses a fix the text has since moved past |
| `textDocument/signatureHelp` | the parameters of the call the cursor is inside, with the active one marked by position or by `name =`: a builtin's, a method's or a module member's from the §12 table, and a `fn` or `record` of the file or of an `include … from` module with the first line of its doc comment (§3.2). A `.` call of a script function passes the receiver as the first parameter (§4.3) |
| `textDocument/references` | every occurrence of the binding the name under the cursor reaches, by the compiler's scopes (§8.2): the names, the `.name` calls that may reach it (§4.3) — a `.name` that a method or field of the value may answer instead is listed too, as a possible reference — and the named arguments of a call whose callee is surely a `fn` or `record` the file declares (§8.7), which in a file that includes another script or exports names excludes a `.name` call of a method's name |
| `textDocument/rename` | the same occurrences, renamed, once the renamed text has been compiled and every name in it reaches what it reached before; otherwise an error naming the occurrence that would change. `prepareRename` is offered to a client that supports it |

Changes are synchronised incrementally: after opening a file the client sends the edited
spans, which the server applies in order.

References and rename ask the compiler which binding each name reaches, so they follow §8.2
exactly. Two things are added because the run time, not the compile pass, settles them. A
name in a function body is looked up when the body runs (§8.2), so a binding the enclosing
code makes after the function may answer it, if the body runs once that binding exists: the
body's `x = 1` then writes it, its `defined(x)` finds it, its `len(xs)` calls it if it holds
a function. Such a name is joined to that later binding, conservatively, since it may reach
it. A name there that a builtin, a host function or a stdlib method row (`first(xs)`)
answers until then is not renamed, nor renamed to; a host function only an embedding
program registers is beyond what the server can see. And a named argument names a parameter
of its callee, where the
callee is a `fn` or `record` of the file that nothing writes again. A rename is refused for
a name it cannot follow to every use: a built-in module's name, a record field, the implicit
`it`, an exported name or a parameter of an exported function, a `.name` that is a method or
field as well as a binding in scope (in a file that includes another script or exports names, where
records the server does not see may have any field, every `.name` that is a method and a binding, and every `?.name` that is
a binding: `?.` dispatches at run time, reading the receiver's own field first), a parameter passed with `**`, a parameter an earlier parameter's default assigns before it is declared, a new variable declared where the declaration might not run (the right of `&&`, `||` or `??`, the value of `||=`, `&&=` or `??=`, a ternary's arm, a `try` clause that is not a block, a match arm's pattern or guard, a `?.` call's arguments, a parameter's default; a declaration that writes a variable already in its scope creates none) and any name that would reach it or the variable around it depending on whether it ran, whose references list both, and a parameter of a
function some call may reach indirectly while passing that name (in a file that exports
names or includes another script, any function used as a value). It is refused too when it
would join two names the run time keeps apart, or part two it joins, when a parameter would
take a name some call that may reach its function already passes by name (the argument
names none of that function's parameters now, or reaches another function through a call
the server cannot tie, and could name the renamed one after), and when a name called
as `.name` would take the name of a record field, which that record's values read first. A file with errors is
not renamed in.

Two decisions worth stating. **Every capability is installed while checking** — `include
time` is not an error in an editor, because which flags the program will be run with is not
something a buffer knows (§12.8); a diagnostic that depends on a flag is a diagnostic about
a command line. And **the server never runs a program**: it compiles, which is why an
`include … from` is not compiled and a `record` with a side effect in its default has none
here. The one thing read from an included file is its text, for the doc comments of what it
exports: a file of declarations, parsed and never run. It is found by the CLI loader's rules
— a `./` or `../` path is a neighbour, any other path a library on `$MZSPATH`, where the
first directory holding the name answers — and read through `os.Root`, so a link cannot
lead the read out of the tree. A neighbour may not leave the outermost workspace folder
that holds the document: the CLI's root is the directory of the script it starts, which a
buffer cannot know, and any such script inside the workspace has its root inside that
folder. With no workspace folder the root is the document's own directory, on purpose
narrower than the CLI: a `../` include then shows nothing rather than a guess.

Positions cross a boundary in both directions: the protocol counts lines from zero and
characters in UTF-16 code units, and mzs counts lines from one and columns in runes (§3.1).
Everything is converted, which is why a caret lands on the right character in a line of
Russian.

### 15.4 `mzs doc`

```
mzs doc [--json] [path...]
```

What a script says about itself. Each file is one Markdown section headed by its path, and
under it one heading per top-level declaration — exported names first, then the rest, each
group in source order — holding the signature as code and the doc comment (§3.2) under it,
as it was written: Markdown in, Markdown out, and no tag syntax. The first line of a doc
comment is its summary.

* **Listed:** every `fn` and `record`, documented or not, since a signature is documentation
  on its own; a binding an assignment creates when it is documented or exported, and each
  name a destructuring assignment binds, sharing its comment. A comment above `export name`
  documents a declaration that has none of its own, wherever it stands. A signature quotes
  each default as the source wrote it; one that spans lines is `…`.
* **Paths:** a file is itself and a directory is every `.mzs` file under it except
  `*_test.mzs`. With no path the source is stdin.
* **`--json`** prints `{"modules": {path: {name: {sig, sem, ex, kind, exported, line}}}}`:
  the `modules` table of `internal/apidoc`, with a file's path where a built-in module's
  name stands, `sem` the doc comment and `ex` empty. The built-in and the user
  documentation are one shape.

A file that cannot be read or parsed is reported as `path:line:col: syntax: …` and the
others are still documented; the exit code is then 1, and 2 for a usage error. `mzs fmt`
keeps a doc comment where it stands and re-flows nothing.

### 15.5 The step profile

`mzs --profile script.mzs` prints to stderr, after the run, where the interpreter's steps
went:

```
      self      %      total   calls  function
   1840212  61.3%    1840212   12000  score rank.mzs:14
     19004   0.6%    1859216       1  load rank.mzs:3
   3001216 steps
```

The unit is the step of §14.1, not time. A step is what the budget charges, and the count
is deterministic: a run that takes the same path through the same input gives the same
profile on any machine (D15). A profile can be diffed, and checked in CI. What can change
the path changes the profile too: a branch on the clock (`time.now()`), a random number,
or a `Timeout` that stops the run at a different step.

* **Functions:**
  * A script function or closure is its name (`{}` for a closure) and where its body
    starts. A closure adds the body's column, which tells apart two closures on one line:
    `{} rank.mzs:7:18`.
  * A builtin, method or host function is its name alone, with a method spelled `.name`.
  * The program's own statements are `(top level)`. A module's are `(include)`, under the
    include that ran them.
* **Columns:**
  * `self` is the steps taken in the function's own statements.
  * `total` adds the steps of everything it called. A recursive function's steps are
    counted once in its total, however deep it recursed.
  * `calls` is how many times it was entered.
* **Order and length:** the rows are sorted by `self`, and the table shows the first 25.
  The remaining functions are summed on one line.
* **Tasks:** a task's steps are attributed under the call that started it.
* **Depth:** a call path holds at most 256 frames. The calls past that are counted under
  one `(deeper)` frame, the path's last, so neither deep recursion nor a long chain of
  tasks makes the profile grow with the square of its depth.
* **Total:** the profile's steps are the Run's `Result.Steps`, an `http.serve` included:
  its `ready` closure, its handlers and the Run's tasks while it waits all count.

`--profile-out <file>` writes the same profile in the folded-stack format that flame-graph
tools read: one line per call path, its frames joined by `;`, then a space and the steps
taken there. Either flag turns the profile on, and `--profile-out` alone prints nothing.
A profile describes one run, so neither flag combines with `-n`, with the REPL, or with
`--check`, `--tokens` and `--ast`, which do not run the program.

`Options.Profile` asks a host's Run for the same data, as `Result.Profile`: the run's
`Steps`, its `Funcs` (each with `Name`, `File`, `Line`, `Col`, `Self`, `Total`, `Calls`) and its
`Stacks`. A Run that does not profile pays one nil check per step and per call.

---
## 16. Acceptance corpus

These are the real expressions mined from the production bot flows
(`morze-script-engine/console_data/**/*.json`, `morze-assistant/.dev/*.json`) and from the
existing Go test corpora, **rewritten into mzs** by the migration of §19. Each row MUST
evaluate as stated. Turn this table into a table-driven Go test verbatim.

> Distribution reality check: 272 condition entries, 107 unique. `X == 'literal'` ≈ 133 and
> `X.lower(.trim) ~ /re/i` ≈ 136. Everything else is ≈ 3 expressions total. Optimise the
> interpreter for those two shapes; make everything else merely possible.

### 16.1 Conditions and values

| # | Expression | `$vars` | Expected |
|---|---|---|---|
| 1 | `$__sent == "да"` | `__sent="да"` | true |
| 2 | `$__sent == "да"` | `__sent="Да"` | false |
| 3 | `$__sent == "нет"` | `__sent="нет"` | true |
| 4 | `$__sent == "1"` | `__sent="1"` | true (plain string comparison) |
| 5 | `$__sent == "10"` | `__sent="10"` | true |
| 6 | `$__sent == "/start"` | `__sent="/start"` | true |
| 7 | `$__sent == "RU 🇷🇺"` | `__sent="RU 🇷🇺"` | true |
| 8 | `$__sent == "Orange & Lime"` | `__sent="Orange & Lime"` | true |
| 9 | `$__sent == "Elite Plus (350k)"` | `__sent="Elite Plus (350k)"` | true |
| 10 | `$__sent == "Стрижка c фейдом"` | `__sent="Стрижка c фейдом"` | true |
| 11 | `$__msg_type == "plain_text"` | `__msg_type="plain_text"` | true |
| 12 | `$__sent == "привет" && $__msg_type == "tg_buttons"` | `__sent="привет"`, `__msg_type="tg_buttons"` | true |
| 13 | `$__sent == "btn_1" \|\| $test == "1"` | `__sent="x"`, `test="1"` | true |
| 14 | `$bot_check_attempts.int >= 2` | `bot_check_attempts="0"` | false |
| 15 | `$bot_check_attempts.int >= 2` | `bot_check_attempts="3"` | true |
| 16 | `$__sent == "🌲"` | `__sent="🌲"` | true |
| 17 | `$operator == "human"` | `operator="human"` | true |
| 18 | `$__sent.lower.trim == "/operator"` | `__sent=" /Operator "` | true |
| 19 | `$__sent.lower.trim == "оператор"` | `__sent="  ОПЕРАТОР "` | **true** (Unicode fold + Unicode trim, NBSP included) |
| 20 | `$__sent.lower.trim == "сколько стоит?"` | `__sent="Сколько стоит?"` | true |
| 21 | `$__sent.lower ~ /привет\|здравствуй\|hello\|\bhi\b/i` | `__sent="Привет"` | **true** |
| 22 | `$__sent.lower ~ /пока\|до свидан\|\bbye\b\|прощай/i` | `__sent="ну пока"` | true |
| 22a | `$__sent.lower.index(/пока\|до свидан/i)` | `__sent="ну пока"` | `3` (rune index) |
| 23 | `$__sent.lower ~ /эхо\|echo\|тест\|ping\|пинг/i` | `__sent="что?"` | false |
| 24 | `$__sent.lower ~ /\bменю\b\|главное меню/i` | `__sent="Меню"` | true — **Unicode `\b`** |
| 25 | `$__sent.lower ~ /бесплатн.{0,14}(аудит\|консультац)\|free.?audit/i` | `__sent="Бесплатная консультация"` | true |
| 26 | `$__sent.lower ~ /\bcrm\b\|црм\|клиентск.{0,8}баз/i` | `__sent="нужна CRM"` | true |
| 27 | `$price.int + 1200` | `price="800"` | `2000` |
| 28 | `$price.int + 1200` | `price=""` | `1200` (`"".int == 0`, never an error) |
| 29 | `$bot_check_attempts.int + 1` | `bot_check_attempts="2"` | `3` |
| 30 | `$__sent.int + 92304` | `__sent="1"` | `92305` |
| 31 | `$__sent.split(":")[0]` | `__sent="ivan:i@x.ru"` | `"ivan"` |
| 32 | `$__sent.split(":")[1]` | `__sent="ivan:i@x.ru"` | `"i@x.ru"` |
| 33 | `$__sent.split(" ")[0]` | `__sent="Иван Петров"` | `"Иван"` |
| 34 | `$__sent.replace(/'/, "")` | `__sent="О'Брайен"` | `"ОБрайен"` |
| 35 | `"Ваш адрес $__sent?"` | `__sent="Ленина 1"` | `"Ваш адрес Ленина 1?"` |
| 36 | `"Итоговая цена: ${$price.int}"` | `price="1500"` | `"Итоговая цена: 1500"` |
| 37 | `"Вы записаны на $book_time на имя $user_name"` | `book_time="14:00"`, `user_name="Иван"` | `"Вы записаны на 14:00 на имя Иван"` |
| 38 | `include json` + `json.parse($__webhook_res).dig(0, "generated_text") ?? "Упс, что-то пошло не так..."` | `__webhook_res='[{"generated_text":"ok"}]'` | `"ok"` |
| 39 | same as 38 | `__webhook_res='[]'` | `"Упс, что-то пошло не так..."` (`dig` is nil-safe, `??` fires) |
| 40 | `include json` + `(t = $__sent != $time ? $__sent : $time; json.parse($times).has(t))` | `__sent="14:00 - 14:30"`, `time="15:00"`, `times='["14:00 - 14:30", "14:30 - 15:00"]'` | true — **requires the stored `$times` value to be migrated from a Ruby array literal to JSON** (§19.3) |
| 41 | `date = $__sent != $date ? $__sent : $date` | `__sent="12/03/25"`, `date="11/03/25"` | `"12/03/25"` |
| 42 | `!($__sent == "да")` | `__sent="нет"` | true |
| 43 | `"Hello " + $__sent.upper` | `__sent="world"` | `"Hello WORLD"` |
| 44 | `(2 + 3).str` | — | `"5"` |
| 45 | `"hello".has("lo")` | — | true |
| 46 | `$__sent == "a" && $b == "c"` | `__sent="a"`, `b="c"` | true |
| 47 | `!($__sent == "да")` | `__sent="нет"` | true |
| 48 | `$__sent.lower !~ /отмена/i` | `__sent="да"` | true |
| 49 | `["да", "ага", "конечно"].has($__sent.lower)` | `__sent="Ага"` | true |
| 50 | `3.times.each { it.str }` | — | `[0,1,2]` |
| 51 | `(0..6).map { it }.each_slice(2).array` | — | `[[0,1],[2,3],[4,5],[6]]` |
| 52 | `(0..6).map { {text: it.str, data: "var:date:${it}"} }.each_slice(2).array` | — | array of 2-element arrays of dicts; `.json` round-trips |
| 53 | `$not_existed` | — | `nil` (§9.2) |
| 54 | `0` | — | `0`, and `Bool` of it is **true** |
| 55 | `$sent == "лол"` | `sent="лол"` | true |
| 56 | `$sent == println("test")` | `sent="x"` | `println` writes `test`, returns `nil`, `"x" == nil` → false |
| 57 | `match $__sent.lower.trim { in ["да","ага"] -> "yes"; /^нет/ -> "no"; else -> "?" }` | `__sent=" АГА "` | `"yes"` |
| 58 | `match { $__sent.len > 3 -> "long"; else -> "short" }` | `__sent="да"` | `"short"` |

### 16.2 Regex corpus (must compile and match)

```
/привет|здравствуй|hello|\bhi\b/i
/пока|до свидан|\bbye\b|прощай/i
/помощ|help|что умеешь|команд/i
/эхо|echo|тест|ping|пинг/i
/\bcrm\b|црм|клиентск.{0,8}баз|управлени.{0,10}клиент|от заявки до отгруз/i
/бесплатн.{0,14}(аудит|консультац|анализ|оценк|диагност)|бесплатно|free.?audit|пробн/i
/все темы|главное меню|\bменю\b|показать все|все раздел|остальные темы|другие раздел|в начало/i
/эта[пп]ы?|етап|\bкак\b.{0,16}(работа|внедр|происходит|устроен|стро)|процес|шаг[иове]?|сроки/i
/\bоператор|\boperator|\/operator|перевед.{0,12}оператор|переключ.{0,14}(на )?оператор/i
/ке[ийс]с|кэйс|\bcase\b|пример|портфолио|резул[ьъ]?тат|ваши проект|опыт работ|клиент/i
/классификац.{0,12}код|код.{0,12}(окпд|оквэд)/i
/^(?!❌ Отмена).*$/                      <- negative lookahead: backtracking backend
/(Sun|Mon|Tue|Wed|Thu|Fri|Sat)/
/столов|кафе|\bеда\b|кормя|питани|обед|завтрак|ужин|повар|кухн|тр[её]хразов/i
```

Required behaviours: `i` folds Cyrillic; `\b` is Unicode-aware; `^`/`$` are line anchors;
`(?!…)` selects the backtracking backend; `\/` is a literal slash; `index` returns a **rune**
index.

### 16.3 The author's own files, migrated

These two are normative fixtures rather than teaching material, so they live in
`testdata/` — `examples/` holds the thirty programs of the tutorial set, which §18's
layout lists and which the acceptance suite runs end to end.

`main.mzs`:

```
fn f(a, b) {
  a += b
  print(a)
  return a
}

fn test(s) {
  if s.len > 2 {
    s.lower ~ /столов|кафе|\bеда\b|\bеду\b|\bеды\b|кормя|кормит|покорм|питани|обед|завтрак|ужин|повар|кухн|голодн|перекус|тр[её]хразов/i
  }
}

f(1, 2)
```

The program value is `3` (from `f(1,2)`). `test` is never called; it returns `nil` when
`s.len <= 2`. Note that `return` in `f` is optional and kept only to pin that it works.

`one.mzs`:

```
a___1 = 13213
bcde = 222
str =! "sdfsdf"
```

Lines 1–2 parse. Line 3 is a typo and MUST produce
`one.mzs:3:6: syntax: unexpected '!' after '='; did you mean '!='?`.

`s.md` — the author's notes, migrated:

```
a := 1.2
b := "a"
c := 1
d := {a: 1}
e := [1, 2, "3"]
if $__sent.int > 5 { print("big") }
```

### 16.4 Gotcha tests (each is its own named test case)

| Test | Assertion |
|---|---|
| `TestTruthyZero` | `Bool("0")` is true; `Bool("\"\"")` is true; the *value* `nil` is false |
| `TestMatchIsBool` | `"привет" ~ /привет/` → `true`; `"привет".index(/привет/)` → `0`, and `Bool` of it is **true** |
| `TestUnicodeLower` | `"ПРИВЕТ ЁЖ".lower == "привет ёж"` |
| `TestNBSPTrim` | `" да ".trim == "да"` |
| `TestEmptyInt` | `"".int == 0`; `"".int + 1200 == 1200` |
| `TestNoCoercion` | `1 == "1"` is **false**; `"2" + 1` is an **error**; `"2".int + 1 == 3` |
| `TestApostropheValue` | `$__sent == "О'Брайен"` with that bound value → true |
| `TestEmojiValue` | `$__sent == "EN 🇬🇧"` with that bound value → true |
| `TestUnboundGlobalIsNil` | `$not_existed == nil` → true; `Bool("$not_existed")` → false |
| `TestClosureScope` | `x = 0; if true { x = 1 }; x` → `1`; `if true { y = 1 }; y` and `try { y = 1 } else 0; y` → `undefined variable 'y'` |
| `TestImplicitIt` | `[1,2,3].map { it * 2 }` == `[1,2,3].map { (x) -> x * 2 }` |
| `TestTrailingClosureIsArg` | `[1,2,3].map(double)` == `[1,2,3].map { it * 2 }` where `double = { it * 2 }` |
| `TestDictLiteral` | `{a: 1}.json == "{\"a\":1}"`; `{}.len == 0`; `[].len == 0`; `type({}) == "dict"` |
| `TestBraceIsAlwaysClosure` | `if {a: 1}.has("a") { 1 } else { 2 }` → `1` (no parens needed around the dict) |
| `TestDictLiteralKeys` | `{1 -> "A"}[1]` → `"A"`; `{a -> 1} == {a: 1}`; `{1 -> "A"}.has("1")` → **false**; `{ -1 }` is still a closure |
| `TestArrowFunction` | `(a) -> { a }` and `fn(a) { a }` parse to one tree; `(1) -> { … }` in a `match` arm is still an arm; `(x) -> x` names both replacements |
| `TestExit` | `exit(3)` ends the Run with status 3 and `try` does not catch it; `ExitCode` answers for an exit and for nothing else; `exit(256)` and `exit("x")` are refused |
| `TestAnonymousFn` | `f = fn(a, b) { a + b }; f(2, 3)` → `5`; `fn(x) { x * 3 }(5)` → `15`; `f(1)` raises on arity where a closure would not, and the literal binds no name |
| `TestMatchFirstWins` | `match 5 { in 1..10 -> "a"; 5 -> "b"; else -> "c" }` → `"a"` |
| `TestMatchNoArm` | `match 99 { 1 -> "a" }` → `nil` |
| `TestSubjectEvaluatedOnce` | a subject with a side effect runs exactly once across all arms |
| `TestUfcsUserFn` | `fn shout(s) { s.upper + "!" }; "да".shout` → `"ДА!"` |
| `TestDestructureMismatch` | `a, b = [1,2,3]`, `a, b = [1]`, `a, b = 1` and `a, b = {x: 1, y: 2}` each raise, with the kind and text of §8.15 |
| `TestArrayPatternBinds` | `[x, [y, z]]`, `[x, y]`, `[]` and `else` pick the arm by shape; a literal element still compares |
| `TestEnsureRunsOnEveryExit` | an `ensure` runs on the value, on a raise and on a `return` out of the body, in that order and without changing the value; a limit runs none (§8.11, §14.1) |
| `TestErrorKindsAreClosed` | each of `type`, `name`, `index`, `key`, `zero-division`, `regex`, `json`, `raise` is stamped where it is born; `raise(msg, kind)` names a kind of its own; `limit`/`exit`/`internal`/`syntax` are refused; `raise(e)` keeps the original position and stack |
| `TestBitOpsStayInt` | `shl(1, 63)` is still an `int` and `shl(1, 64)` is `0` where `2 ** 64` promotes to a Float; `2.9.band(1)`, `shl(1, -1)`, `bit(1, 64)` and a non-byte in `pack_bytes` each raise with the text of §12.5 |
| `TestSetRowsAreNotTheOperators` | `[1,1,2] + [2]` → `[1,1,2,2]` and `.union([2])` → `[1,2]`; `[1,1,2] - [2]` → `[1,1]` and `.difference([2])` → `[1]` (§12.3) |
| `TestSeqIsLazy` | a generator that counts its own calls is pulled exactly as far as the chain needs: `take(3)` pulls 3, `first` pulls 1, `filter { … }.take(2)` pulls only to the second hit, and a chain of lazy rows alone pulls **0** |
| `TestSeqIsNotAnArray` | `type(s) == "seq"`, `s.is("array")` is false where a range's is true; `==` is identity, `<=>` is nil, a seq is not a dict key, and `json` raises naming `.array` |
| `TestSeqEndlessChainsHitTheLimits` | an endless seq ends on `ErrBudget` — including when the runaway loop is inside `filter`/`drop` rather than in the terminal — and on the deadline with the budget disabled (§14.1) |
| `TestIOLinesTakesTheReader` | `io.stdin` after `io.lines` has streamed is a catchable `io` error naming `io.lines`, and the other order answers every member from one read (§12.13) |
| `TestInputReadsOneLine` | `input()` answers one line of `Options.Stdin` without its terminator, and `nil` at the end of the input and with no reader at all; `TestInputSharesTheReaderWithTheModule` pins that the line comes off the reader `io.stdin` and `io.lines` share (§12.1, §12.13) |
| `TestSleepReleasesTheInterpreter` | five tasks each sleeping 200 ms cost about one sleep, not five: `sleep` hands the interpreter back while it waits (D19, §12.1) |
| `TestTaskCancelStopsARequest` | `t.cancel` reaches a task blocked on a socket — the request is aborted, not waited out — and the await answers a catchable error of kind `canceled` (§12.12) |
| `TestJustifyAlignsATable` | `"Ivan".ljust(10)` and `"日本語".ljust(10)` end in the same column, which counting runes did not do (§12.2) |
| `TestTimeout` | `Bool("while true { }")` returns `ErrTimeout` in ≤ 1.2 s |
| `TestStepBudget` | a 10⁹-iteration loop returns `ErrBudget` without OOM |
| `TestNoHostPanic` | fuzz corpus of 10⁴ random byte strings: `Compile`+`Run` never panic |
| `TestIsolation` | two concurrent `Run`s of `$x = 1` / `$x = 2` on the same `*Program` never see each other's `$x` |
| `TestHostGrantsTheFilesystem` | `include io; io.read(p)` is a compile error naming `Options.FS` under the zero `Options`, and reads the file under a host that installed one |
| `TestOneLiner` | `fn f(a,b) { a += b; return a }; f(1,2)` → `3` |
| `TestLastExprIsResult` | `1; 2; 3` → `3`; `x = 5` → `5` |
| `TestRegexBackendAgreement` | every RE2-safe pattern in §16.2 gives identical results on both backends over a 500-string sample |
| `TestDiagnostics` | every row of §5.6 produces its message verbatim, with the right line and column |

---
## 17. Diagnostics

Error text format: `<file>:<line>:<col>: <kind>: <message>`, then the offending source line
and a caret column marker when `Options.Stderr` is set.

```
cond#12:1:12: type: cannot add int to string
  "Hello " + 1
             ^
```

Rules:

* Every `Error` has a position. A node without a position is a bug.
* The parser recovers at statement boundaries (`;`, NEWLINE, `}`) and reports up to 10
  syntax errors per compile, joined with `errors.Join`.
* Messages name the actual thing: `undefined method 'lenght' for string (did you mean
  'len'?)` — a suggestion is required for every `name`/`type` error, drawn from two sources:
  a Levenshtein-1 search over the receiver's method table, and an exact lookup in the rename
  table of §19.2 (so `.downcase` suggests `.lower`, not nothing). One-liners are typed by
  hand into a web `<input>`; a bad suggestion costs less than none.
* A name **mzs itself** has renamed joins that same table, because D17 buys "one name per
  operation" with a diagnostic and an old name that merely stops existing is not one.
  There is one so far: `say` became `println`, so that which of the pair adds the newline
  is legible from the name — `say("hi")` answers
  `undefined function 'say' (did you mean 'println'?)`.
* A suggestion is never the name that failed. A name that exists but is **gated** on a host
  capability (D15) — `now`, `rand`, `uuid`, `sample`, `shuffle` — is out of reach, not
  misspelled, so its diagnostic names the option instead of a near miss:
  `undefined function 'now': it needs a clock, and the host did not install Options.Now
  (mzs --time)`. A name the host removed with `Unregister` is not called gated: the host
  withheld it on purpose, and the message does not point at the option that would bring it
  back.
* Every row of §5.6 is a diagnostic with a fixed message, produced by the lexer or parser
  before any other error can cascade from it.
* A compile diagnostic whose message names **one mechanical change** carries it as a
  fix-it, `Error.Fix` or `Warning.Fix`: a title and edits, each replacing text on one line
  that it quotes exactly (`Old`), so a tool holding a changed copy can tell it no longer
  applies. These carry one:
  - these §5.6 rows, where the edit leaves code that parses: `def` → `fn`, `not` → `!`
    and `loop` → `while true` where the word starts an expression; `and`/`or` →
    `&&`/`||` where it follows an operand; `elsif` → `else if` right after an `if` with
    no `else`, on its line or the next; `...` → `..<`; `::` → `.`; a `?` ending a name
    removed; and `unless c`/`until c` → `if !(c)`/`while !(c)`;
  - every "did you mean" of a compile error, which replaces the name with the suggestion;
  - a module used without its `include` (§12.8), which adds the line ahead of the first
    statement that is not an include, and ahead of that statement's `##` documentation
    (§3.2), so a `#!` line and a header comment stay first;
  - the `assign-in-condition` warning, which writes `==`.

  A message that asks a person to restructure code (`do … end`, `rescue`, `import`, the
  `to_*` conversions) carries none, and neither does a runtime error. Like messages,
  which diagnostics carry a fix and what it says may change (§21.2); the shape of `Fix`
  and `Edit` is API (§21.1).
* Warnings never fail a compile unless `StrictWarnings`. Each has a **code**, printed in
  brackets after the message (`… never used [unused-variable]`). The code is stable
  (§21.1) and the message is not (§21.2), so the code is what a program, a host and an
  editor key on. The current warnings:

  | Code | Fires on |
  |---|---|
  | `regex-word-boundary` | `\\b` in a regex (§11.5) |
  | `unused-parameter` | a closure parameter that is never read; `_` and the implicit `it` are exempt |
  | `discarded-closure` | a closure literal, or an anonymous `fn` (§4.1), in statement position whose value is discarded |
  | `assign-in-condition` | `=` as the whole condition of an `if`, where `==` was likely meant |
  | `field-shadows-method` | a `record` field named like a stdlib method (§7.8): the field wins on that shape, and the warning names the prefix spelling that still reaches the method |
  | `function-shadows-field` | a call of a function this unit can see whose name is also a field of an included module's record (RFC 0003) |
  | `include-rebinds` | an `include` whose name is already bound |
  | `unused-variable` | a local created inside a function, by an assignment or a destructuring one, and never read. A `_`-prefixed name is exempt, and so is an assignment that is the last statement of a block whose value is received, which is that value (§8.1). A loop body, an `ensure`, and a group or `if` whose value is thrown away receive nothing, so their last assignment is not exempt. Names at file scope are the program's and are not locals, and a `for` header's names are loop variables |
  | `unreachable` | a statement after `return`, `break`, `next`, or a call of the built-in `raise` or `exit`, in the same block; once per block |
  | `constant-condition` | `if true`, `if false` and `while false` written as literals. `while true` is how a loop that ends by `break` is spelled and is not warned about |
  | `duplicate-key` | a dict literal that writes the same constant key twice; the second wins |
  | `self-compare` | `x == x` or `x != x` on one name: true (or false) for every value but NaN, so a typo or a NaN test, which is `is_nan` (§12.5) |
  | `empty-else` | `try { … } else { }`, which discards every error and answers `{}`; `else nil` says that on purpose. The expression form `try x else {}` is a default value and is not warned about |
  | `empty-ensure` | an `ensure { }` with nothing in it |
  | `unused-label` | a loop label (§8.10) that no `break` or `next` names |
  | `assign-to-declaration` | a second `fn` or `record` declaration of a name a named `fn` or a `record` bound, which replaces it; every other write to such a name is a compile error (§8.17). A `:=` in an inner scope and a parameter make new bindings and are not writes. A `fn` or `record` declares only for a binding in its own function, written directly in it: one in a closure records no declaration site for a binding outside the closure, because the closure runs when it is called (a binding inside the closure is its own): one in a function body that writes a binding outside that function is decided as that function's other writes are, because which binding it writes depends on when the body runs. It is `assign-to-declaration` when the binding is a `fn`'s or a `record`'s, and otherwise `assign-outward` unless the function read the name first (RFC 0004); an assignment that reaches a `fn`'s or a `record`'s binding the same way is the compile error of §8.17 |
  | `assign-outward` | a plain `=`, a destructuring `=`, or a named `fn` or `record` declaration in a named `fn`'s body that writes a binding outside that function which the body has not read first, in source order (a read in a branch that does not run still counts; a compound operator reads its target before its value runs; a method or UFCS name counts as a read of the binding it could dispatch to (§8.7), since the compiler cannot tell whether the receiver's own field answers instead; a computed callee's reads come before its call's arguments up to its first part that could write a name, such as a call or an assignment, and the rest count after the arguments; a call in the chain stops the walk after its own receiver, name and arguments). The write is decided as for a const (§8.2): it is reported when a binding outside the function receives it, including one written below the function, and not when the function itself binds the name. A counter reads first (`n = n + 1`, `n += 1`) and is not reported; a closure inside the function is part of its body, and a `for` header's names are loop variables. A write to a `fn`'s or a `record`'s binding is left to §8.17 and `assign-to-declaration` (RFC 0004) |

  A comment `# mzs:allow code[, code…]` allows those codes on its own line when it follows
  code there, and on the next line when it stands alone. `Options.AllowWarnings` allows a
  code everywhere. Both act before `StrictWarnings`, so an allowed rule never fails a
  compile. Warnings are reported in source order.

  `assign-to-declaration` and `assign-outward` were the first step of a staged change
  (§21.4): in 0.7.0, the MINOR that added them, `StrictWarnings` did not promote them.
  From 0.8.0 it promotes them like any other code, and an assignment to a declared name is
  a compile error (§8.17).

---

## 18. Package layout and implementation work-split

```
mzs/                       module "mzs", go 1.26, zero external requires
  go.mod
  SPEC.md                  this document
  value.go                 Value, Kind, constructors, conversions, Interface/From
  odict.go                 OrderedDict
  options.go               Options, DefaultOptions
  interp.go                Interp, New, Compile, Eval, Run, RunResult, Result
  eval.go                  the tree-walking evaluator (statements, expressions, control flow, match)
  call.go                  calls, closures, arity, return/break/next
  ops.go                   arithmetic, comparison, match, truthiness
  errors.go                Error, Warning, sentinel errors, formatting
  builtins.go              global builtins (§12.1)
  record.go                RecordType, the `record` constructor and the shape label (§7.8)
  str.go array.go dict.go num.go regexv.go time.go json.go  method tables (§12.1-12.10)
  fold.go                  case folding, the tables `lower` does not have (§12.2)
  decimal.go crypto.go url.go  the modules of §12.15-12.17
  http.go                  the http module: listener, routing, client (§12.11)
  host.go                  HostFunc, Ctx, Register, RegisterModule, SetGlobal
  limits.go                step counter, deadline, depth, collection/string caps
  async.go                 `async fn`, tasks, waiting, the per-Run lock and the join (§8.14, §12.12)
  internal/token/          Kind, Token, Pos, keyword table, operator table
  internal/lexer/          Lexer (runes in, tokens out, error recovery, no panics)
  internal/ast/            node types, Walk, Print
  internal/parser/         Pratt/precedence-climbing parser, desugarings (§6.2), §5.6 diagnostics
  internal/rx/             Regexp facade, backend selection, pattern parser
  internal/rx/bt/          backtracking engine (Unicode \b, lookaround, backrefs, budget)
  internal/lru/            tiny generic LRU used for programs and regexes
  internal/width/          display width, read by `s.width` and by the REPL's cursor (§12.2)
  internal/printer/        the formatter behind `mzs fmt`: tree in, canonical source out (§15)
  internal/apidoc/         the generated standard-library table `mzs lsp` answers hovers from
  internal/doccomment/     the `##` doc comments above declarations, for `mzs doc` and the LSP (§15.4)
  test.go                  the `test` module: cases, `eq`, the report on Result (§12.18)
  coverage.go              Options.Coverage: statement and branch counts (§15.2)
  engine/                  Engine, Bool, String, Value (§13.6)
  cmd/mzs/                 CLI (§15)
  cmd/mzs/lsp/             the language server: JSON-RPC over stdio on encoding/json alone (§15)
  testdata/                §16.3 author files, corpus JSON, golden token/AST dumps, fuzz seeds
  examples/                forty-odd runnable programs, one per feature area (examples/README.md)
```

Four independent implementers, four seams. Each seam is a package boundary with a frozen
signature, so nobody blocks anybody:

| Owner | Scope | Depends on | Frozen contract |
|---|---|---|---|
| **1. Front end** | `internal/token`, `internal/lexer` | nothing | §3 token kinds, `Token` struct, newline suppression, regex/division rule, `$`-interpolation token stream |
| **2. Parser** | `internal/ast`, `internal/parser` | token, lexer | §4 grammar, §5 precedence and `match`, §5.6 diagnostics, §6 node list and desugarings, `Parse(name, src) (*ast.Program, error)` |
| **3. Runtime** | `value.go`, `odict.go`, `eval.go`, `call.go`, `ops.go`, `interp.go`, `errors.go`, `limits.go`, `async.go`, `host.go` | ast | §7, §8, §9, §13.1–13.5, §14 |
| **4. Library & edges** | `internal/rx`, `internal/rx/bt`, all method-table files, `builtins.go`, `json.go`, `time.go`, `http.go`, `engine/`, `cmd/mzs` | value, host | §11, §12, §13.6, §15, §16 |

Cross-cutting agreements that must not drift: `Value` (owner 3) is imported by owner 4 —
freeze `value.go` first; `rx.Regexp` (owner 4) is referenced by `ast.RegexLit` (owner 2) —
`internal/rx` therefore must not import `internal/ast`. Method tables register themselves
into a `map[Kind]map[string]*method` via `init()`, so owner 4 can add methods without
touching owner 3's files.

Owner 2 additionally owns UFCS resolution (§6.3 step 2), which is the one place the parser
side needs the method tables owned by 4; the seam is a `func(kind Kind, name string) bool`
predicate injected into `Compile`, so neither package imports the other.

Test ownership: owner 1 golden token dumps; owner 2 golden AST dumps and the §5.6 diagnostic
table; owner 3 semantics tables (§7–§9) and limits; owner 4 stdlib tables (§12), regex corpus
(§16.2) and the acceptance corpus (§16.1). Tests are table-driven with an anonymous struct
slice, `t.Run` with a descriptive name, `t.Fatalf`/`t.Errorf`.

---

## 19. Migrating morzebot-backend-v2

mzs is not Ruby-compatible and has no legacy dialect (G3). The stored condition strings are
therefore rewritten **once**, mechanically, before the cutover. This section is the plan.

### 19.1 Why this is cheap

§16 measured the corpus: 272 condition entries, 107 unique, and only two shapes matter.

* `X == 'literal'` — ≈133 entries. Valid mzs as written, except that `'…'` is now a raw
  string (no interpolation), which for a literal changes nothing.
* `X.downcase(.strip) =~ /re/i` — ≈136 entries. Three token substitutions each.
* Everything else — ≈3 expressions, migrated by hand and listed in §19.3.

### 19.2 The codemod

Applied to every `need_eval_*` and `condition` field in the flow storage. The same table
drives the did-you-mean diagnostics of §5.6, so anything the codemod misses fails loudly at
publish time rather than silently at runtime.

| Find | Replace |
|---|---|
| `'$var'` (a `$var` alone inside quotes) | `$var` |
| `"#{expr}"` | `"${expr}"`; `"#{$v}"` → `"$v"` |
| `.downcase` / `.upcase` | `.lower` / `.upper` |
| `.strip` / `.lstrip` / `.rstrip` | `.trim` / `.trim_start` / `.trim_end` |
| ` =~ ` | ` ~ ` |
| `X == /re/` | `X ~ /re/` |
| `.include?(` / `.has_key?(` / `.cover?(` | `.has(` |
| `.empty?` / `.blank?` / `.any?` / `.all?` / `.none?` | `.empty` / `.blank` / `.any` / `.all` / `.none` |
| `.to_i` / `.to_f` / `.to_s` / `.to_a` / `.to_h` / `.to_json` | `.int` / `.float` / `.str` / `.array` / `.dict` / `.json` |
| `.length` / `.size` | `.len` |
| `.gsub(` / `.sub(` | `.replace(` / `.replace_first(` |
| `.scan(` / `.match?(` / `.match(` | `.matches(` / `~` / `.captures(` |
| `.select(` / `.collect(` / `.detect(` / `.inject(` | `.filter(` / `.map(` / `.find(` / `.reduce(` |
| `JSON.parse(` / `JSON.generate(` | `json.parse(` / `json(` |
| `%w[a b c]` | `["a", "b", "c"]` |
| `{k: v}` | `{k: v}` |
| `{ \|x\| … }` | `{ (x) -> … }` |
| `->(x) { … }` / `&fn` | `{ (x) -> … }` / `fn` |
| `puts(` / `p(` | `println(` / `debug(` |
| `gets` / `raw_input(` / `readline(` | `input(` |
| ` and ` / ` or ` / `not ` | ` && ` / ` \|\| ` / `!` |
| `a rescue b` | `try a else b` |
| `x&.y` | `x?.y` |
| `a...b` | `a..<b` |
| `if … do … end`, `elsif`, `unless`, `until`, `loop do` | brace forms (§5.6) |
| `$v <op> <number>` where `<op>` is `< <= > >= + - * /` | `$v.int <op> <number>` |

The last row is the only semantic rewrite: host values are strings and mzs does not coerce
(§9.1). It is decidable syntactically — a `$var` adjacent to a numeric literal under an
arithmetic or ordering operator — and it covers corpus rows 14, 15 and 29.

### 19.3 The three hand-migrated expressions

1. **Row 40** stores a Ruby array literal in a `$var`
   (`"['14:00 - 14:30', '14:30 - 15:00']"`) and used the `eval` builtin to read it back.
   `eval` does not exist in mzs. The **stored value** migrates to JSON
   (`["14:00 - 14:30", "14:30 - 15:00"]`) and the expression becomes
   `json.parse($times).has(t)`. This is a data migration, not a code one; run it in the same
   pass.
2. **Rows 38/39** chained `.first[...]` and relied on `nil[k]` being `nil`. Rewrite to
   `json.parse($__webhook_res).dig(0, "generated_text") ?? "…"`, which is nil-safe by
   construction.
3. **Plain-text `need_eval_answer` fields** were "evaluated" and fell back to their own text
   via the bareword shim. There is no shim (§9.3); `compat.Engine.String` returns the literal
   text when `Compile` fails, which is where the fallback belongs.

### 19.4 Host-side changes

1. `pkg/engine/eval/eval.go`: delete the `exec.Command("ruby", …)` runner. Keep the package's
   exported functions; make them thin forwarders:

   ```go
   var engine = compat.New(compat.Options{Timeout: time.Second})
   func Bool(ctx context.Context, expr string, vars map[string]string) (bool, error)    { return engine.Bool(ctx, expr, vars) }
   func String(ctx context.Context, expr string, vars map[string]string) (string, error) { return engine.String(ctx, expr, vars) }
   ```

   `Translate` is gone: values are bound, never substituted (§10).

2. `pkg/engine/blocks/condition.go` keeps its `first_right` loop and its "error ⇒ no match"
   rule unchanged. Nothing else in `blocks/` changes.
3. `need_eval_buttons` switches from `String` to `compat.Value` and serialises the resulting
   Array/Dict directly, which removes the current string round-trip.
4. The publish-time validator becomes `mzs.Compile` plus a capability check (no host
   functions referenced) plus the §11.5 warnings. Do not port
   `validators/condition_validator.rb`: it rejects `.downcase`, `.strip` and `=~`, which
   >99% of production conditions use.
5. `ruby_script` blocks (`DEVELOPMENT_ONLY`, 3 files) are out of scope for the cutover; they
   can move to mzs later, since mzs is a full language.

### 19.5 Cutover

1. Run the codemod over a **copy** of the flow storage; compile every migrated expression
   with `mzs.Compile`. Anything that fails to compile is a codemod gap — fix the codemod, not
   the expression, and re-run.
2. Shadow mode for one week: evaluate both the Ruby original (against the untouched storage)
   and the migrated mzs expression on live traffic, logging every disagreement with the
   expression, the vars and both results.
3. Expected disagreements, all of them Ruby bugs the migration fixes: values containing an
   apostrophe (`О'Брайен`), spaces (`Стрижка c фейдом`) or emoji (`EN 🇬🇧`), which the
   textual-substitution path turned into syntax errors and therefore into "no match".
4. Delete the Ruby path when the disagreement rate, excluding the class in step 3, is zero.
   Then apply the codemod to the live storage.

---
## 20. Reserved and out of scope for v0.1

Reserved syntax — lexed or parsed as an error today so it can be added later without breaking
anyone: `@ivar` (except a loop label glued to its keyword, §8.10), `@@cvar`, `<<`/`>>`, `|>`, `**kwargs` as a parameter, string mutation.

`class`, `module`, `yield` and `defer` are **not** reserved. They are ordinary identifiers
(§3.5): `class = 1; yield = 2; defer = 3; module = 4` binds four variables, and `defer { 1 }`
calls a function named `defer` with a closure. Nothing promises any of them a future meaning.
A feature that ever spends one must either be read positionally, the way `record`, `async` and
`from` are, in a shape that no program written today can have, or bump the MINOR and name its
break in the CHANGELOG (§21.4).

`import`, `require` and `use` are not reserved for a future feature: mzs has the feature and
spells it `include` (§12.8), so each of them is an ordinary identifier that the parser
diagnoses with that fix-it when it is written in the dependency shape (§5.6).

Destructuring is no longer reserved: `a, b = pair` and the binding `match` arm `[x, y] -> …`
are §8.15, and the rest element `a, *rest = xs` landed together with the splat at a call
site, as this section required (§8.15, §8.16; RFC 0001). What stays reserved is `**kw` as a
*parameter*.

`<<` and `>>` stay reserved even though the shifts arrived: they are the functions `shl`
and `shr` (§12.5), so nothing spends the lexeme. `&`, `|` and `^` are not reserved either —
each is a diagnostic naming its function (§5.6), and that is where they will stay, because
`&` beside `&&` is exactly what D16 exists to prevent.

`<<~HEREDOC` is no longer reserved: it is §3.7's third string form, in one shape rather
than the three most languages ship — `<<~TAG` with the common indentation shed, `<<~'TAG'`
raw. It cost `<<` nothing, because `<<~` is three runes and is matched before the operator
table (§3.9), so `a << b` is the two comparisons it always was.

`class`, `module` and inheritance stay out for good, and the reason is now something a
program can point at: `record` (§7.8) is the shape half of what a class was wanted for, and
it is a label over a dict rather than a second object model. The half it leaves out —
methods bound to a type — is what D18 already answers: a function over a shape is reached
as `total(cart)` and as `cart.total`, and that is one namespace instead of two.

The multi-statement `try` is no longer reserved: `try { … } else { … } ensure { … }` is
§8.11, and it arrived the way that entry predicted — as sugar, with no grammar conflict,
because the only thing `{` could have meant in that position was a closure nobody wrote.
`ensure` is the keyword it cost (§3.5).

Explicitly out of scope, permanently: shared-memory parallelism, `system`, reflection over
Go types, user-defined operator overloading, and any dependency outside the Go standard
library. Concurrency itself is in — `async fn` (§8.14) — under the rule that makes it safe:
one goroutine of a Run evaluates at a time, so there is no memory model for a script to
learn and no lock for it to forget.
Filesystem access is not out of scope but is not the language's either: `io` (§12.13) and
`include … from` (§12.8) both go through an interface the *host* implements, so the
capability exists and the policy is never mzs's. Starting a process is the line that does
not move — there is no `system`, no `exec`, no `spawn`, and no option that would add one.

---

## 21. Stability and versioning

`mzs --version` prints one string, `CHANGELOG.md` says what each version changed, and this
section says what a version *promises*. That is the question a host has to answer before it
can update without reading the diff — and the reason it is answered here rather than in a
release note is that the promise is about this document: what follows names the parts of
the specification that are load-bearing for somebody else's code.

### 21.1 What is stable

A version is `MAJOR.MINOR.PATCH`. Within one MAJOR a program that runs today runs the same
way tomorrow, and a Go program that compiles against the API today still compiles. While
MAJOR is `0` there is one exception to that, and only one: a break that is **deliberate**,
bumps the MINOR and is written down (§21.4). So `0` means "young", not "anything may
happen" — a quiet break is allowed at no version, and `0.1.1` never breaks `0.1.0`.

| Stable | What that means |
|---|---|
| **Syntax** (§3, §4, §5) | a program that parses keeps parsing, and keeps parsing to the same tree. Reserved syntax (§20) is not a promise in the other direction: it is an error today and may become a feature. |
| **Semantics** — D1–D19 (§2) and everything §7–§11 derives from them | the value of an expression does not change. `7 / 2` is `3`, `[]` is truthy, a dict iterates in insertion order, one goroutine of a Run evaluates at a time. |
| **Standard-library names** (§12) | a name that exists keeps existing and keeps working in both spellings UFCS gives it (D18), and a call to it that is valid stays valid and keeps its meaning. A name may gain an optional parameter — `trim` gained its cutset (RFC 0016) — because no call that worked changes; it may not lose one or make one required. Removal is not a thing that happens — §21.3 is what happens instead. |
| **Module names and their members** (§12.8) | including which host capability each one is gated behind: a module that needs no `Options` field today will not start needing one. |
| **The Go API** (§13) | `Value`, `Options`, `Interp`, `Program`, `Result`, `Error`, `FileSystem`, `ModuleLoader`, the sentinels, and every exported method of theirs. New `Options` fields are additive and keep the zero value meaning what it means now: the safe answer (D15). |
| **The CLI** (§15) | the flags and subcommands that exist keep their spelling and meaning, `$ARGV` keeps its shape, and the exit codes keep theirs — `0`, `1`, `2`, `3` are what a supervisor already branches on. |
| **Warning codes** (§17) | a code that exists keeps naming the same rule, so a `# mzs:allow` comment and an `Options.AllowWarnings` list keep working. A new rule gets a new code; a release may add warnings, which is why `StrictWarnings` hosts read the CHANGELOG. |

### 21.2 What may change in any release

| Not stable | Why |
|---|---|
| The **text** of a diagnostic (§17) | the message, its wording, its fix-it and its position may improve. What is stable is *that* a program is refused, and the error kind (§13.5) it is refused with — which is the half a program can branch on, and the reason `try` matches on `kind` rather than on prose. |
| Everything under `internal/` (§18) | it is not importable, and the split between those packages is an implementation detail. `mzs/` and `engine/` are the API. |
| **Performance** and allocation counts (§14.4) | the targets are targets. A run that got faster is not a break. |
| **Additions** | a new function, module, flag or `Options` field is not a break. The only thing a new name can collide with is a local variable of the same spelling, and locals shadow the library, so the collision resolves in the program's favour (§8.7). |
| Anything this document does not fix | the exact text of `#<fn f>`, the order two tasks resume in after a wait, the wall-clock cost of a step. Where this document is silent, do not depend on what the implementation happens to do — ask for the guarantee instead, and it lands here. |

### 21.3 Deprecation: a name becomes a diagnostic

**A name is never removed.** When an operation is renamed, the old spelling stops being a
name and becomes a compile-time diagnostic that says the new one:

```
-e:1:10: syntax: undefined method 'downcase'; did you mean 'lower'?
  "ПРИВЕТ".downcase
           ^
```

That is the `renameTable` of §19.2 — the same table the codemod is driven by, and the same
mechanism §17 uses. The rule it enforces is D17's: "one name per operation" is paid for with
a diagnostic, never with a silent removal, and a rename that does not land in that table in
the same change is an incomplete rename. So the worst a rename can do to a
program is refuse to compile it, with the fix printed under the caret; it can never change
what the program means.

The same shape covers a name that is *withdrawn* rather than renamed: it keeps failing with
a message that says what to write instead. What none of this covers is a name that never
existed — a misspelling is a near-miss suggestion (§17), not a promise.

### 21.4 The one exception, while MAJOR is `0`

The MAJOR is `0`. What a MAJOR of `0` buys is exactly one thing: the promise of §21.1
may be broken **deliberately** — with a MINOR bump, a `CHANGELOG.md` entry that says what
moved, and a diagnostic under §21.3 wherever a diagnostic can carry the reader across. So
`0.2.0` may break a program `0.1.0` ran, and it has to say so in the changelog; `0.1.1` may
not. It is not a licence for a quiet change; there is no such licence at any version. `1.0`
is the release that gives the exception up and needs a MAJOR bump instead, and the acceptance
corpus of §16 is what it will be measured against.

### 21.5 One version string

The version lives in one place in the source (`cmd/mzs/main.go`), and CI checks that
`mzs --version` agrees with the newest version section of `CHANGELOG.md` and with every
version `README.md` and `docs/` print. The documentation half is checked in the strict
direction — no page may print a version that is not the current one — because a page still
printing the previous release beside one printing this release is exactly the disagreement
worth catching. A version that means anything has to be the same version everywhere it is
written down, and each copy of a string is another chance for it not to be, so the check is
a build step rather than a habit.

A version is released by landing it. When a commit on `main` passes CI and the version it
prints has no published release yet, the release workflow (`.github/workflows/release.yml`)
tags it `vX.Y.Z` and publishes a GitHub release whose notes are that version's
`CHANGELOG.md` section, with an executable for each platform. A tag that already points at
another commit is an error, not a release. A change that adds anything bumps the
MINOR; one that only fixes bumps the PATCH.

---

*End of specification.*
