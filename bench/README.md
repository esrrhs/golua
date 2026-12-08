# Benchmarks

[中文](README_CN.md)

Two harnesses live here. `compare.sh` is the one behind the ratios in the root README. `run.sh` times an older, smaller set of scripts and is not that table.

## compare.sh

```bash
go build -o lua ./cmd/lua
sh bench/compare.sh /usr/local/bin/lua ./lua
MIN_MS=500 REPS=9 sh bench/compare.sh /usr/local/bin/lua ./lua
ONLY="fib hash" sh bench/compare.sh /usr/local/bin/lua ./lua
```

The clock is read outside the process. `os.clock` is CPU time in PUC-Lua and wall time since startup in golua, so `suite.lua` only prints a checksum.

Each workload is one function in `suite.lua`. One call is often a few milliseconds, which is mostly process startup, so that call is not the measurement. For each interpreter the call is stacked until one process has run for at least `MIN_MS` (default 1000). The count is chosen per interpreter. The timed process is then repeated `REPS` times (default 9, at most 25). The reported time is the mean wall time of one call. The ratio is golua / PUC-Lua; below 1 is faster. `compare.awk` also prints the coefficient of variation, the absolute and relative difference, and an exact two-sided Mann–Whitney U test on the repetitions. `noise` means `p >= ALPHA` (default 0.05): the gap sits inside the scatter. `short` means that side never reached `MIN_MS`, so startup still dominates. Interpreters run one at a time. `startup` is the process itself and is not stacked. `ONLY` keeps named rows. More than one call folds the checksum, so a run that skipped iterations cannot pass as one that did them.

## The run in the root README

Intel Xeon (8 cores), **PUC-Lua 5.3.4** against a cgo build of this tree (Go 1.27). `MIN_MS=600 REPS=7`; every row had `p < 0.01`. Startup CV on the golua side was about 7%; other rows a few percent. A `CGO_ENABLED=0` binary has its own startup cost and was not part of this run.

| workload | PUC-Lua | golua | ratio | what runs |
| --- | ---: | ---: | ---: | --- |
| startup | 1.09 ms | 2.66 ms | 2.44× | a new process, no script body |
| nop | 22.4 ns | 34.3 ns | 1.53× | `return 0` |
| intloop | 158 ms | 211 ms | 1.34× | integer sum |
| floatloop | 215 ms | 242 ms | 1.12× | float multiply-add |
| bitwise | 229 ms | 264 ms | 1.15× | and, xor, shift |
| fib | 61.1 ms | 99.2 ms | 1.62× | recursive Fibonacci |
| tailcall | 150 ms | 217 ms | 1.45× | countdown tail call |
| call3 | 217 ms | 357 ms | 1.64× | `return a + b + c` |
| upvalue | 365 ms | 624 ms | 1.71× | `n = n + 1` |
| method | 222 ms | 349 ms | 1.57× | `object:add(constant)` |
| pcall | 86.7 ms | 187 ms | 2.16× | `pcall` of an identity |
| global | 163 ms | 262 ms | 1.61× | `_G.g = _G.g + i` |
| array | 173 ms | 253 ms | 1.47× | dense integer keys |
| hash | 174 ms | 249 ms | 1.43× | short-string key lookup |
| metaindex | 137 ms | 191 ms | 1.39× | stable integer field |
| ipairs | 139 ms | 104 ms | 0.75× | base `ipairs`, dense array |
| concat | 83.3 ms | 127 ms | 1.52× | loop-invariant `a .. b` |
| strings | 73.9 ms | 90.2 ms | 1.22× | format, concat, gmatch |
| sort | 69.9 ms | 118 ms | 1.68× | `table.sort`, Lua comparator |
| yield | 139 ms | 159 ms | 1.15× | `yield` of `1..n`, then sum |
| alloc | 127 ms | 177 ms | 1.40× | four-element constructor |

Most rows are interpreter-bound and land between about 1.1× and 1.7×. `ipairs` (0.75×) beats C. `floatloop` (1.12×), `bitwise`/`yield` (1.15×) and `strings` (1.22×) are next: float arithmetic stays on the VM hot path, short-string concat copies into a stack buffer and checks the intern table before allocating, and `string.format` writes through a non-escaping stack-local `luaL_Buffer`. Process startup is dominated by the Go runtime.

## run.sh

```bash
sh bench/run.sh /usr/local/bin/lua ./lua
```

This keeps the fastest of `REPS` wall times (default 3) for `fib.lua`, `arith.lua`, `sort.lua`, `strings.lua`, and `mesh_gc.lua`, plus the per-node figure from `node_size.lua`. It uses BSD `time -l` (`/usr/bin/time`), so it is the macOS form. These scripts are single workloads, not the stacked comparison above. `fib.lua` here is the recursive function itself; the `fib` row of `compare.sh` is the same shape inside `suite.lua`, and on golua that shape takes the linear loop described above.
