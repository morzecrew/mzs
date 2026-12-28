# Functions and closures

`fn` declarations, `{ … }` closures, and the two rules that make them one thing: a trailing
closure is the last argument, and `x.f(y)` is `f(x, y)`.

## `fn`

```
fn add(a, b) { a + b }
add(2, 3)                                  # 5
```

Parameter lists are always parenthesised. `return` is optional — the value is the last
expression evaluated; `return` exists for early exit.

```
fn classify(n) {
  return "negative" if n < 0
  n == 0 ? "zero" : "positive"
}
```

**Top-level** `fn`s are hoisted, so order does not matter and mutual recursion works.

```
x = a(); fn a() { "hoisted" }; x           # hoisted
fn f() { g() }; fn g() { 7 }; f()          # 7
```

A `fn` written inside any `{ … }` is an ordinary declaration in that scope: visible from that
point on, and gone afterwards. Both `if true { fn g() { 1 } }; g()` and
`fn f() { g(); fn g() { 1 } }` report `name: undefined function 'g'`.

## Anonymous functions: `fn(…) { … }` and `(…) -> { … }`

Leave the name out and the `fn` is an expression: a value that is not hoisted and binds
nothing, so the only way to reach it is the value itself.

```
add = fn(a, b) { a + b }
add(2, 3)                                  # 5
fn(x) { x * 3 }(5)                         # 15 — called where it stands
[1, 2, 3].map(fn(x) { x * 2 })             # [2,4,6]
ops = {add: fn(a, b) { a + b }}; ops["add"](1, 2)      # 3
```

The same function has a second spelling, with the keyword dropped and an arrow in its
place. The parameters sit outside the braces either way, so the braces are the **body**:

```
add = (a, b) -> { a + b }
add(2, 3)                                  # 5
(x) -> { x * 3 }(5)                        # 15
[1, 2, 3].map((x) -> { x * 2 })            # [2,4,6]
```

The body is braced. `(x) -> x * 2` is a diagnostic naming both replacements, because the
braceless arrow already means the closure below:

```
f = (x) -> x * 2
# -e:1:9: syntax: an arrow function's body is braced: (x) -> { x * 2 }, or write the closure { (x) -> x * 2 }
```

Two places read `(…) ->` before this rule does and keep their own meaning: the header of an
`if`/`while`/`for`/`match`, where the `{` opens the body, and a `match` arm's pattern, where
the `->` opens the arm. Parentheses settle both — `if ((x) -> { x })(1) { … }` — exactly as
they do for a trailing closure.

Either spelling is a **function**, not a closure, in the two ways you can tell them apart:
its arity is checked, and `return` returns from it rather than from the function around it.

```
f = fn(a, b) { a + b }; f(1)
# -e:1:25: argument: function expects 2 argument(s), got 1
fn outer() { g = fn() { return 1 }; g(); "still here" }; outer()    # still here
```

So the choice is about what the body does: `{ … }` for the short one a library calls,
`fn(…) { … }` or `(…) -> { … }` for the one with an interface of its own. `async` keeps the
keyword spelling, `async fn(…) { … }` — see [async](async.md).

## Default parameters and `*rest`

Defaults are ordinary expressions evaluated at the call, and may read the parameters bound
before them.

```
fn greet(name, greeting = "Hello") { "${greeting}, ${name}" }
greet("Ann")                               # Hello, Ann

fn slice_of(xs, from = 0, upto = xs.len) { xs.slice(from, upto - from) }
slice_of([1, 2, 3, 4, 5], 1)               # [2,3,4,5]

fn tag(name, *classes) { classes.json }
tag("div", "big", "red")                   # ["big","red"]
tag("div")                                 # []
```

Arity is checked for every `fn`, named or not; `*rest` makes it variadic (`arity` is `-1`).

```
fn add(a, b) { a + b }; add(1)
# -e:1:25: argument: add expects 2 argument(s), got 1
```

## Named arguments

An argument written `name = value` binds the parameter of that name, so a defaulted
parameter in the middle can be skipped instead of shifted:

```
fn area(w, h = 2, unit = "cm") { "${w * h} ${unit}²" }

area(3)                    # 6 cm²
area(3, 5)                 # 15 cm²
area(3, unit = "m")        # 6 m²      — `h` keeps its default
area(h = 5, w = 3)         # 15 cm²    — any order, once every argument is named
```

