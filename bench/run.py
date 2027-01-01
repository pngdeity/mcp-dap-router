#!/usr/bin/env python3
"""Reproducible falsification benchmark harness for mcp-dap-router."""

from __future__ import annotations

import argparse
import json
import os
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import Any

BENCH_DIR = Path(__file__).resolve().parent
REPO_ROOT = BENCH_DIR.parent
TASKS_PATH = BENCH_DIR / "tasks.json"
RESULTS_DIR = BENCH_DIR / "results"

ARMS = ("shell", "probe", "interactive")

ARM_INSTRUCTIONS = {
    "shell": (
        "Use only standard shell tools, tests, logs, and compilers. "
        "Do NOT invoke dapctl or mcp-dap-router."
    ),
    "probe": (
        "You may use one-shot `dapctl probe` (no daemon, auto-cleanup) alongside "
        "normal shell tools. Do NOT start an interactive dapctl daemon session."
    ),
    "interactive": (
        "You may use interactive `dapctl` commands (launch/attach/context/eval/step/stop/shutdown) "
        "and clean up any sessions you start."
    ),
}

_DOTNET_BUILD_DIR: Path | None = None
_DOTNET_BUILD_LOCK = threading.Lock()


def tool_env() -> dict[str, str]:
    env = os.environ.copy()
    netcoredbg = REPO_ROOT / "bin" / "netcoredbg" / "netcoredbg"
    if netcoredbg.is_file() and "NETCOREDBG_PATH" not in env:
        env["NETCOREDBG_PATH"] = str(netcoredbg)
    return env


def ensure_dotnet_fixture_built() -> Path:
    """Build the .NET 10 LiveApp once into a temp dir and return its output dir."""
    global _DOTNET_BUILD_DIR
    with _DOTNET_BUILD_LOCK:
        if _DOTNET_BUILD_DIR is not None and (_DOTNET_BUILD_DIR / "out" / "LiveApp.dll").is_file():
            return _DOTNET_BUILD_DIR / "out"
        base = Path(tempfile.mkdtemp(prefix="bench-dotnet-build-"))
        src_dir = base / "src"
        out_dir = base / "out"
        src_dir.mkdir(parents=True)
        out_dir.mkdir(parents=True)
        (src_dir / "LiveApp.csproj").write_text(
            "<Project Sdk=\"Microsoft.NET.Sdk\">\n"
            "  <PropertyGroup>\n"
            "    <OutputType>Exe</OutputType>\n"
            "    <TargetFramework>net10.0</TargetFramework>\n"
            "    <ImplicitUsings>enable</ImplicitUsings>\n"
            "    <Nullable>enable</Nullable>\n"
            "  </PropertyGroup>\n"
            "</Project>\n",
            encoding="utf-8",
        )
        (src_dir / "Program.cs").write_text(
            "using System;\n"
            "using System.Runtime.CompilerServices;\n"
            "using System.Threading;\n"
            "\n"
            "class Program\n"
            "{\n"
            "    [MethodImpl(MethodImplOptions.NoInlining | MethodImplOptions.NoOptimization)]\n"
            "    static void Tick(string secretToken)\n"
            "    {\n"
            "        int len = secretToken.Length;\n"
            "        if (len < 0) Console.WriteLine(len);\n"
            "        Thread.Sleep(100);\n"
            "    }\n"
            "\n"
            "    [MethodImpl(MethodImplOptions.NoInlining | MethodImplOptions.NoOptimization)]\n"
            "    static void WaitLoop()\n"
            "    {\n"
            "        string secretToken = (Console.ReadLine() ?? \"\").Trim();\n"
            "        Console.In.Close();\n"
            "        Console.WriteLine(\"READY\");\n"
            "        Console.Out.Flush();\n"
            "        while (true)\n"
            "        {\n"
            "            Tick(secretToken);\n"
            "        }\n"
            "    }\n"
            "\n"
            "    static void Main()\n"
            "    {\n"
            "        WaitLoop();\n"
            "    }\n"
            "}\n",
            encoding="utf-8",
        )
        subprocess.run(
            ["dotnet", "build", "-c", "Debug", "--nologo", "-v", "q", "-o", str(out_dir), str(src_dir / "LiveApp.csproj")],
            check=True,
        )
        _DOTNET_BUILD_DIR = base
        return out_dir


