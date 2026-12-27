package mzs

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// RFC 0004 parts 2 and 3. A write to a name a named `fn` or a `record` bound is a compile
// error ("line:error"), except a `fn` or `record` declaration that replaces it, which is
// assign-to-declaration; assign-outward fires on a plain `=` in a named function's body
// that writes a binding outside it the body has not read first.

func TestAssignWarnings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, src string
		want      []string // "line:code"; warnings in source order, errors as the compiler reports them
	}{
		{"= to a fn", "fn f() { 1 }\nf = 2\nf", []string{"2:error"}},
		{"= to a record", "record P(x)\nP = 3\nP", []string{"2:error"}},
		{"a compound operator", "fn f() { 1 }\nf += 1\nf", []string{"2:error"}},
		{"a destructuring", "fn f() { 1 }\nf, g = [1, 2]\n[f, g]", []string{"2:error"}},
		{"a second fn of the name", "fn g() { 1 }\nfn g() { 2 }\ng()", []string{"2:assign-to-declaration"}},
		{"a := of the name in its scope", "fn h() { 1 }\nh := 5\nh", []string{"2:error"}},
		{"a body that runs later", "fn f() { 1 }\nfn later() { f = 9 }\nlater()", []string{"2:error"}},
		{"a write before a hoisted fn", "f = 1\nfn f() { 2 }\nf()", []string{"1:error"}},
		{"a nested fn's own name", "fn outer() {\n  fn inner() { 1 }\n  inner = 2\n  inner\n}\nouter()", []string{"3:error"}},
		{"a body that runs before a same-scope :=", "fn h() { 1 }\nfn w() { h = 2 }\nw()\nh := 5\nh", []string{"4:error", "2:error"}},
		{"a nested fn reusing a binding", "fn outer() {\n  f := 0\n  fn f() { 1 }\n  f = 2\n  f\n}\nouter()", []string{"4:error"}},
		{"a same-scope include of a fn's name", "fn json() { 1 }\ninclude json\njson", []string{"2:error"}},
		{"a closure's fn records no site for its function's binding", "fn outer() {\n  x := 0\n  cb = { fn x() { 1 } }\n  cb()\n  x = 2\n  x\n}\nouter()", nil},
		{"a closure's fn with a binding written between", "fn outer(flag) {\n  x := 0\n  if flag {\n    cb = { fn x() { 1 } }\n    x := 2\n    cb()\n    x\n  }\n  x = 3\n  x\n}\nouter(true)", nil},
		{"a closure's fn, then a write to the outer binding", "fn outer() {\n  x := 0\n  {\n    cb = { fn x() { 1 } }\n    x := 2\n    cb()\n  }\n  x = 6\n  x\n}\nouter()", nil},
		{"a callee is read before its arguments", "cb = { (x) -> x }\nfn f() {\n  cb((cb = { (x) -> x }))\n}\nf()", nil},
		{"a callee expression is read before its arguments", "d = {f: { (x) -> x }}\nfn g() {\n  d[\"f\"]((d = {f: { (x) -> x }}))\n}\ng()", nil},
		{"a called callee is read before its arguments", "fn mk() { { (x) -> x } }\nm = mk\nfn g() {\n  m()((m = mk))\n}\ng()", nil},
		{"a method call's receiver is read before the arguments of what it returns", "d = {f: 1}\nfn g() {\n  d.keys()((d = 1))\n}\ng()", nil},
		{"a destructuring declaration over a fn", "fn f() { 1 }\n[f, b] := [1, 2]\nprint(f)", []string{"2:error"}},
		{"a method name counts as a read whatever the receiver", "record R(pick)\npick = { (x) -> x }\nfn g(r) {\n  r.pick((pick = 2))\n}", nil},
		{"a callee's index is read before its arguments", "d = {a: { (x) -> x }}\nk = \"a\"\nfn g() {\n  d[k]((k = \"a\"))\n}\ng()", nil},
		{"a callee's argument is read before the call's arguments", "fn mk(n) { { (x) -> x + n } }\nk = 1\nfn g() {\n  mk(k)((k = 2))\n}\ng()", nil},
		{"a method callee's argument is read before the call's arguments", "d = {a: { (x) -> x }}\nk = \"a\"\nfn g() {\n  d.get(k)((k = \"a\"))\n}\ng()", nil},
		{"a callee's named argument is read before the call's arguments", "fn mk(n) { { (x) -> x + n } }\nk = 1\nfn g() {\n  mk(n = k)((k = 2))\n}\ng()", nil},
		{"a callee's index expression is read before the arguments", "d = [{ (x) -> x }, { (x) -> x }]\nk = 0\nfn g() {\n  d[-k + 1]((k = 0))\n}\ng()", nil},
		{"a callee's logical index is read before the arguments", "d = [{ (x) -> x }]\nk = nil\nfn g() {\n  d[k ?? 0]((k = 0))\n}\ng()", nil},
		{"a method name inside a computed callee is read before the arguments", "pick = { (xs) -> { (x) -> x } }\nfn g() {\n  [1].pick()((pick = 2))\n}\ng()", nil},
		{"a dict receiver's names are read before the arguments", "k = 1\nfn g() {\n  {a: k, b: true}.keys()((k = 2))\n}\ng()", nil},
		{"a read after a write inside the callee does not count", "k = 0\nfn mk(a, b) { { (x) -> x } }\nfn g() {\n  mk((k = 1), k)(0)\n}\ng()", []string{"4:assign-outward"}},
		{"a read before a write inside the callee counts", "k = 0\nfn mk(a, b) { { (x) -> x } }\nfn g() {\n  mk(k, \"s\")((k = 1))\n}\ng()", nil},
		{"a dict receiver's names after a call do not count", "fn h() { 1 }\nk = 1\nfn g() {\n  {a: h(), b: k}.keys()((k = 2))\n}\ng()", []string{"4:assign-outward"}},
		{"names after a call in a callee's index do not count", "fn h() { 0 }\nd = [[{ (x) -> x }]]\nk = 0\nfn g() {\n  d[h()][k]((k = 0))\n}\ng()", []string{"5:assign-outward"}},
		{"names after a call in a method callee's arguments do not count", "fn h() { 0 }\nd = {}\nk = 0\nfn g() {\n  d.get(h(), k)((k = 0))\n}\ng()", []string{"5:assign-outward"}},
		{"names after a call in a callee's named arguments do not count", "fn h() { 0 }\nfn mk(a, b) { { (x) -> x } }\nk = 0\nfn g() {\n  mk(a = h(), b = k)((k = 0))\n}\ng()", []string{"5:assign-outward"}},
		{"a write interpolated into a callee stops its reads", "k = 0\nfn mk(a, b) { { (x) -> x } }\nfn g() {\n  mk(\"${(k = 1)}\", k)(0)\n}\ng()", []string{"4:assign-outward"}},
		{"a name interpolated into a callee's index is read before the arguments", "d = {a: { (x) -> x }}\nk = \"a\"\nfn g() {\n  d[\"${k}\"]((k = \"a\"))\n}\ng()", nil},
		{"a nested index in a callee is read before the arguments", "d = {a: { (x) -> x }}\nm = {b: \"a\"}\nk = \"b\"\nfn g() {\n  d[m[k]]((k = \"b\"))\n}\ng()", nil},
		{"defined of a call in a callee is an ordinary call", "fn h() { 0 }\nd = [{ (x) -> x }]\nk = 0\nfn g() {\n  defined(h())[k]((k = 0))\n}\ng()", []string{"5:assign-outward"}},
		{"a call in a callee's chain stops its reads", "fn mk() { [{ (x) -> x }] }\nk = 0\nfn g() {\n  mk()[k]((k = 0))\n}\ng()", []string{"4:assign-outward"}},
		{"a method call in a callee's chain stops its reads", "d = {a: [{ (x) -> x }]}\nk = 0\nfn g() {\n  d.values()[k]((k = 0))\n}\ng()", []string{"4:assign-outward"}},
		{"a grouped index in a callee is read before the arguments", "d = {a: { (x) -> x }}\nk = \"a\"\nfn g() {\n  d[(k)]((k = \"a\"))\n}\ng()", nil},
		{"a ternary index in a callee is read before the arguments", "d = [{ (x) -> x }, { (x) -> x }]\nk = true\nfn g() {\n  d[k ? 0 : 1]((k = false))\n}\ng()", nil},
		{"a write in a ternary index stops the callee's reads", "d = [{ (x) -> x }, { (x) -> x }]\nk = 0\nc = false\nfn g() {\n  d[c ? (k = 1) : 0]((k = 0))\n}\ng()", []string{"5:assign-outward", "5:assign-outward"}},
		{"a group of statements in a callee stops its reads", "d = [{ (x) -> x }]\nk = 0\nfn g() {\n  d[(j := 0; k)]((k = 0))\n}\ng()", []string{"4:assign-outward"}},
		{"a range in a callee is read before the arguments", "fn mk(r) { { (x) -> x } }\nk = 1\nfn g() {\n  mk(0..k)((k = 2))\n}\ng()", nil},
		{"defined bound later in the unit reads its argument in a callee", "k = 0\nfn f(flag) {\n  if flag { defined(k)(1) }\n  k = 1\n}\ndefined = { (v) -> { (x) -> x } }\nf(true)", nil},
		{"a global variable in a callee's index does not stop its reads", "$off = 0\nd = [{ (x) -> x }]\nk = 0\nfn g() {\n  d[$off + k]((k = 0))\n}\ng()", nil},
		{"a later binding of defined makes defined(k) an ordinary call that stops a callee", "d = [{ (x) -> x }]\nj = 0\nk = 0\nfn g() {\n  defined(j)[k]((k = 0))\n}\ndefined = { (v) -> d }\ng()", []string{"5:assign-outward"}},
		{"a write after an include in a block still reaches the declaration", "fn json() { 1 }\nif true {\n  include json\n  json = 1\n}", []string{"3:error", "4:error"}},
		{"a regex literal does not stop a callee's reads", "d = [{ (x) -> x }, { (x) -> x }]\nk = 1\nfn g() {\n  d[[/x/, k][1]]((k = 1))\n}\ng()", nil},
		{"a defined parameter of another function does not shadow the builtin here", "k = fn(b) { fn(v) { v } }\nfn unrelated(defined) { defined }\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a defined parameter of the enclosing function does", "k = fn(b) { fn(v) { v } }\nj = 0\nfn g(defined) {\n  fn f() { defined(j).k()((k = 0)) }\n  f()\n}\ng(nil)", []string{"4:assign-outward"}},
		{"a defined bound in a block around the call does", "k = fn(b) { fn(v) { v } }\nj = 0\nif true {\n  defined = { (x) -> x }\n  fn f() { defined(j).k()((k = 0)) }\n  f()\n}", []string{"5:assign-outward"}},
		{"a defined bound in a sibling block does not", "k = fn(b) { fn(v) { v } }\nif true { defined = 1 }\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a defined loop variable does not outlive its loop", "k = fn(b) { fn(v) { v } }\nfor defined in [] { 0 }\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a defined rescue variable does not outlive its try", "k = fn(b) { fn(v) { v } }\ntry 1 else (defined) -> 0\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a defined match-arm name does not outlive its match", "k = fn(b) { fn(v) { v } }\nmatch [1] { [defined] -> 0 }\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a defined loop variable is not bound in its iterable", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { for defined in defined(j).k()((k = [])) { 0 } }\nf()", nil},
		{"a defined rescue variable is not bound in the guarded body", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { try defined(j).k()((k = 0)) else (defined) -> 0 }\nf()", nil},
		{"a defined rescue variable shadows in its fallback", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { try raise(\"x\") else (defined) -> defined(j).k()((k = 0)) }\nf()", []string{"3:assign-outward"}},
		{"a defined match-arm name is not bound in the subject", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { match defined(j).k()((k = [])) { [defined] -> 0 } }\nf()", nil},
		{"a defined match-arm name shadows in its guard", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { match [1] { [defined] if defined(j).k()((k = 0)) -> 0 } }\nf()", []string{"3:assign-outward"}},
		{"a defined loop variable shadows inside its loop", "k = fn(b) { fn(v) { v } }\nj = 0\nfor defined in [1] {\n  fn f() { defined(j).k()((k = 0)) }\n  f()\n}", []string{"4:assign-outward"}},
		{"a later defined field is not bound in an earlier immediate default", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(g = defined(j).k()((k = 0)), defined = 1)\n  R().g\n}\nf()", nil},
		{"an earlier defined field shadows in a later default", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(defined = 1, g = defined(j).k()((k = 0)))\n  R().g\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined field shadows in an earlier default's fn", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(g = fn() { defined(j).k()((k = 0)) }, defined = fn(v) { true })\n  R().g()\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter shadows in an earlier default's named fn", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(g = fn inner() { defined(j).k()((k = 0)) }, defined = fn(v) { true }) { g() }\nf()", []string{"3:assign-outward"}},
		{"a later defined field does not reach a record an earlier default declares and calls once at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(a = (record S(x = defined(j).k()((k = 0))))(), defined = fn(v) { true })\n  R().a\n}\nf()", nil},
		{"a later defined field reaches a record an earlier default declares, which its name can call later", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(a = (record S(x = defined(j).k()((k = 0))))(), defined = fn(v) { true }, c = S)\n  R().c()\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter does not reach a closure an earlier default calls at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter does not reach a brace closure an earlier default calls at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = { defined(j).k()((k = 0)) }(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter does not reach a group's closure an earlier default calls at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (h := 1; fn() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter does not reach the defaults of a closure called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn(x = defined(j).k()((k = 0))) { x })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter reaches a closure passed to one called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn(h) { h })(fn() { defined(j).k()((k = 0)) }), defined = fn(v) { true }) {\n  a()\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter reaches a closure passed by name to one called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn(h) { h })(h = fn() { defined(j).k()((k = 0)) }), defined = fn(v) { true }) {\n  a()\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter reaches the body of an async fn called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(t = (async fn() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  t.await\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter does not reach the defaults of an async fn called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(t = (async fn(x = defined(j).k()((k = 0))) { x })(), defined = fn(v) { true }) {\n  t.await\n}\nf()", nil},
		{"a later defined parameter does not reach an async fn awaited at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter reaches an async fn awaited with ?.", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (async fn() { defined(j).k()((k = 0)) })()?.await, defined = fn(v) { true }) {\n  a\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter does not reach an async fn awaited while another record's field is named await", "k = fn(b) { fn(v) { v } }\nj = 0\nrecord R(await = 1)\nfn f(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined field reaches an async fn awaited while its own record has a field named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(await = fn(t) { t }, a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true })\n  R().a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited in a function nested after a field named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(await = fn(t) { t }, g = fn(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) { a })\n  R().g()\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited after a field named await of a record built on the spot", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (record R(await = fn(t) { t }, x = (async fn() { defined(j).k()((k = 0)) })().await))(), defined = fn(v) { true }) { a }\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter does not reach an async fn awaited before a field named await of a record built on the spot", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (record R(x = (async fn() { defined(j).k()((k = 0)) })().await, await = fn(t) { t }))(), defined = fn(v) { true }) { a }\nf()", nil},
		{"a later defined parameter reaches an async fn awaited in a function built before a field named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(g = fn(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) { a }, await = fn(t) { t })\n  r := R()\n  r[\"g\"]()\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited in a function an await field's own default builds", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(await = fn(t, a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) { t })\n  R()\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter does not reach an async fn awaited in a function called at once before a field named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(g = (fn(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) { a })(), await = fn(t) { t })\n  R()\n}\nf()", nil},
		{"a later defined field does not reach an async fn awaited in a default before a field named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(a = (async fn() { defined(j).k()((k = 0)) })().await, await = fn(t) { t }, defined = fn(v) { true })\n  R().a\n}\nf()", nil},
		{"a later defined parameter does not reach a named fn called once while an unrelated name is only written", "k = fn(b) { fn(v) { v } }\nj = 0\nfn other() { g := 1 }\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter does not reach a named fn called once while a pattern only writes its name", "k = fn(b) { fn(v) { v } }\nj = 0\nfn other() { g, h := [1, 2] }\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter reaches a named fn called once and read by a compound write", "k = fn(b) { fn(v) { v } }\nj = 0\nfn other() { g := 1\n  g += 1 }\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"5:assign-outward"}},
		{"a later defined parameter reaches a named fn called once whose name is exported", "k = fn(b) { fn(v) { v } }\nj = 0\ng = 1\nexport g\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"5:assign-outward", "5:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited while a pattern binds await", "k = fn(b) { fn(v) { v } }\nj = 0\nmatch [1] { [await] -> 0 }\nfn f(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) {\n  a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter does not reach an async fn awaited at once by UFCS", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter reaches an async fn awaited by UFCS while a fn is named await", "k = fn(b) { fn(v) { v } }\nj = 0\nfn await(t) { t }\nfn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited by UFCS while a record is named await", "k = fn(b) { fn(v) { v } }\nj = 0\nrecord await(t)\nfn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited by UFCS while an enum variant is named await", "k = fn(b) { fn(v) { v } }\nj = 0\nenum E { await(t) }\nfn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited by UFCS while a local is named await", "k = fn(b) { fn(v) { v } }\nj = 0\nawait := fn(t) { t }\nfn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) {\n  a\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter reaches an async fn awaited through an await parameter", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(await = fn(t) { t }, a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) {\n  a\n}\nf()", []string{"3:assign-outward"}},
		{"a defined bound in a match guard stays in its arm", "k = fn(b) { fn(v) { v } }\nmatch [1] { [a] if (defined := 1) > 0 -> 0 }\nfn f() { defined(missing).k()((k = 0)) }", nil},
		{"a defined bound in a match guard shadows in its arm", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  match [1] { [a] if (defined := fn(v) { true }) != nil -> defined(j).k()((k = 0)) }\n}", []string{"4:assign-outward"}},
		{"a value arm's guard binds defined in the enclosing scope", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() { defined(j).k()((k = 0)) }\nmatch true {\n  true if (defined := fn(v) { true }) != nil -> 0\n}\nf()", []string{"3:assign-outward"}},
		{"a defined bound in a record arm's guard stays in its arm", "k = fn(b) { fn(v) { v } }\nrecord R(a)\nmatch R(1) { R {a} if (defined := 1) > 0 -> 0 }\nfn f() { defined(missing).k()((k = 0)) }\nf()", nil},
		{"a later defined parameter does not reach a named fn called once at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  a\n}\nf()", nil},
		{"a later defined parameter reaches a named fn called at once and again by name", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  g()\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter reaches a named fn called at once and again by UFCS", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (fn g(x = 0) { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) {\n  1.g\n}\nf()", []string{"3:assign-outward"}},
		{"a defined bound in a guard of an arm whose name a parameter shadows reaches the enclosing scope", "k = fn(b) { fn(v) { v } }\nj = 0\nrecord R(a)\nfn h(R) {\n  g := fn() { defined(j).k()((k = 0)) }\n  match 1 { R {it} if (defined := fn(v) { true }) != nil -> 0 }\n  g()\n}\nh(fn(c) { 1 })", []string{"5:assign-outward"}},
		{"a later defined parameter reaches a closure returned by one called at once", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(g = (fn() { fn() { defined(j).k()((k = 0)) } })(), defined = fn(v) { true }) {\n  g()\n}\nf()", []string{"3:assign-outward"}},
		{"a defined bound in the body shadows in a function a default built", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(g = fn() { defined(j).k()((k = 0)) }) {\n  fn defined(v) { true }\n  g()\n}\nf()", []string{"3:assign-outward"}},
		{"a defined bound in the body does not reach an immediate default", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = defined(j).k()((k = 0))) {\n  fn defined(v) { true }\n  a\n}\nf()", nil},
		{"a defined bound in a default lives in that function", "k = fn(b) { fn(v) { v } }\nfn f(a = (defined = 1)) {\n  a\n}\nfn g() {\n  defined(missing).k()((k = 0))\n}\ng()\nf()", nil},
		{"a defined bound in a default shadows in that function's body", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (defined := fn(v) { true })) {\n  defined(j).k()((k = 0))\n}\nf()", []string{"4:assign-outward"}},
		{"a function named defined still binds outside itself", "k = fn(b) { fn(v) { v } }\nj = 0\nfn defined(v) { true }\nfn g() {\n  defined(j).k()((k = 0))\n}\ng()", []string{"5:assign-outward"}},
		{"a repeated defined parameter still shadows in the body", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(defined = fn(v) { true }, defined = fn(v) { true }) {\n  defined(j).k()((k = 0))\n}\nf()", []string{"4:assign-outward"}},
		{"a later defined parameter shadows in a record an earlier default builds", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(C = (record R(x = defined(j).k()((k = 0))); R),\n     defined = fn(v) { true }) {\n  C().x\n}\nf()", []string{"3:assign-outward"}},
		{"a later defined parameter is not bound in an earlier default", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(g = defined(j).k()((k = 0)), defined = 1) { g }\nf()", nil},
		{"a defined parameter shadows in the body", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(defined = 1) { defined(j).k()((k = 0)) }\nf()", []string{"3:assign-outward"}},
		{"a value pattern binds nothing", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  match true {\n    defined(j) if defined(j).k()((k = 0)) -> 0\n  }\n}\nf()", nil},
		{"a dict pattern's value binds", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  d := {a: 1}\n  match d {\n    {a: defined} if defined(j).k()((k = 0)) -> 0\n  }\n}\nf()", []string{"6:assign-outward"}},
		{"a later defined field shadows in an earlier field's default", "k = fn(b) { fn(v) { v } }\nj = 0\nfn f() {\n  record R(g = { defined(j).k()((k = 0)) }, defined = 1)\n  R().g()\n}\nf()", []string{"4:assign-outward"}},
		{"nested blocks give a site its innermost block", "k = fn(b) { fn(v) { v } }\nif true {\n  if true { defined = 1 }\n  fn f() { defined(missing).k()((k = 0)) }\n  f()\n}", nil},
		{"defined(k) in a callee does not read k", "k = 0\nfn f(flag) {\n  if flag { defined(k)(1) }\n  k = 1\n}\nf(false)", []string{"4:assign-outward"}},
		{"a program's own defined does read its argument", "fn defined(v) { { (x) -> x } }\nk = 0\nfn f(flag) {\n  if flag { defined(k)(1) }\n  k = 1\n}\nf(false)", nil},
		{"a literal callee is not a read of what its argument writes", "d = 1\nfn g() {\n  { (x) -> x }((d = 2))\n}\ng()", []string{"3:assign-outward"}},
		{"a block's fn, then a binding later in the function", "fn f(flag) {\n  if flag {\n    fn x() { 1 }\n    x = 2\n  }\n  x := 0\n  x\n}\nf(true)", []string{"4:error"}},
		{"a block's record, then a binding later in the function", "fn f(flag) {\n  if flag {\n    record P(a)\n    P = 2\n  }\n  P := 0\n  P\n}\nf(true)", []string{"4:error"}},
		{"a method name is read before its arguments", "each = { (xs, f) -> xs }\nfn g() {\n  [1].each((each = { (xs, f) -> xs }))\n}\ng()", nil},
		{"a UFCS name is read before its arguments", "pick = { (xs, f) -> xs }\nfn g() {\n  [1].pick((pick = { (xs, f) -> xs }))\n}\ng()", nil},
		{"a method name bound further down is read before its arguments", "fn g() {\n  [1].each((each = { (xs, f) -> xs }))\n}\neach = { (xs, f) -> xs }\ng()", nil},
		{"a callee bound further down is read first", "fn g() {\n  each(1)\n  each = 2\n}\neach = { (x) -> x }\ng()", nil},
		{"a fn whose binding is declared further out, then a write", "fn f() {\n  fn x() { 1 }\n  x = 2\n}\nx = 0\nf()", []string{"2:assign-outward"}},
		{"a record whose binding is declared further out, then a write", "fn f() {\n  record P(a)\n  P = 2\n}\nP = 0\nf()", []string{"2:assign-outward"}},
		{"a fn that stays local, then a write", "fn f() {\n  fn x() { 1 }\n  x = 2\n}\nf()", []string{"3:error"}},
		{"a fn that stays local, then a closure's write", "fn f() {\n  fn x() { 1 }\n  cb = { x = 3 }\n  cb()\n}\nf()", []string{"3:error"}},
		{"a fn bound later in an enclosing function, then a write", "fn g() {\n  fn f() {\n    fn x() { 1 }\n    x = 2\n  }\n  x := 0\n  f()\n}\ng()", []string{"3:assign-outward"}},
		{"a nested fn landing on an enclosing function's fn, then a write", "fn g() {\n  fn f() {\n    fn x() { 1 }\n    x = 2\n  }\n  fn x() { 3 }\n  f()\n}\ng()", []string{"4:error"}},
		{"a closure's fn, then a direct one", "fn outer(flag) {\n  x := 0\n  if flag {\n    cb = { fn x() { 1 } }\n    fn x() { 2 }\n    x := 2\n    cb()\n  }\n  x = 3\n}\nouter(true)", []string{"9:error"}},
		{"a write before a later local, after a closure's fn", "fn outer() {\n  x := 0\n  {\n    cb = { fn x() { 1 } }\n    x = 5\n    x := 2\n    cb()\n    x\n  }\n  x\n}\nouter()", nil},
		{"a file-level closure's fn records no site", "x := 0\ncb = { fn x() { 1 } }\ncb()\nx = 2\nx", nil},
		{"a nested record reusing a binding", "fn outer() {\n  R := 0\n  record R(a)\n  R = 2\n  R\n}\nouter()", []string{"4:error"}},
		{"through an include mark, the declaration error only", "fn json() { 1 }\nfn outer() {\n  include json\n  fn inner() { json = 1 }\n  inner()\n}\nouter()", []string{"3:error", "4:error"}},
		{"a nested fn writing a file binding", "x = 0\nfn f() {\n  fn x() { 1 }\n  x = 1\n}\nf()", []string{"3:assign-outward", "4:assign-outward"}},
		{"a nested fn before its function's own :=", "x = 0\nfn f() {\n  fn x() { 1 }\n  x := 2\n  x\n}\nfn g() { x = 3 }\nf()\ng()", []string{"7:assign-outward"}},
		{"a later local the nested fn ran before", "x = 0\nfn f(flag) {\n  if flag { fn x() { 1 } }\n  x := 2\n  cb = { x = 3 }\n  cb()\n  x\n}\nf(true)", nil},
		{"a nested fn writing its caller's binding", "fn outer() {\n  x := 0\n  fn inner() { fn x() { 1 } }\n  inner()\n  x = 1\n}\nouter()", []string{"3:assign-outward"}},
		{"a nested fn writing its caller's binding, then :=", "fn outer() {\n  x := 0\n  fn inner() { fn x() { 1 } }\n  inner()\n  x := 1\n  x\n}\nouter()", []string{"3:assign-outward"}},
		{"sibling order does not change the codes", "fn outer() {\n  x := 0\n  fn a() { x = 1 }\n  fn b() { fn x() { 2 } }\n  a()\n  b()\n}\nouter()", []string{"3:assign-outward", "4:assign-outward"}},
		{"sibling order does not change the codes, swapped", "fn outer() {\n  x := 0\n  fn b() { fn x() { 2 } }\n  fn a() { x = 1 }\n  a()\n  b()\n}\nouter()", []string{"3:assign-outward", "4:assign-outward"}},
		{"a compound target is read before its value", "n = 1\nfn f() { n += (n = 2) }\nf()", nil},
		{"a ??= target is read before its value", "n = nil\nfn f() { n ??= (n = 2) }\nf()", nil},
		{"a ??= target bound below is read before its value", "fn f() { n ??= (n = 2) }\nn = nil\nf()", nil},
		{"a ||= target bound below is read before its value", "fn f() { n ||= (n = 2) }\nn = false\nf()", nil},
		{"a nested fn writing a binding a later fn declares", "fn outer() {\n  x := 0\n  fn inner() { fn x() { 1 } }\n  inner()\n  x = 1\n  fn x() { 2 }\n}\nouter()", []string{"3:assign-to-declaration"}},
		{"a nested fn of a name bound later", "fn f() { fn x() { 1 } }\nx = 0\nfn g() { x = 2 }\nf()\ng()", []string{"1:assign-outward", "3:assign-outward"}},
		{"a nested record of a name bound later", "fn f() { record x(a) }\nx = 0\nfn g() { x = 2 }\nf()\ng()", []string{"1:assign-outward", "3:assign-outward"}},
		{"a := in an inner scope shadows", "fn f() { 1 }\nfn g() {\n  f := 2\n  f\n}\ng()", nil},
		{"a parameter shadows", "fn f() { 1 }\nfn g(f) {\n  f = 2\n  f\n}\ng(1)", nil},
		{"calling a fn is not a write", "fn f() { 1 }\nf()", nil},

		{"= outward without a read", "rate = 1\nfn set() { rate = 2 }\nset()", []string{"2:assign-outward"}},
		{"= outward to a name bound below the fn", "fn set() { rate = 2 }\nrate = 1\nset()", []string{"1:assign-outward"}},
		{"a destructuring outward to names bound below", "fn set() { a, b = [1, 2] }\na = 0\nb = 0\nset()", []string{"1:assign-outward", "1:assign-outward"}},
		{"no binding outside makes a local", "fn set() {\n  rate = 2\n  rate\n}\nset()", nil},
		{"a closure before the fn's own :=", "x = 0\nfn f() {\n  cb = { x = 1 }\n  x := 2\n  cb()\n  x\n}\nf()", nil},
		{"a read in an untaken branch counts", "x = 0\nfn f(flag) {\n  if flag { x }\n  x = 1\n}\nf(false)", nil},
		{"a read through an include mark counts", "json = 0\nfn f() {\n  include json\n  json\n  json = 1\n}\nf()", nil},
		{"a counter reads first", "count = 0\nfn inc() { count = count + 1 }\ninc()", nil},
		{"+= reads", "count = 0\nfn bump() { count += 1 }\nbump()", nil},
		{"an earlier read in the body", "seen = 0\nfn f() {\n  if seen > 0 { return 1 }\n  seen = 1\n}\nf()", nil},
		{"a destructuring outward", "a = 0\nb = 0\nfn f() { a, b = [1, 2] }\nf()", []string{"3:assign-outward", "3:assign-outward"}},
		{"a closure setting its function's flag", "fn scan(xs) {\n  flag = false\n  xs.each { (x) -> flag = x }\n  flag\n}\nscan([true])", nil},
		{"a closure at file scope", "hit = false\n[1].each { (x) -> hit = x > 0 }\nhit", nil},
		{"a named fn inside a named fn", "fn outer() {\n  n = 0\n  fn inner() { n = 1 }\n  inner()\n  n\n}\nouter()", []string{"3:assign-outward"}},
		{"an inner named fn's read is not the outer's", "x = 0\nfn outer() {\n  fn inner() { x }\n  x = 1\n  inner\n}\nouter()", []string{"4:assign-outward"}},
		{"a closure inside a named fn writing a file name", "total = 0\nfn f(xs) {\n  xs.each { (x) -> total = x }\n}\nf([1])", []string{"3:assign-outward"}},
		{"a local of the function itself", "fn f() {\n  x = 1\n  x = 2\n  x\n}\nf()", nil},
		{"a for header is a loop variable", "i = 0\nfn f(xs) {\n  for i in xs { 0 }\n}\nf([1])", nil},
		{"||= reads", "cache = nil\nfn f() { cache ||= 1 }\nf()", nil},
		{"a write to a fn is the declaration error only", "fn f() { 1 }\nfn g() { f = 2 }\ng()", []string{"2:error"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := declCodes(t, tc.src)
			if !slices.Equal(got, tc.want) {
				t.Errorf("codes = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestAssignWarningMessages(t *testing.T) {
	t.Parallel()
	prog, err := New(DefaultOptions()).Compile("w.mzs", "fn f() { 1 }\nfn f() { 2 }\nrecord P(a)\nrecord P(b)\nrate = 1\nfn set() { rate = 2 }\nfn reset() { record rate(a) }\n[f, P, set, reset]")
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, w := range prog.Warnings() {
		msgs = append(msgs, w.Msg)
	}
	want := []string{
		"'f' is a function declared at 1:4; this function replaces it",
		"'P' is a record declared at 3:8; this record replaces it",
		"'=' assigns to 'rate' declared outside this function; use ':=' for a local",
		"this record replaces 'rate' declared outside this function; rename it for a local",
	}
	if !slices.Equal(msgs, want) {
		t.Errorf("messages = %q, want %q", msgs, want)
	}
}

// TestDeclaredNamesAreConstant pins RFC 0004 part 3: a write to a name a named `fn` or a
// `record` bound is a compile error, worded like a write to a `const`, wherever the
// compile pass resolves it. Each program here compiled, with a warning, in 0.7.
func TestDeclaredNamesAreConstant(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{"fn f() { 1 }\nf = 2", "w.mzs:2:1: syntax: cannot assign to function 'f' (declared at 1:4); a declared name is constant, so use ':=' in an inner scope or another name"},
		{"record P(x)\nP = 3", "w.mzs:2:1: syntax: cannot assign to record 'P' (declared at 1:8); a declared name is constant, so use ':=' in an inner scope or another name"},
		{"fn h() { 1 }\nh := 5", "w.mzs:2:1: syntax: cannot assign to function 'h'"},
		{"fn json() { 1 }\ninclude json", "w.mzs:2:9: syntax: cannot assign to function 'json'"},
		{"record M(a); M := { (_) -> 1 }", "w.mzs:1:14: syntax: cannot assign to record 'M'"},
		{"record M(a); x = M(1); M = 5", "w.mzs:1:24: syntax: cannot assign to record 'M'"},
		{"fn f() { 1 }\nfn g() { f = 2 }\ng()", "w.mzs:2:10: syntax: cannot assign to function 'f'"},
	}
	for _, tc := range cases {
		_, err := New(DefaultOptions()).Compile("w.mzs", tc.src)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("compile %q: err = %v, want %q", tc.src, err, tc.want)
		}
	}
}

// TestAssignWarningsArePromoted pins the end of the staged change of RFC 0004: from
// 0.8.0, StrictWarnings promotes assign-to-declaration and assign-outward like any
// other code.
func TestAssignWarningsArePromoted(t *testing.T) {
	t.Parallel()
	o := DefaultOptions()
	o.StrictWarnings = true
	// A binding named defined that cannot reach the call does not shadow the builtin, so
	// the callee's .k() is read before the argument writes k: no assign-outward to promote.
	const pre = "k = fn(b) { fn(v) { v } }\nj = 0\n"
	for name, src := range map[string]string{
		"an unrelated parameter":                                "fn unrelated(defined) { defined }\nfn f() { defined(j).k()((k = 0)) }",
		"a loop variable outside its loop":                      "for defined in [] { 0 }\nfn f() { defined(j).k()((k = 0)) }",
		"a loop's iterable":                                     "fn f() { for defined in defined(j).k()((k = [])) { 0 } }",
		"a rescue variable outside its try":                     "try 1 else (defined) -> 0\nfn f() { defined(j).k()((k = 0)) }",
		"a try's guarded body":                                  "fn f() { try defined(j).k()((k = 0)) else (defined) -> 0 }",
		"a match-arm name outside its match":                    "match [1] { [defined] -> 0 }\nfn f() { defined(j).k()((k = 0)) }",
		"a match subject":                                       "fn f() { match defined(j).k()((k = [])) { [defined] -> 0 } }",
		"a value pattern":                                       "fn f() { match true { defined(j) if defined(j).k()((k = 0)) -> 0 } }",
		"a later field's immediate default":                     "fn f() { record R(g = defined(j).k()((k = 0)), defined = 1)\n R().g }",
		"a later parameter's default":                           "fn f(g = defined(j).k()((k = 0)), defined = 1) { g }",
		"a match guard's binding outside its arm":               "match [1] { [a] if (defined := 1) > 0 -> 0 }\nfn f() { defined(j).k()((k = 0)) }",
		"a closure an earlier default calls at once":            "fn f(a = (fn() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) { a }",
		"an async fn an earlier default awaits at once":         "fn f(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) { a }",
		"a record arm's guard binding outside its arm":          "record R(a)\nmatch R(1) { R {a} if (defined := 1) > 0 -> 0 }\nfn f() { defined(j).k()((k = 0)) }",
		"a record an earlier field calls once at once":          "fn f() { record R(a = (record S(x = defined(j).k()((k = 0))))(), defined = fn(v) { true })\n R().a }",
		"a named fn an earlier default calls once at once":      "fn f(a = (fn g() { defined(j).k()((k = 0)) })(), defined = fn(v) { true }) { a }",
		"an async fn an earlier default awaits at once by UFCS": "fn f(a = await((async fn() { defined(j).k()((k = 0)) })()), defined = fn(v) { true }) { a }",
	} {
		if _, err := New(o).Compile("w.mzs", pre+src+"\nf()"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, tc := range []struct{ src, want string }{
		{"fn f() { 1 }\nfn f() { 2 }\nf()", "w.mzs:2:4: syntax: 'f' is a function declared at 1:4; this function replaces it"},
		{"rate = 1\nfn set() { rate = 2 }\nset()", "w.mzs:2:12: syntax: '=' assigns to 'rate' declared outside this function; use ':=' for a local"},
	} {
		_, err := New(o).Compile("w.mzs", tc.src)
		if err == nil || err.Error() != tc.want {
			t.Errorf("compile %q: err = %v, want %q", tc.src, err, tc.want)
		}
	}
}

// declCodes is codesOf for the RFC 0004 rows: the assign-to-declaration and
// assign-outward warnings as "line:code", or, when the compile fails, each error as
// "line:error" — a write to a declared name is refused from 0.8.0 (part 3).
func declCodes(t *testing.T, src string) []string {
	t.Helper()
	prog, err := New(DefaultOptions()).Compile("w.mzs", src)
	if err != nil {
		errs := []error{err}
		if j, ok := err.(interface{ Unwrap() []error }); ok {
			errs = j.Unwrap()
		}
		var out []string
		for _, e := range errs {
			var me *Error
			if !errors.As(e, &me) || !strings.Contains(me.Msg, "a declared name is constant") {
				t.Fatalf("compile %q: %v", src, err)
			}
			out = append(out, strconv.Itoa(me.Line)+":error")
		}
		return out
	}
	var out []string
	for _, w := range prog.Warnings() {
		if w.Code == "assign-to-declaration" || w.Code == "assign-outward" {
			out = append(out, strconv.Itoa(w.Line)+":"+w.Code)
		}
	}
	return out
}

// A host function named await answers `.await` before the task method does (§8.7), so
// an async body awaited on the spot still counts as running later.
func TestAwaitTakenOverByHost(t *testing.T) {
	t.Parallel()
	const src = "k = fn(b) { fn(v) { v } }\nj = 0\nfn f(a = (async fn() { defined(j).k()((k = 0)) })().await, defined = fn(v) { true }) {\n  a\n}\nf()"
	in := New(DefaultOptions())
	in.Register("await", 1, func(c *Ctx, args []Value) (Value, error) { return args[0], nil })
	prog, err := in.Compile("w.mzs", src)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range prog.Warnings() {
		if w.Code == "assign-outward" {
			got = append(got, w.Code)
		}
	}
	if len(got) != 1 {
		t.Errorf("warnings = %v, want one assign-outward", got)
	}
	o := DefaultOptions()
	o.StrictWarnings = true
	if _, err := New(o).Compile("w.mzs", src); err != nil {
		t.Errorf("strict, no host await: %v", err)
	}
	// One interpreter, the same name and source: a registration that changes what
	// `.await` reaches must not hand back the program compiled before it.
	// Under StrictWarnings the warning is the compile error instead.
	const promoted = "w.mzs:3:40: syntax: '=' assigns to 'k' declared outside this function; use ':=' for a local"
	for _, strict := range []bool{false, true} {
		o := DefaultOptions()
		o.StrictWarnings = strict
		warned := "1"
		if strict {
			warned = promoted
		}
		s := New(o)
		host := func() { s.Register("await", 1, func(c *Ctx, args []Value) (Value, error) { return args[0], nil }) }
		for i, step := range []struct {
			change func()
			want   string // the assign-outward count, or the compile error
		}{
			{func() {}, "0"},
			{host, warned},
			// Unregister removes the task method too, so `.await` no longer resolves.
			{func() { s.Unregister("await") }, "w.mzs:3:53: name: undefined method 'await'"},
			{host, warned},
		} {
			step.change()
			got := ""
			if prog, err := s.Compile("w.mzs", src); err != nil {
				got = err.Error()
			} else {
				n := 0
				for _, w := range prog.Warnings() {
					if w.Code == "assign-outward" {
						n++
					}
				}
				got = strconv.Itoa(n)
			}
			if got != step.want {
				t.Errorf("strict %v, step %d: got %q, want %q", strict, i, got, step.want)
			}
		}
	}
}

// A `module.Name {…}` arm whose module exports the record is a record shape, so a name
// its guard binds stays in the arm, as it does for a record the file declares.
func TestImportedRecordArmGuardStaysInArm(t *testing.T) {
	src := &modSource{files: map[string]string{"lib": "export record R(a)\n"}}
	o := DefaultOptions()
	o.ModuleLoader, o.CompileIncludes, o.StrictWarnings = src.loader(), true, true
	code := "include lib from \"lib\"\nk = fn(b) { fn(v) { v } }\nmatch lib.R(1) { lib.R {a} if (defined := 1) > 0 -> 0 }\nfn f() { defined(missing).k()((k = 0)) }\nf()"
	if _, err := New(o).Compile("w.mzs", code); err != nil {
		t.Fatalf("compile: %v", err)
	}
}

// When the walk finds a guarded `Name {…}` arm to be other than collectRebinds guessed,
// the unit is compiled again from a fresh parse. The language server's recorder starts
// over with it, so a name is not recorded twice.
func TestRecordArmRecompileRecordsOnce(t *testing.T) {
	src := "record R(a)\nfn h(R) {\n  g := fn() { defined(1) }\n  match 1 { R {it} if (defined := fn(v) { true }) != nil -> 0 }\n  g()\n}\nh(fn(c) { 1 })"
	res := resolveFor(t, src)
	if res == nil {
		t.Fatal("no result")
	}
	n := 0
	for _, b := range res.Bindings {
		if b.Name == "g" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("bindings of g = %d, want 1", n)
	}
}

// A re-compile for a guarded record arm reuses what the first pass read of the includes:
// the loader is called once per include in a Compile, as CompileIncludes promises.
func TestRecordArmRecompileLoadsOnce(t *testing.T) {
	calls := 0
	o := DefaultOptions()
	o.CompileIncludes = true
	o.ModuleLoader = func(from, path string) (string, string, error) {
		calls++
		return path, "export record R(a)\n", nil
	}
	src := "include lib from \"lib\"\nrecord R(a)\nfn h(R) {\n  match 1 { R {it} if (defined := fn(v) { true }) != nil -> 0 }\n  lib.R(1)\n}\nh(fn(c) { 1 })"
	if _, err := New(o).Compile("w.mzs", src); err != nil {
		t.Fatalf("compile: %v", err)
	}
	if calls != 1 {
		t.Errorf("loader calls = %d, want 1", calls)
	}
}