Names come after the positional arguments, each name is given once, and both of those are
caught while parsing. The rest is caught at the call, where the parameter list is known:

```
fn area(w, h = 2) { w * h }

area(3, z = 1)     # argument: area has no parameter named 'z'; it takes 'w' and 'h'
area(3, w = 1)     # argument: area got two values for parameter 'w': one by position and one by name
area(h = 1)        # argument: area is missing a value for parameter 'w'; it takes 'w' and 'h'
area(w = 1, 2)     # syntax: a positional argument may not follow a named one
```

Named arguments work wherever a script function does — a closure, an anonymous `fn`, a
UFCS method call, an `async fn`, a module's exported function:

```
g = { (x, y) -> x - y }; g(y = 1, x = 9)          # 8
fn area(w, h = 2) { w * h }; 3.area(h = 4)        # 12   the receiver is still `w`
```

Only a script function has parameter names. Builtins, host functions and stdlib methods
take their arguments by position, and a name there is an error rather than a guess:

```
print(len = "x")   # argument: print takes its arguments by position, so 'len = …' has no parameter to bind
```

Two spellings that are *not* named arguments: `f(a: 1)` (a dict is written `f({a: 1})`),
and an assignment in argument position, which needs its own parentheses — `f((x = 5))`.

A **trailing closure cannot be combined with a named argument**. The closure is a
positional argument written after the parentheses, so "the closure is the last argument"
and "a positional argument may not follow a named one" would point at different
parameters. Both unambiguous spellings stay:

```
fn retry(times = 1, body) { … }

retry(3) { … }                  # every argument by position, closure included
retry(times = 3, body = { … })  # every argument by name
retry(times = 3) { … }          # syntax: a trailing closure is a positional argument, …
```

## Parameter contracts

A parameter may name the kind it accepts. The call checks it as the parameter is bound,
and a wrong kind is an `argument` error at the argument that brought it — not a `type`
error three calls further in:

```
fn pay(amount: int, to: string) { "${to} gets ${amount}" }

pay(1500, "Ann")           # Ann gets 1500
pay("1500", "Ann")
# -e:4:5: argument: pay: 'amount' expects int, got string ("1500")
```

The names are the ones `is` accepts, except `nil`: `int`, `float`, `string`, `bool`, `array`,
`dict`, `regex`, `function`, `range`, `seq`, `time`, `task`, `number` (an int or a float),
and the name of a record, a variant or an enum. A kind's name means the kind even beside a
record of that name, except `number` and `task`: once a record or enum of either name has
been declared in the run, the contract means that shape instead. A trailing `?` admits nil:

```
fn label(text: string, width: int? = nil) { width ? text.ljust(width) : text }
fn total(*prices: number) { prices.sum }
record Money(amount: int, currency: string = "RUB")
[1, 2].map { (x: int) -> x * 2 }
```

What is checked, and when:

* Each parameter right after it is bound — by position, by name or by its default — and
  before the next parameter's default runs. A default is checked like an argument.
* Every element a `*rest: int` collects. When it collects none, the name is still
  resolved, so an unknown one is reported at the call.
* Nothing after the call starts: `m["amount"] = "x"` on a `Money` is not checked. A
  contract guards the door, not the room.

There is no conversion. A value from the bot engine's flow storage is a string (an embedder
may bind values of any kind), so `pay($amount)` fails on such a value where
`pay($amount.int)` was meant — which is the mistake contracts exist to catch at the
boundary. A function without contracts behaves exactly as before.

## Splat and spread

`*` passes an array's (or a range's) elements as positional arguments, and `**` passes a
dict's entries as named ones. The callee checks its arity on what arrives, as for any call.

```
fn area(w, h = 2, unit = "cm") { "${w * h} ${unit}²" }

dims = [3, 5]
area(*dims)                  # 15 cm²
area(3, **{unit: "m"})       # 6 m²
max(*[3, 9, 2])              # 9 — builtins and methods take positions too
```

A parameter given twice — by two spreads, or by a spread and a written `name = …` — is an
error, never last-wins:

```
area(**{w: 1}, w = 2)
# argument: argument 'w' is given twice, once through '**'; a spread never overrides
```

The same two operators build literals: `[*a, x, *b]` concatenates, and `{**defaults, k: v}`
copies a dict's entries and then overrides one. A later entry keeps the earlier one's
place, and the result is always a plain dict, even when the source was a record.