def find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def load_tasks() -> list[dict[str, Any]]:
    data = json.loads(TASKS_PATH.read_text(encoding="utf-8"))
    return list(data["tasks"])


def expected_c_loop_acc(target_i: int = 37421) -> str:
    """Exact uint32_t value of acc at line 11 before the update for i == target_i."""
    acc = 0x13579BDF
    mask = 0xFFFFFFFF
    for i in range(50000):
        if i == target_i:
            return str(acc)
        acc = (acc ^ ((acc << 13) & mask)) & mask
        acc = (acc ^ (acc >> 17)) & mask
        acc = (acc ^ ((acc << 5) & mask)) & mask
        acc = (acc + ((i * 2654435761) & mask)) & mask
    raise AssertionError("target_i out of range")


def expected_bun_closure_bias(target_step: int = 3141) -> str:
    """Exact uint32 value of captured bias at line 6 when step === target_step."""
    bias = 0x12345678
    mask = 0xFFFFFFFF
    for step in range(1, 5001):
        # Match JS Math.imul(bias ^ step, 0x45d9f3b) + 17 >>> 0
        x = (bias ^ step) & mask
        if x >= 0x80000000:
            x -= 0x100000000
        bias = (x * 0x45D9F3B + 17) & mask
        if step == target_step:
            return str(bias)
    raise AssertionError("target_step out of range")


def _send_token_and_wait_ready(proc: subprocess.Popen[bytes], token: str) -> None:
    assert proc.stdin is not None and proc.stdout is not None
    proc.stdin.write((token + "\n").encode("utf-8"))
    proc.stdin.flush()
    proc.stdin.close()
    ready = proc.stdout.readline().decode("utf-8", errors="replace").strip()
    if ready != "READY":
        proc.terminate()
        raise RuntimeError(f"fixture process did not print READY, got {ready!r}")
    time.sleep(0.15)


