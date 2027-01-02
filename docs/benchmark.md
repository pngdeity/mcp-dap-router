# Falsification benchmark methods and results

This document records the methodology, fixtures, empirical results, and
follow-up fixes from evaluating `mcp-dap-router` and `dapctl` against plain
shell workflows.

## Purpose and hypothesis

Interactive step-debugging is commonly assumed to help coding agents diagnose
runtime bugs. This benchmark tests that claim adversarially across stratified
tasks:

- **`shell`**: standard shell tools, tests, logs, compilers, and native batch
  debuggers (no `dapctl` or `mcp-dap-router`).
- **`probe`**: one-shot `dapctl probe` snapshots (in-process, auto-cleanup)
  alongside normal shell tools (no interactive daemon).
- **`interactive`**: stateful daemonized `dapctl` sessions with clean
  per-run `dapctl shutdown`.

## Methodology

- **Harness:** [`bench/run.py`](../bench/run.py) and
  [`bench/tasks.json`](../bench/tasks.json).
- **Invocation:** `opencode run --archived --auto -m deepseek/deepseek-flash#high --format json <prompt>`.
- **Isolation:** Every `(task, arm)` pair runs in a fresh temporary directory;
  every `interactive` run shuts down its daemon on exit.
- **Anti-leakage design:**
  - `c-loop-corruption` (50,000 iterations) and `bun-closure-sourcemap` (5,000
    iterations) use non-linear 32-bit state transitions so answers cannot be
    computed mentally.
  - All live-attach tasks generate a fresh random `TOK-<8hex>` token per run,
    write it to the target over stdin, and close stdin before printing `READY`.
    Tokens are verified absent from workspace files, `/proc/<pid>/cmdline`, and
    `/proc/<pid>/environ`.
- **Metrics:** Pass/fail regex match against exact ground truth, wall-clock
  seconds, tool-call count, input/output/cache-read tokens, and USD cost parsed
  from OpenCode JSONL events.

## Round 1 results (`deepseek/deepseek-flash#high`, 2026-12-31)

Source artifacts: `bench/results/run-20261231T212200Z.{json,md}` (git-ignored).
12 runs total (4 tasks × 3 arms), 12/12 PASS, total cost `$0.02530`.

| Task                    | Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) | Answer         |
| ----------------------- | ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- | -------------- |
| `logic-ts-offbyone`     | `shell`       | PASS | 6.52     | 3     | 9455      | 154        | 36480      | 0.00164  | `4`            |
| `logic-ts-offbyone`     | `probe`       | PASS | 6.03     | 2     | 6338      | 139        | 28288      | 0.00115  | `4`            |
| `logic-ts-offbyone`     | `interactive` | PASS | 4.58     | 1     | 6000      | 59         | 16768      | 0.00100  | `4`            |
| `c-loop-corruption`     | `shell`       | PASS | 9.69     | 3     | 7408      | 473        | 41472      | 0.00189  | `3674868451`   |
| `c-loop-corruption`     | `probe`       | PASS | 17.02    | 4     | 6689      | 613        | 52736      | 0.00167  | `3674868451`   |
| `c-loop-corruption`     | `interactive` | PASS | 20.15    | 7     | 8478      | 488        | 92672      | 0.00221  | `3674868451`   |
| `live-attach-hang`      | `shell`       | PASS | 10.79    | 4     | 10761     | 472        | 62464      | 0.00240  | `TOK-60880D3D` |
| `live-attach-hang`      | `probe`       | PASS | 20.17    | 14    | 14221     | 830        | 172800     | 0.00359  | `TOK-79857560` |
| `live-attach-hang`      | `interactive` | PASS | 37.68    | 22    | 14866     | 1450       | 370304     | 0.00575  | `TOK-CE00D193` |
| `bun-closure-sourcemap` | `shell`       | PASS | 6.80     | 3     | 6370      | 266        | 39936      | 0.00128  | `2100301872`   |
| `bun-closure-sourcemap` | `probe`       | PASS | 7.41     | 3     | 6466      | 219        | 39808      | 0.00143  | `2100301872`   |
| `bun-closure-sourcemap` | `interactive` | PASS | 6.43     | 3     | 6457      | 196        | 39552      | 0.00128  | `2100301872`   |

### Round 1 totals by arm

| Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) |
| ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- |
| `shell`       | 4/4  | 33.80    | 13    | 33994     | 1365       | 180352     | 0.00721  |
| `probe`       | 4/4  | 50.63    | 23    | 33714     | 1801       | 293632     | 0.00784  |
| `interactive` | 4/4  | 68.84    | 33    | 35801     | 2193       | 519296     | 0.01024  |

### Concrete gaps exposed by round 1

1. **Caller-frame gap in `dapctl probe`:** On `live-attach-hang`, `probe`
   stopped in frame 0 (`clock_nanosleep`) and lacked `--frame-name` /
   `--frame-index` to evaluate `--expr` in `wait_loop`, costing 14 tool calls
   versus 4 for `gdb -batch`. Fixed in `mcp-dap-router` `v0.2.0`.