```
[*[1, 2], 3, *(4..5)]                  # [1,2,3,4,5]
{**{unit: "cm", h: 2}, unit: "m"}      # {"unit":"m","h":2}
```

`*` takes an array or a range. A seq is refused, because it may never end — write
`*s.take(n).array`. `**` takes a dict.

## Closures and `it`

`{ … }` is the closure form of a function value — the other is the anonymous `fn` above.
With no parameter list it declares one implicit parameter named `it`.

```
[1, 2, 3].map { it * 2 }                   # [2,4,6]
[1, 2, 3].map { (x) -> x * 2 }             # [2,4,6]
{ () -> 42 }.call()                        # 42
{ (a, b) -> a + b }.arity                  # 2
```

`it` is an ordinary local: an explicit parameter shadows it, and a nested closure gets its own
— `[1, 2].map { [it].map { it * 10 } }` is `[[10],[20]]`.

Closure literals are **exempt** from the arity check, because library functions decide how
many values to pass: extra arguments are dropped, missing ones are `nil`.

```
{ 42 }.call(9)                             # 42
inspect({ (x) -> x }.call())               # nil
[1, 2].each { (a, b, c) -> println(inspect([a, b, c])) }   # [1,null,null] / [2,null,null]
```

`return`, `break` and `next` inside a closure reach the enclosing function or loop:

```
fn f(xs) { xs.each { return "early" if it > 1 }; "end" }
f([1, 2, 3])                               # early
[1, 2, 3].each { break 1 }                 # 1
[1, 2, 3].map { next 0 if it == 2; it }    # [1,0,3]
```

## Functions are values

```
double = { (n) -> n * 2 }
[1, 2, 3].map(double)                      # [2,4,6]
fn f() { 1 }; g = f; g()                   # 1
fns = {inc: { it + 1 }}; fns["inc"](4)     # 5
type({ it })                               # function
str({ it })                                # #<fn>
```

A trailing closure is appended as the last argument and binds to the nearest preceding call:

```
[1, 2, 3].reduce(0) { (a, b) -> a + b }    # 6
[3, 1, 2].map { it }.join(",")             # 3,1,2
```

Paren-less calls with arguments do not exist (`println "hi"` is a syntax error), and calling a
non-function is an error: `5(1)` is `type: not a function: int`.

## Closures capture by reference

The captured environment is shared, not copied, which is how state lives outside both closures
that touch it:

```
fn make_counter(start = 0, step = 1) {
  n = start
  {tick: { n += step; n }, peek: { n }}
}
c = make_counter(100, 5); c["tick"].call(); c["tick"].call(); c["peek"].call()   # 110
```

## UFCS

`x.f(y)` is `f(x, y)`. It resolves to a function named `f` that you can see — one you
declared, a closure in a variable, a function the host registered — first, then to the
stdlib method table for `x`'s kind. A function you write is a method the moment it
exists — of any kind:

Two cases are not interchangeable. A record's own field answers `m.f` and has no prefix
spelling, and a variable that holds something other than a function is skipped by `x.f`
but not by `f(x)`: after `count = 0`, `[1, 2, 3].count { it > 1 }` is `2` while
`count([1, 2, 3], { it > 1 })` is `not a function: int`.

```
fn shout(s) { s.upper + "!" }
"yes".shout                                # YES!
fn f(s) { s }; 5.f                         # 5
```

Your function wins in both spellings, so a function with a stdlib name replaces that row
wherever the function is visible — and a row the library adds later cannot take a method
away from a program that already defines one:

```
fn len(x) { 999 }; ["ab".len, len("ab")]   # [999,999]
count = 0; [1, 2, 3].count { it > 1 }      # 2 — `count` holds no function, so the row answers
```

A record's own field still comes first on its shape (`m.total` reads the field), and a
parameter is a binding like any other: `fn pick(xs, filter) { xs.filter(filter) }` calls
the parameter. Name it `keep` and `xs.filter(keep)` reaches the row.

An unknown method is a compile-time error with a suggestion: `"x".nope` reports
`name: undefined method 'nope'; did you mean 'none'?`.

## Scope

Every closure is a scope — so every `{ … }` that is a closure or a body is one, and a
dict literal (`{a: 1}`, `{}`) is not: it is a value, and its entries are evaluated in the
scope around it. `=` writes the nearest existing binding and creates one *here* when
there is none; `:=` always creates here.