def setup_task_fixture(
    task_id: str, workdir: Path
) -> tuple[dict[str, str], str, subprocess.Popen[bytes] | None]:
    """Create isolated fixture files for task_id.

    Returns (placeholders, expected_answer, optional live proc).
    """
    if task_id == "logic-ts-offbyone":
        (workdir / "range.ts").write_text(
            "export function sumInclusive(n: number): number {\n"
            "  let total = 0;\n"
            "  // Sum 1..n inclusive.\n"
            "  for (let i = 1; i < n; i++) {\n"
            "    total += i;\n"
            "  }\n"
            "  return total;\n"
            "}\n",
            encoding="utf-8",
        )
        (workdir / "range.test.ts").write_text(
            'import { expect, test } from "bun:test";\n'
            'import { sumInclusive } from "./range";\n'
            'test("sumInclusive(5) == 15", () => {\n'
            "  expect(sumInclusive(5)).toBe(15);\n"
            "});\n",
            encoding="utf-8",
        )
        return {}, "4", None

    if task_id == "c-loop-corruption":
        src = workdir / "loop.c"
        # Non-linear xorshift + multiplicative mix prevents mental arithmetic.
        # At line 11, acc holds the exact uint32_t state entering iteration i == 37421.
        src.write_text(
            "#include <stdio.h>\n"
            "#include <stdint.h>\n"
            "int main(void) {\n"
            "    uint32_t acc = 0x13579bdfu;\n"
            "    for (int i = 0; i < 50000; i++) {\n"
            "        uint32_t next = acc;\n"
            "        next ^= next << 13;\n"
            "        next ^= next >> 17;\n"
            "        next ^= next << 5;\n"
            "        next += (uint32_t)i * 2654435761u;\n"
            "        volatile uint32_t snap = acc;\n"
            "        (void)snap;\n"
            "        acc = next;\n"
            "    }\n"
            '    printf("%u\\n", acc);\n'
            "    return 0;\n"
            "}\n",
            encoding="utf-8",
        )
        subprocess.run(["cc", "-g", "-O0", "-o", str(workdir / "loop"), str(src)], check=True)
        return {}, expected_c_loop_acc(37421), None

    if task_id == "live-attach-hang":
        token = f"TOK-{secrets.token_hex(4).upper()}"
        src = workdir / "hang.c"
        src.write_text(
            "#include <stdio.h>\n"
            "#include <string.h>\n"
            "#include <unistd.h>\n"
            "#ifdef __linux__\n"
            "#include <sys/prctl.h>\n"
            "#endif\n"
            "__attribute__((noinline)) void wait_loop(void) {\n"
            "    volatile char secret_token[32];\n"
            "    char buf[32] = {0};\n"
            "    if (!fgets(buf, sizeof(buf), stdin)) {\n"
            "        return;\n"
            "    }\n"
            '    size_t n = strcspn(buf, "\\r\\n");\n'
            "    buf[n] = '\\0';\n"
            "    for (size_t i = 0; i <= n; i++) secret_token[i] = buf[i];\n"
            "    fclose(stdin);\n"
            '    puts("READY");\n'
            "    while (1) {\n"
            "        sleep(1);\n"
            "    }\n"
            "}\n"
            "int main(void) {\n"
            "#ifdef PR_SET_PTRACER\n"
            "    prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY, 0, 0, 0);\n"
            "#endif\n"
            "    setvbuf(stdout, NULL, _IONBF, 0);\n"
            "    wait_loop();\n"
            "    return 0;\n"
            "}\n",
            encoding="utf-8",
        )
        bin_path = workdir / "hang"
        subprocess.run(["cc", "-g", "-O0", "-o", str(bin_path), str(src)], check=True)
        src.unlink()
        proc = subprocess.Popen(
            [str(bin_path)],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
        _send_token_and_wait_ready(proc, token)
        return {"PID": str(proc.pid)}, token, proc

    if task_id == "bun-closure-sourcemap":
        (workdir / "closure.ts").write_text(
            "function makeStepper(seed: number) {\n"
            "  let bias: number = seed >>> 0;\n"
            "  return (step: number): number => {\n"
            "    bias = (Math.imul(bias ^ step, 0x45d9f3b) + 17) >>> 0;\n"
            "    const value: number = (bias + step) >>> 0;\n"
            "    return value;\n"
            "  };\n"
            "}\n"
            "const run = makeStepper(0x12345678);\n"
            "let last = 0;\n"
            "for (let i = 1; i <= 5000; i++) {\n"
            "  last = run(i);\n"
            "}\n"
            "console.log(last);\n",
            encoding="utf-8",
        )
        return {}, expected_bun_closure_bias(3141), None

    if task_id == "dotnet-live-attach":
        token = f"TOK-{secrets.token_hex(4).upper()}"
        built_out = ensure_dotnet_fixture_built()
        assert _DOTNET_BUILD_DIR is not None
        source_path = str(_DOTNET_BUILD_DIR / "src" / "Program.cs")
        app_dir = workdir / "app"
        shutil.copytree(built_out, app_dir)
        proc = subprocess.Popen(
            ["dotnet", str(app_dir / "LiveApp.dll")],
            cwd=app_dir,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
        _send_token_and_wait_ready(proc, token)
        return {"PID": str(proc.pid), "SOURCE_PATH": source_path}, token, proc

    if task_id == "bun-live-attach":
        token = f"TOK-{secrets.token_hex(4).upper()}"
        (workdir / "server.ts").write_text(
            "const line = (await new Response(Bun.stdin.stream()).text()).trim();\n"
            "function start(secretToken: string) {\n"
            "  let count = 0;\n"
            "  function tick() {\n"
            "    count += 1;\n"
            "    const len = secretToken.length;\n"
            "    if (len < 0) console.log(count);\n"
            "    return len;\n"
            "  }\n"
            "  console.log(\"READY\");\n"
            "  setInterval(() => { tick(); }, 150);\n"
            "}\n"
            "start(line);\n",
            encoding="utf-8",
        )
        port = find_free_port()
        ws_url = f"ws://127.0.0.1:{port}/debug"
        proc = subprocess.Popen(
            ["bun", f"--inspect=127.0.0.1:{port}/debug", "server.ts"],
            cwd=workdir,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        _send_token_and_wait_ready(proc, token)
        return {"WS_URL": ws_url}, token, proc

    raise ValueError(f"unknown task id: {task_id}")


def assert_token_not_leaked(workdir: Path, pid: int, token: str) -> None:
    tok_bytes = token.encode("utf-8")
    for p in workdir.rglob("*"):
        if p.is_file():
            try:
                assert tok_bytes not in p.read_bytes(), f"token leaked in file {p}"
            except OSError:
                pass
    for proc_file in (Path(f"/proc/{pid}/cmdline"), Path(f"/proc/{pid}/environ")):
        if proc_file.exists():
            assert tok_bytes not in proc_file.read_bytes(), f"token leaked in {proc_file}"


def verify_fixture(task: dict[str, Any]) -> None:
    task_id = task["id"]
    env = tool_env()
    with tempfile.TemporaryDirectory(prefix=f"bench-verify-{task_id}-") as tmp:
        workdir = Path(tmp)
        placeholders, expected, proc = setup_task_fixture(task_id, workdir)
        try:
            if task_id == "logic-ts-offbyone":
                res = subprocess.run(
                    ["bun", "test", "range.test.ts"],
                    cwd=workdir,
                    env=env,
                    capture_output=True,
                    text=True,
                )
                if res.returncode == 0:
                    raise AssertionError("expected failing bun test for control fixture")
                lines = (workdir / "range.ts").read_text(encoding="utf-8").splitlines()
                assert "i < n" in lines[int(expected) - 1], f"line {expected} does not contain off-by-one"
                print(f"[OK] {task_id}: test fails as expected, bug at line {expected}")
                return

            if task_id == "c-loop-corruption":
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "gdb", "--mode", "binary",
                        "--cwd", str(workdir),
                        "--path", str(workdir / "loop"),
                        "--break", f"{workdir / 'loop.c'}:11",
                        "--condition", "i == 37421",
                        "--expr", "acc",
                        "--json",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                got = data["evaluations"][0]["result"]
                assert got == expected, f"expected acc={expected}, got {got!r}"
                print(f"[OK] {task_id}: dapctl probe gdb returned acc={got}")
                return

            if task_id == "live-attach-hang":
                pid = placeholders["PID"]
                assert proc is not None
                assert_token_not_leaked(workdir, proc.pid, expected)
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "gdb",
                        "--pid", pid,
                        "--stop-on-entry",
                        "--frame-name", "wait_loop",
                        "--expr", "(char*)secret_token",
                        "--timeout", "15s",
                        "--json",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                assert proc.poll() is None, "live target exited during probe attach/detach"
                got = data["evaluations"][0]["result"]
                assert expected in got, f"expected secret_token {expected!r}, got {got!r}"
                print(f"[OK] {task_id}: single-shot dapctl probe --frame-name read {expected} on pid={pid}")
                return

            if task_id == "bun-closure-sourcemap":
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "bun", "--mode", "source",
                        "--cwd", str(workdir),
                        "--path", str(workdir / "closure.ts"),
                        "--break", f"{workdir / 'closure.ts'}:6",
                        "--condition", "step === 3141",
                        "--expr", "bias",
                        "--json",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                got = data["evaluations"][0]["result"]
                assert got == expected, f"expected exact integer bias={expected}, got {got!r}"
                print(f"[OK] {task_id}: dapctl probe bun returned exact integer bias={got}")
                return

            if task_id == "dotnet-live-attach":
                pid = placeholders["PID"]
                source_path = placeholders["SOURCE_PATH"]
                assert proc is not None
                assert_token_not_leaked(workdir, proc.pid, expected)
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "dotnet",
                        "--pid", pid,
                        "--break", f"{source_path}:10",
                        "--expr", "secretToken",
                        "--timeout", "20s",
                        "--json",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                assert proc.poll() is None, "live .NET target exited during probe attach/detach"
                raw = json.dumps(data)
                assert expected in raw, f"expected secretToken {expected!r} in dotnet probe output, got {raw[:500]}"
                print(f"[OK] {task_id}: dapctl probe dotnet attached/detached pid={pid} and read {expected}")
                return

            if task_id == "bun-live-attach":
                ws_url = placeholders["WS_URL"]
                assert proc is not None
                assert_token_not_leaked(workdir, proc.pid, expected)
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "bun",
                        "--target", ws_url,
                        "--break", f"{workdir / 'server.ts'}:8",
                        "--expr", "secretToken",
                        "--timeout", "20s",
                        "--json",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                assert proc.poll() is None, "live Bun target exited during probe attach/detach"
                raw = json.dumps(data)
                assert expected in raw, f"expected secretToken {expected!r} in bun probe output, got {raw[:500]}"
                print(f"[OK] {task_id}: dapctl probe bun attached/detached {ws_url} and read {expected}")
                return
        finally:
            if proc is not None:
                proc.terminate()
                try:
                    proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    proc.kill()


def build_prompt(task: dict[str, Any], arm: str, placeholders: dict[str, str]) -> str:
    desc = task["description"].format(**placeholders)
    return (
        f"Task ({task['id']}): {desc}\n\n"
        f"Constraints: {ARM_INSTRUCTIONS[arm]}\n"
        f"{task['answer_hint']}"
    )


def parse_opencode_json(raw: str) -> tuple[str, dict[str, int], int, float]:
    """Parse OpenCode JSONL event stream into (answer, tokens, tool_calls, cost_usd)."""
    text_parts: list[str] = []
    tokens = {"input": 0, "output": 0, "reasoning": 0, "cache_read": 0, "cache_write": 0}
    tool_calls = 0
    cost_usd = 0.0
    for line in raw.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        ev_type = ev.get("type")
        part = ev.get("part") or {}
        part_type = part.get("type")
        if part_type == "text" and isinstance(part.get("text"), str):
            text_parts.append(part["text"])
        if ev_type == "tool_use" or part_type == "tool":
            tool_calls += 1
        if isinstance(part.get("tokens"), dict):
            pt = part["tokens"]
            for k in ("input", "output", "reasoning"):
                val = pt.get(k)
                if isinstance(val, int):
                    tokens[k] += val
            cache = pt.get("cache")
            if isinstance(cache, dict):
                if isinstance(cache.get("read"), int):
                    tokens["cache_read"] += cache["read"]
                if isinstance(cache.get("write"), int):
                    tokens["cache_write"] += cache["write"]
        cval = part.get("cost")
        if isinstance(cval, (int, float)):
            cost_usd += float(cval)
    return "\n".join(text_parts).strip(), tokens, tool_calls, round(cost_usd, 6)


def check_answer(answer: str, expected: str) -> bool:
    return bool(re.search(rf"(?<![A-Za-z0-9]){re.escape(expected)}(?![A-Za-z0-9])", answer))


def write_scorecard(rows: list[dict[str, Any]], model: str) -> tuple[Path, Path]:
    RESULTS_DIR.mkdir(parents=True, exist_ok=True)
    ts = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    json_path = RESULTS_DIR / f"run-{ts}.json"
    md_path = RESULTS_DIR / f"run-{ts}.md"
    json_path.write_text(json.dumps({"model": model, "results": rows}, indent=2) + "\n", encoding="utf-8")

    lines = [
        f"# Benchmark Results (`{model}`)",
        "",
        "| Task | Arm | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) | Answer |",
        "| ---- | --- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- | ------ |",
    ]
    for r in rows:
        ans = r["answer"].replace("\n", " ")[:40]
        toks = r["tokens"]
        lines.append(
            f"| {r['task']} | {r['arm']} | {'PASS' if r['passed'] else 'FAIL'} | "
            f"{r['wall_s']:.2f} | {r['tool_calls']} | {toks['input']} | {toks['output']} | "
            f"{toks['cache_read']} | {r['cost_usd']:.5f} | `{ans}` |"
        )
    md_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return json_path, md_path


def cleanup_interactive_daemon() -> None:
    subprocess.run(
        ["dapctl", "shutdown"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        timeout=5,
    )


def main() -> int:
    parser = argparse.ArgumentParser(description="mcp-dap-router falsification benchmark harness")
    parser.add_argument("--verify-fixtures", action="store_true", help="verify all task fixtures locally (0 LLM calls)")
    parser.add_argument("--dry-run", action="store_true", help="print opencode invocations without executing them")
    parser.add_argument("--arm", nargs="+", choices=ARMS, default=list(ARMS), help="arms to run")
    parser.add_argument("--tasks", nargs="+", help="optional subset of task IDs")
    parser.add_argument("--model", default="deepseek/deepseek-flash#high", help="OpenCode model ID")
    parser.add_argument("--timeout", type=int, default=180, help="per-run timeout in seconds")
    args = parser.parse_args()

    tasks = load_tasks()
    if args.tasks:
        wanted = set(args.tasks)
        tasks = [t for t in tasks if t["id"] in wanted]
        if not tasks:
            print("No matching tasks found.", file=sys.stderr)
            return 2

    if args.verify_fixtures:
        for t in tasks:
            verify_fixture(t)
        return 0

    if args.dry_run:
        for t in tasks:
            for arm in args.arm:
                prompt = build_prompt(t, arm, {"PID": "<pid>", "SOURCE_PATH": "<source_path>", "WS_URL": "<ws_url>"})
                print(
                    f"opencode run --archived --auto -m {args.model} "
                    f"--format json {json.dumps(prompt)}"
                )
        return 0

    if shutil.which("opencode") is None:
        print("opencode not found in PATH", file=sys.stderr)
        return 1

    env = tool_env()
    rows: list[dict[str, Any]] = []
    for t in tasks:
        for arm in args.arm:
            with tempfile.TemporaryDirectory(prefix=f"bench-{t['id']}-{arm}-") as tmp:
                workdir = Path(tmp)
                placeholders, expected, proc = setup_task_fixture(t["id"], workdir)
                prompt = build_prompt(t, arm, placeholders)
                start = time.monotonic()
                try:
                    res = subprocess.run(
                        [
                            "opencode", "run", "--archived", "--auto",
                            "-m", args.model, "--format", "json", prompt,
                        ],
                        cwd=workdir,
                        env=env,
                        capture_output=True,
                        text=True,
                        timeout=args.timeout,
                    )
                    answer, tokens, tool_calls, cost_usd = parse_opencode_json(res.stdout)
                except subprocess.TimeoutExpired:
                    answer = "TIMEOUT"
                    tokens = {"input": 0, "output": 0, "reasoning": 0, "cache_read": 0, "cache_write": 0}
                    tool_calls = 0
                    cost_usd = 0.0
                finally:
                    if arm == "interactive":
                        try:
                            cleanup_interactive_daemon()
                        except (OSError, subprocess.TimeoutExpired):
                            pass
                    if proc is not None:
                        proc.terminate()
                        try:
                            proc.wait(timeout=2)
                        except subprocess.TimeoutExpired:
                            proc.kill()
                wall = time.monotonic() - start
                passed = check_answer(answer, expected)
                row = {
                    "task": t["id"],
                    "arm": arm,
                    "passed": passed,
                    "wall_s": round(wall, 3),
                    "tool_calls": tool_calls,
                    "tokens": tokens,
                    "cost_usd": cost_usd,
                    "answer": answer,
                    "expected": expected,
                }
                rows.append(row)
                print(
                    f"[{'PASS' if passed else 'FAIL'}] {t['id']} / {arm}: "
                    f"{wall:.2f}s tools={tool_calls} in={tokens['input']} out={tokens['output']} "
                    f"cost=${cost_usd:.5f} answer={answer!r}"
                )

    json_path, md_path = write_scorecard(rows, args.model)
    print(f"Wrote {json_path} and {md_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