2. **Large-integer formatting bug in `bun-dap`:** `FormatRemoteObject`
   formatted `2100301872` as `2.100301872e+09` via Go `%g`. Fixed in `bun-dap`
   `v0.1.0` (`|n| <= 2^53 - 1` rendered as exact base-10 integer, preferring
   JSC `description`).
3. **Interactive stepping drag:** On the two non-trivial native tasks
   (`c-loop-corruption` and `live-attach-hang`), `interactive` used **4.1× more
   tool calls** (29 vs 7) and **4.5× more cache-read tokens** (462,976 vs
   103,936) than `shell`.

## Round 2 harness and deterministic fixture verification (2027-01-01)

To test the surviving niche where `gdb -batch` does not apply, two managed
runtime live-attach tasks were added alongside the updated Round 1 tasks:

- `dotnet-live-attach`: live `.NET 10` process (`netcoredbg` 3.2.0-1092)
  holding a random stdin-fed `secretToken` inside `Tick`.
- `bun-live-attach`: live Bun 1.5.0 process exposing `--inspect` over
  WebSocket (`bun-dap` `v0.1.0`) holding a random stdin-fed `secretToken`
  closure variable inside `tick`.

All 6 fixtures passed `python3 bench/run.py --verify-fixtures` with 0 LLM calls:

- `logic-ts-offbyone`: `bun test` fails as expected; bug at line 4.
- `c-loop-corruption`: `dapctl probe gdb` returned `acc=3674868451`.
- `live-attach-hang`: single-shot `dapctl probe --frame-name wait_loop` read
  `TOK-A1AFB357` while keeping PID `282462` alive.
- `bun-closure-sourcemap`: `dapctl probe bun` returned exact integer
  `bias=2100301872` (no scientific notation).
- `dotnet-live-attach`: `dapctl probe dotnet` attached/detached PID `284470`
  and read `TOK-26F50724` via a source `file:line` breakpoint. Real-world
  `netcoredbg` 3.2.0-1092 findings on `.NET 10`: `--stop-on-entry` attach does
  not pause execution, and function breakpoints return `0x80070057` on
  `configurationDone`; line breakpoints work cleanly and detach safely.
- `bun-live-attach`: `dapctl probe bun` attached/detached
  `ws://127.0.0.1:53825/debug` and read `TOK-F6FBB4D4`.

## Round 2 results (`deepseek/deepseek-flash#high`, 2027-01-01)

Source artifacts: `bench/results/run-20270102T000557Z.{json,md}` (git-ignored).
18 runs total (6 tasks × 3 arms), 17/18 PASS, recorded cost `$0.04503`
(excluding the unrecorded cost of the timed-out `dotnet-live-attach` / `shell`
run, whose stdout JSONL stream did not flush before timeout).

| Task                    | Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) | Answer         |
| ----------------------- | ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- | -------------- |
| `logic-ts-offbyone`     | `shell`       | PASS | 4.54     | 1     | 5902      | 63         | 16768      | 0.00100  | `4`            |
| `logic-ts-offbyone`     | `probe`       | PASS | 5.44     | 2     | 6372      | 116        | 28032      | 0.00111  | `4`            |
| `logic-ts-offbyone`     | `interactive` | PASS | 5.70     | 2     | 6075      | 109        | 28288      | 0.00109  | `4`            |
| `c-loop-corruption`     | `shell`       | PASS | 17.20    | 3     | 6463      | 384        | 41216      | 0.00161  | `3674868451`   |
| `c-loop-corruption`     | `probe`       | PASS | 8.09     | 3     | 6413      | 339        | 40576      | 0.00155  | `3674868451`   |
| `c-loop-corruption`     | `interactive` | PASS | 19.08    | 5     | 10385     | 378        | 71936      | 0.00222  | `3674868451`   |
| `live-attach-hang`      | `shell`       | PASS | 10.71    | 4     | 8223      | 396        | 56192      | 0.00179  | `TOK-EB64405E` |
| `live-attach-hang`      | `probe`       | PASS | 8.07     | 4     | 8540      | 330        | 43904      | 0.00169  | `TOK-E1F2F77C` |
| `live-attach-hang`      | `interactive` | PASS | 14.52    | 9     | 11618     | 621        | 123136     | 0.00281  | `TOK-4885A138` |
| `bun-closure-sourcemap` | `shell`       | PASS | 9.81     | 4     | 6534      | 380        | 52224      | 0.00154  | `2100301872`   |
| `bun-closure-sourcemap` | `probe`       | PASS | 7.02     | 2     | 6281      | 197        | 28416      | 0.00141  | `2100301872`   |
| `bun-closure-sourcemap` | `interactive` | PASS | 12.18    | 4     | 6596      | 310        | 52224      | 0.00149  | `2100301872`   |
| `dotnet-live-attach`    | `shell`       | FAIL | 182.02   | 0     | 0         | 0          | 0          | 0.00000  | `TIMEOUT`      |
| `dotnet-live-attach`    | `probe`       | PASS | 10.80    | 4     | 9640      | 309        | 58752      | 0.00192  | `TOK-C75A1075` |
| `dotnet-live-attach`    | `interactive` | PASS | 10.57    | 4     | 8976      | 300        | 58368      | 0.00180  | `TOK-58D76E3E` |
| `bun-live-attach`       | `shell`       | PASS | 85.17    | 26    | 15047     | 5259       | 460544     | 0.00931  | `TOK-537D9BDD` |
| `bun-live-attach`       | `probe`       | PASS | 14.06    | 7     | 12645     | 571        | 93184      | 0.00265  | `TOK-185E3CAD` |
| `bun-live-attach`       | `interactive` | PASS | 42.14    | 38    | 36334     | 2811       | 438144     | 0.01002  | `TOK-01B6FC96` |