```
n = 0; { n = 5 }.call(); n                 # 5
n = 0; { n := 5 }.call(); n                # 0
total = 0; for i in 1..3 { total += i }; total   # 6
if true { y = 5 }; y
# -e:1:20: name: undefined variable 'y' (did you mean 'debug'?)
```

A function body sees the bindings that exist where the `fn` is written, not the ones added
later: `fn f() { x }; x = 10; f()` fails to compile with `undefined variable 'x'`, while
`x = 10; fn f() { x }; f()` is `10`.

Because `=` reaches outward, a named function that means a local but reuses a file's name
rewrites the file's variable. `mzs --check` warns when a named function's `=` writes a
binding outside it that its body has not read first (`assign-outward`): use `:=` for the
local. A `fn` or `record` declared inside the function writes outward the same way, and is
reported the same way, except that replacing a function or record is `assign-to-declaration`. A counter (`n = n + 1`, `n += 1`) reads first and is not reported,
and neither is a closure setting a variable of the function it is in. "First" is source order: a read in a
branch that did not run still counts.

## `const`

`=` reaching an outer binding is what makes `total += i` in a loop work, and it is also how
a function rewrites a file's variable it meant to shadow. `const` names a binding that
nothing may write again:

```
const rate = 0.2
fn total(items) {
  rate := items.len > 10 ? 0.1 : 0.2     # a new local: allowed
  items.sum * (1 + rate)
}
total([10, 20])                          # 36.0
rate = 0.1
# -e:7:1: syntax: cannot assign to const 'rate' (declared at 1:7); use ':=' for a new local
```

* `const x = e` creates `x` in the current scope, as `:=` does.
* Every `=`, compound operator, destructuring, `fn`, `record` or `include` that would
  write the binding is refused at compile time, before or after the `const` line. A
  function body counts even when it is written first, because it runs later:
  `fn set() { rate = 2 }; const rate = 1` is refused at `rate = 2`. The one write the
  compiler lets through is from a body that a `:=` in between would shield, called
  before that `:=` has run; it is refused when it runs. A destructuring refused that
  way writes none of its targets, unless an index or field target before the name does
  more than read names and literals and combine them with arithmetic or comparison: a
  call, `in`, `%` (even on numbers), a slice or any other expression, as in
  `xs[f()], r = pair`, `f().x, r = pair` or `xs[i % 2], r = pair`. Targets are written
  left to right, so that one is written first.
* `:=` in an inner scope, or a parameter of the same name, makes a new binding, so it is
  allowed. A `:=` of the same name in the const's own scope is refused.
* A const must be the first binding of its name in its scope: `x = 1; const x = 2` is a
  compile error.
* `const` is about the binding, not the value: `const xs = []; xs.push(1)` is fine.
* It binds names only. `const a, b = pair` and `const {host, port} = config` make every
  name constant; `const $x = 1` and `const d["k"] = 1` are syntax errors.

A name a named `fn` or a `record` declared is constant too: `f = 2`, `include f` or
`f := 2` in the same scope is a compile error (from 0.8.0; 0.7.0 warned). A second `fn f`
is not an assignment: it replaces the first, with the `assign-to-declaration` warning, so
writing a function again at the REPL prompt still works.

`const` is not a keyword. It is read positionally, at the start of a statement, and only
in a declaration's shape: a name then `=` or `,`, or a `{…}` pattern then `=`. A name
then `:=`, and a `$name` then `=`, are read too, only to report them. Anything else is
a variable called `const`: `const { 1 }` calls it with a block, and `const [i] = [7]`
writes an index of it. For the same reason a const takes no array pattern, even
nested: bind positions with the comma form, `const head, *tail = xs`.

## Recursion and `MaxDepth`

Recursion is bounded by `Options.MaxDepth`, 200 by default.

```
fn rec(n) { n == 0 ? 0 : 1 + rec(n - 1) }; rec(198)        # 198
try (fn r() { r() }; r()) else "caught"
# -e:1:15: limit: max call depth exceeded (200)          exit code 3
```

The depth limit is a limit, not a script error: `try` never catches it.

## See also

- [Errors](./errors.md) — what `try` catches and what a limit is
- [Destructuring](./destructuring.md) — taking apart what a function returns
- [Values](./values.md) — `function` as one of the nine kinds
- [Standard library](../stdlib/README.md) — the flat namespace UFCS dispatches into
