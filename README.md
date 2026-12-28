# mzs

**A small scripting language for text, data and one-liners — and a Go library you can embed.**

[![CI](https://github.com/morzecrew/mzs/actions/workflows/ci.yml/badge.svg)](https://github.com/morzecrew/mzs/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/morzecrew/mzs/graph/badge.svg)](https://codecov.io/gh/morzecrew/mzs)

```sh
mzs -e '"  HELLO ".lower.trim'                  # hello
mzs -e '(1..10).filter { it.even }.sum'         # 30
mzs -e '"a,b,a".split(",").tally' --json        # {"a":2,"b":1}
```

📚 [Documentation](docs/README.md) · 📐 [Specification](SPEC.md) · 🧪 [Examples](examples/README.md)

---

## Install

```sh
git clone https://github.com/morzecrew/mzs.git && cd mzs
go install ./cmd/mzs           # → $(go env GOPATH)/bin/mzs
mzs --version                  # mzs 0.11.0
```

Go 1.26 or newer, and nothing else. `CGO_ENABLED=0 go build -o bin/mzs ./cmd/mzs` gives one
standalone binary you can copy anywhere, fully static on Linux. (The `-o` is required in a clone: the library
package is the `mzs/` directory, so the default output name is taken.) Or download a
prebuilt executable for Linux, macOS or Windows from the
[releases](https://github.com/morzecrew/mzs/releases), from `0.2.0` on.

## Run

| Command | What it does |
|---|---|
| `mzs script.mzs a b` | run a file; the arguments arrive in `$ARGV` |
| `mzs -e 'expr'` | a one-liner; its value is printed for you |
| `cat data \| mzs -n -e '$_…'` | run the program once per input line, the line in `$_` |
| `cat script.mzs \| mzs` | take the program from stdin |
| `mzs` | the REPL — arrow keys, history, Tab completion, coloured as you type |
| `mzs fmt -w src/` | one spelling of a program, with nothing to configure |
| `mzs test` | run the `*_test.mzs` files, each in its own isolated run |
| `mzs lsp` | the language server: the compiler's diagnostics and their quick fixes, in your editor |
| `mzs doc lib.mzs` | the file's declarations and their `##` doc comments, as Markdown |

→ [every flag](docs/cli/README.md) · [pipes and line mode](docs/cli/input.md) ·
[fmt, test, the language server and doc](docs/cli/tools.md)

## Quick start

```ruby
include json

orders = [
  {id: 1, user: "ivan", total: 1500},
  {id: 2, user: "olga", total: 4200},
  {id: 3, user: "ivan", total:  800},
]

report = orders
  .group_by { it["user"] }
  .map { (user, rows) -> {user: user, orders: rows.len, total: rows.sum { it["total"] }} }
  .sort_by { -it["total"] }

for r in report {
  println("${r["user"]}: ${r["orders"]} orders, ${r["total"]} total")
}

println(report.json)
```

```sh
$ mzs report.mzs
olga: 1 orders, 4200 total
ivan: 2 orders, 2300 total
[{"user":"olga","orders":1,"total":4200},{"user":"ivan","orders":2,"total":2300}]
```

## The language in one screen

```
n = 42        0xff   1_000_000   1.5   1e9        # int, float
s = "hello"   'raw \n stays two characters'       # string, indexed in runes
re = /hello|hi/i                                  # regex
xs = [1, 2, "three"]                              # array
d  = {name: "Ivan", price: 1500}                  # dict, insertion-ordered
m  = {1 -> "A", 2.5 -> "B", nil -> "C"}           # `->` for a key that is not a string
f  = { (x) -> x * 2 }                             # closure
g  = fn(a, b) { a + b }                           # anonymous fn: a function value
h  = (a, b) -> { a + b }                          # …the same function, arrow-spelled

t  = <<~TEXT                                      # heredoc: the lines below, dedented
       dear ${name},                              # `<<~'TEXT'` for the raw form
       your table is ready.
     TEXT
```

```
if x > 3 { "big" } else { "small" }               # every form has a value
if code in 200..<300 { "ok" }                     # `in` asks a range, array, dict or string
while x < 5 { x += 1 }
for k, v in d { println("${k}=${v}") }
x = 1 if ready                                    # statement modifiers

intent = match text {                             # instead of an if/else-if ladder
  in ["yes", "sure"]  -> "confirm"
  /\bhelp\b/i         -> "support"
  in 1..5             -> "small"
  else                -> "unknown"
}
```

```
fn greet(name, greeting = "Hello") { "${greeting}, ${name}!" }
greet("Ann", greeting = "Привет")                 # a named argument binds by parameter
fn sum_all(*nums) { nums.sum }
xs.map { it * 2 }                                 # `it` when you name no parameter
a, b = [b, a]                                     # destructuring: a swap needs no temporary

record Money(amount, currency = "RUB")            # a name for a shape, still a dict
m = Money(1500); m.amount; type(m) == "Money"     # fields by name, and a type to match on

v = try json.parse(s) else {}                     # an error is a value you decide about
try { take() } ensure { release() }               # the ensure runs on every way out
try f() else (e) { match e["kind"] { "json" -> …; else -> raise(e) } }   # kinds, not prose
raise("not allowed")     assert(x > 0, "x > 0")     exit(1)   # …and the way out
```

→ [the language, page by page](docs/language/README.md)

## What you can write in it

| | Example | Docs |
|---|---|---|
| **Text and Unicode** | `"  ПРИВЕТ ".lower.trim.capitalize` → `Привет` · `"Straße".casefold`, `"日本".width` | [strings](docs/stdlib/strings.md) |
| **Multi-line templates** | `<<~SQL` … `SQL` — dedented, interpolated, or raw with `<<~'SQL'` | [strings](docs/language/strings.md) |
| **Shapes of your own** | `record Money(amount, currency)` — `m.amount`, `type(m)`, `match m { Money -> … }` | [values](docs/language/values.md) |
| **Regex, two engines** | `"нужна CRM" ~ /\bcrm\b/i` — Unicode `\b`, rune indices, lookahead | [regex](docs/language/regex.md) |
| **Collections** | `xs.group_by { it["k"] }.map { … }.sort_by { -it["n"] }` · `a.union(b)`, `a.to_set` | [arrays](docs/stdlib/arrays.md) · [dicts](docs/stdlib/dicts.md) |
| **Input that does not fit** | `(1..1e9).seq.filter { … }.take(3).array` — pulled, never materialised | [sequences](docs/stdlib/sequences.md) |
| **JSON both ways** | `json.parse(s).dig("a", 1)` · `x.json` | [json](docs/modules/json.md) |
| **Money that adds up** | `decimal.str(decimal.plus(decimal.of("0.1"), decimal.of("0.2")))` → `0.3` | [decimal](docs/modules/decimal.md) |
| **Files, stdin, env** | `io.lines.filter { it ~ /ERROR/ }.len` — a line at a time, so a 15 MB log is fine | [io](docs/modules/io.md) |
| **HTTP client and server** | `http.serve(":8080", {"GET /hi/{name}": { (req) -> req["params"]["name"] }})` | [http](docs/modules/http.md) |
| **Webhooks that verify** | `crypto.equal(crypto.hmac($SECRET, body), sig)` — HMAC, sha256, base64, hex | [crypto](docs/modules/crypto.md) |
| **URLs both ways** | `url.parse(u)["query"]["page"]` · `url.build({scheme: "https", host: h, query: q})` | [url](docs/modules/url.md) |
| **Concurrency** | `tasks.race(mirrors.map { fetch(it) })` — the first answer, the others cancelled · `sleep(0.2)` | [async](docs/language/async.md) |
| **Modules of your own** | `include cart from "./cart.mzs"` · `include money from "money"` — a library on `$MZSPATH` | [modules](docs/modules/custom.md) |
| **Tests of your own** | `test.case("rounding") { test.eq(total(cart), decimal.of("30.00")) }` — run by `mzs test` | [test](docs/modules/test.md) |
| **Shell pipelines** | `cat access.log \| mzs -n -e '$_.split(" ")[0]'` | [line mode](docs/cli/input.md) |
| **Embedding in Go** | `in.Eval(ctx, "$price.int + 1200", vars)` | [embedding](docs/embedding/README.md) |

## Embed it in Go

```go
in := mzs.New(mzs.Options{Timeout: time.Second})

prog, err := in.Compile("rule#12", `$text.lower.trim == "yes"`)
if err != nil { return err }

v, err := in.Run(ctx, prog, map[string]mzs.Value{"$text": mzs.Str("  YES ")})
// v.Truthy() == true
```

A `*Program` is immutable and goroutine-safe: compile once, run it from as many goroutines as you
like, each run isolated in its own frame. Host values are **bound, not substituted into source**, so
a quote, a space or an emoji inside a value can never reach the parser.

One precompiled one-liner with bound variables, `go test -bench Condition` on a 16-core laptop:

```
BenchmarkCondition/equality               835 ns/op    1288 B/op   10 allocs/op
BenchmarkCondition/lower_trim_equality   1617 ns/op    1616 B/op   16 allocs/op
BenchmarkCondition/re2_regex             1527 ns/op    1489 B/op   14 allocs/op
BenchmarkCondition/backtracking_regex    1502 ns/op    1513 B/op   16 allocs/op
BenchmarkCondition/match_ladder          1927 ns/op    1976 B/op   22 allocs/op
```

→ [the Go API](docs/embedding/README.md) · [your own functions](docs/embedding/functions.md)

## Safe by default

A script cannot start a process, read a file, learn the time or produce a random number unless the
host hands that capability over. There is no `eval`, no `require`, no way to compile new source at
run time. Every run is bounded:

| Setting | Default | Bounds |
|---|---|---|
| `Timeout` | 1 s | wall-clock time of one run |
| `StepBudget` | 5,000,000 | interpreter steps |
| `MaxDepth` | 200 | call depth |
| `MaxTasks` | 64 | concurrent `async fn` tasks |
| `MaxCollection` | 1,000,000 | elements materialised by one operation |
| `MaxStringBytes` | 8 MiB | one constructed string |
| `MaxMemory` | 64 MiB | bytes held live in script values at once |
| `RegexSteps` | 200,000 | backtracking budget of one regex call, also charged to `StepBudget` |
| `MaxRegexBytes` | 4 KiB | a pattern compiled while the run runs (`regex(…)`) |

The checks sit inside the node-walking loop, so `while true { }` is interrupted mid-iteration, and
no limit is catchable by `try` — nor does an `ensure` run after one: what ends the run ends it.
A panic anywhere inside becomes an ordinary error at the `Run`
boundary: a script cannot bring its host down.

→ [sandbox and limits](docs/reference/sandbox.md)

## Documentation

| Section | What is in it |
|---|---|
| [Getting started](docs/getting-started/README.md) | install, a first program, the REPL, a one-liner cheat sheet |
| [CLI](docs/cli/README.md) | flags, exit codes, pipes and line mode, diagnostics, `fmt`/`test`/`lsp` |
| [Language](docs/language/README.md) | values, operators, control flow, functions, errors, async, regex |
| [Standard library](docs/stdlib/README.md) | every built-in function, by kind |
| [Modules](docs/modules/README.md) | `json`, `math`, `time`, `io`, `http`, `test`, and your own |
| [Embedding in Go](docs/embedding/README.md) | the host API: values, functions, capabilities, errors |
| Reference | [sandbox and limits](docs/reference/sandbox.md) · [limitations](docs/reference/limitations.md) · [verification](docs/reference/verification.md) · [compatibility](docs/reference/compatibility.md) |
| [RFCs](rfcs/README.md) | what the language does not have yet: [the audit](rfcs/0000-audit.md) and twenty draft proposals |

The normative description is [`SPEC.md`](SPEC.md); the runnable one is
[`examples/`](examples/README.md) — 40 programs, from the value model to a maze solver, an HTTP
service and `async fn`.

## Verification

```sh
gofmt -l .          # silent
go vet ./...
go test -race ./...
for f in examples/*.mzs; do mzs --check --time "$f"; done
mzs test examples/  # the tests written in mzs itself
```

The same five commands run on every push ([CI](.github/workflows/ci.yml)), with coverage going to
[Codecov](https://codecov.io/gh/morzecrew/mzs).

## License

MIT — see [`LICENSE`](LICENSE).