### Round 2 totals by arm (all 6 tasks)

| Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) |
| ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- |
| `shell`       | 5/6  | 309.43   | 38    | 42169     | 6482       | 626944     | 0.01526  |
| `probe`       | 6/6  | 53.48    | 22    | 49891     | 1862       | 292864     | 0.01034  |
| `interactive` | 6/6  | 104.18   | 62    | 79984     | 4529       | 772096     | 0.01943  |

### Round 2 subgroup breakdown

**First 4 tasks (`logic-ts-offbyone`, `c-loop-corruption`, `live-attach-hang`, `bun-closure-sourcemap`):**

| Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) |
| ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- |
| `shell`       | 4/4  | 42.25    | 12    | 27122     | 1223       | 166400     | 0.00595  |
| `probe`       | 4/4  | 28.62    | 11    | 27606     | 982        | 140928     | 0.00577  |
| `interactive` | 4/4  | 51.47    | 20    | 34674     | 1418       | 275584     | 0.00761  |

**Managed live attach (`dotnet-live-attach`, `bun-live-attach` — where `gdb -batch` does not apply):**

| Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) |
| ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- |
| `shell`       | 1/2  | 267.18   | 26    | 15047     | 5259       | 460544     | 0.00931  |
| `probe`       | 2/2  | 24.86    | 11    | 22285     | 880        | 151936     | 0.00457  |
| `interactive` | 2/2  | 52.71    | 42    | 45310     | 3111       | 496512     | 0.01182  |

### Round 1 vs round 2 key deltas

- **`live-attach-hang` (`probe` before vs after `--frame-name`):** Dropped from
  `20.17s / 14 tools / 172,800 cache read / $0.00359` (Round 1) to
  `8.07s / 4 tools / 43,904 cache read / $0.00169` (Round 2) — **2.5× faster,
  3.5× fewer tool calls, and 3.9× fewer cache-read tokens**, matching or
  beating `gdb -batch` (`10.71s / 4 tools / 56,192 cache read / $0.00179`).
- **Caveats:** `n=1` per cell means small differences on the first 4 tasks
  (`c-loop-corruption`, `bun-closure-sourcemap`, `logic-ts-offbyone`) include
  normal model variance. On `dotnet-live-attach / shell`, unrecorded tokens/cost
  from the timeout mean `shell`'s actual total cost was higher than `$0.01526`.

## Verdict

1. **Ordinary logic bugs:** No debugger is needed — `shell` answered
   `logic-ts-offbyone` directly in `4.54s` / `1` tool / `$0.00100`.
2. **One-shot `dapctl probe` earned its keep on managed live attach:** Once
   `--frame-name` was added, `probe` achieved **6/6 PASS** and beat both `shell`
   and `interactive` on wall time (`53.48s` vs `309.43s` / `104.18s`), tool
   calls (`22` vs `38` / `62`), cache-read tokens (`293k` vs `627k` / `772k`),
   and cost (`$0.01034` vs `$0.01526+` / `$0.01943`). The gap was largest
   precisely where no native batch CLI exists:
   - `dotnet-live-attach`: `probe` **PASS in `10.80s` (`4` tools, `$0.00192`)**
     vs `shell` **TIMEOUT at `182.02s`**.
   - `bun-live-attach`: `probe` **PASS in `14.06s` (`7` tools, `$0.00265`)**
     vs `shell` **`85.17s` (`26` tools, `$0.00931`)** — **6.1× faster and
     3.5× cheaper**.
3. **Interactive multi-turn stepping remains the wrong default for agents:**
   Across both rounds, `interactive` carried heavy turn/context overhead
   (Round 2: `104.18s`, `62` tools, `772k` cache read, `$0.01943` — roughly
   **2× slower, 2.8× more tool calls, and 1.9× more expensive** than `probe`).
4. **`bun-dap` has clear dual value:** Standalone utility for human Neovim,
   Helix, and Zed users today, plus the backend enabling `dapctl probe` to beat
   ad-hoc WebSocket scripting on live Bun processes by ~6× wall time.
