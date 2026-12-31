#!/usr/bin/env python3
"""Reproducible falsification benchmark harness for mcp-dap-router."""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any

BENCH_DIR = Path(__file__).resolve().parent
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


def load_tasks() -> list[dict[str, Any]]:
    data = json.loads(TASKS_PATH.read_text(encoding="utf-8"))
    return list(data["tasks"])


def setup_task_fixture(task_id: str, workdir: Path) -> tuple[dict[str, str], subprocess.Popen[bytes] | None]:
    """Create isolated fixture files for task_id. Returns (placeholders, optional live proc)."""
    if task_id == "logic-ts-offbyone":
        # Put the off-by-one condition explicitly on line 4 so line number is unambiguous.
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
        return {}, None

    if task_id == "c-loop-corruption":
        src = workdir / "loop.c"
        # At line 11 with i==37421, acc == 2 * 37421 == 74842.
        src.write_text(
            "#include <stdio.h>\n"
            "#include <stdint.h>\n"
            "int main(void) {\n"
            "    int64_t acc = 0;\n"
            "    for (int i = 0; i < 50000; i++) {\n"
            "        int delta = 2;\n"
            "        if (i == 49999) {\n"
            "            delta = 999;\n"
            "        }\n"
            "        int64_t snapshot = acc;\n"
            "        (void)snapshot;\n"
            "        acc += delta;\n"
            "    }\n"
            '    printf("%lld\\n", (long long)acc);\n'
            "    return 0;\n"
            "}\n",
            encoding="utf-8",
        )
        subprocess.run(["cc", "-g", "-O0", "-o", str(workdir / "loop"), str(src)], check=True)
        return {}, None

    if task_id == "live-attach-hang":
        src = workdir / "hang.c"
        src.write_text(
            "#include <stdio.h>\n"
            "#include <string.h>\n"
            "#include <unistd.h>\n"
            "#ifdef __linux__\n"
            "#include <sys/prctl.h>\n"
            "#endif\n"
            "__attribute__((noinline)) void wait_loop(void) {\n"
            '    volatile char secret_token[32];\n'
            "    const char *a = \"ALPHA-\";\n"
            "    const char *b = \"7941-\";\n"
            "    const char *c = \"KILO\";\n"
            "    char buf[32];\n"
            "    snprintf(buf, sizeof(buf), \"%s%s%s\", a, b, c);\n"
            "    for (size_t i = 0; i <= strlen(buf); i++) secret_token[i] = buf[i];\n"
            "    while (1) {\n"
            "        sleep(1);\n"
            "    }\n"
            "}\n"
            "int main(void) {\n"
            "#ifdef PR_SET_PTRACER\n"
            "    prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY, 0, 0, 0);\n"
            "#endif\n"
            "    setvbuf(stdout, NULL, _IONBF, 0);\n"
            '    puts("READY");\n'
            "    wait_loop();\n"
            "    return 0;\n"
            "}\n",
            encoding="utf-8",
        )
        bin_path = workdir / "hang"
        subprocess.run(["cc", "-g", "-O0", "-o", str(bin_path), str(src)], check=True)
        proc = subprocess.Popen(
            [str(bin_path)],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
        assert proc.stdout is not None
        ready = proc.stdout.readline().decode("utf-8", errors="replace").strip()
        if ready != "READY":
            proc.terminate()
            raise RuntimeError(f"live-attach-hang did not print READY, got {ready!r}")
        time.sleep(0.1)
        return {"PID": str(proc.pid)}, proc

    if task_id == "bun-closure-sourcemap":
        # With seed=57, initial bias=67; at step==12 after adding 3+6+9+12=30, bias=97.
        (workdir / "closure.ts").write_text(
            "function makeStepper(seed: number) {\n"
            "  let bias: number = seed + 10;\n"
            "  return (step: number): number => {\n"
            "    if (step % 3 === 0) {\n"
            "      bias += step;\n"
            "    }\n"
            "    const value: number = bias + step;\n"
            "    return value;\n"
            "  };\n"
            "}\n"
            "const run = makeStepper(57);\n"
            "let last = 0;\n"
            "for (let i = 1; i <= 15; i++) {\n"
            "  last = run(i);\n"
            "}\n"
            "console.log(last);\n",
            encoding="utf-8",
        )
        return {}, None

    raise ValueError(f"unknown task id: {task_id}")


def verify_fixture(task: dict[str, Any]) -> None:
    task_id = task["id"]
    expected = str(task["expected_answer"])
    with tempfile.TemporaryDirectory(prefix=f"bench-verify-{task_id}-") as tmp:
        workdir = Path(tmp)
        placeholders, proc = setup_task_fixture(task_id, workdir)
        try:
            if task_id == "logic-ts-offbyone":
                res = subprocess.run(
                    ["bun", "test", "range.test.ts"],
                    cwd=workdir,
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
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "gdb",
                        "--pid", pid,
                        "--stop-on-entry",
                        "--timeout", "15s",
                        "--json",
                    ],
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                assert proc is not None and proc.poll() is None, "live target exited during probe attach/detach"
                frames = [f.get("name", "") for f in data.get("frames", [])]
                assert any("wait_loop" in name for name in frames), (
                    f"expected wait_loop frame in attach probe, got frames={frames}"
                )
                print(f"[OK] {task_id}: attached/detached live pid={pid} (frames={frames})")
                return

            if task_id == "bun-closure-sourcemap":
                out = subprocess.run(
                    [
                        "dapctl", "probe", "--debugger", "bun", "--mode", "source",
                        "--cwd", str(workdir),
                        "--path", str(workdir / "closure.ts"),
                        "--break", f"{workdir / 'closure.ts'}:8",
                        "--condition", "step === 12",
                        "--expr", "bias",
                        "--json",
                    ],
                    capture_output=True,
                    text=True,
                    check=True,
                )
                data = json.loads(out.stdout)
                got = data["evaluations"][0]["result"]
                assert got == expected, f"expected bias={expected}, got {got!r}"
                print(f"[OK] {task_id}: dapctl probe bun returned bias={got}")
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


def parse_opencode_json(raw: str) -> tuple[str, dict[str, int]]:
    text_parts: list[str] = []
    tokens = {"input": 0, "output": 0, "reasoning": 0}
    for line in raw.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        part = ev.get("part") or {}
        if part.get("type") == "text" and isinstance(part.get("text"), str):
            text_parts.append(part["text"])
        if isinstance(part.get("tokens"), dict):
            for k in tokens:
                val = part["tokens"].get(k)
                if isinstance(val, int):
                    tokens[k] += val
    return "\n".join(text_parts).strip(), tokens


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
        "| Task | Arm | Pass | Wall (s) | Input tok | Output tok | Answer |",
        "| ---- | --- | ---- | -------- | --------- | ---------- | ------ |",
    ]
    for r in rows:
        ans = r["answer"].replace("\n", " ")[:40]
        lines.append(
            f"| {r['task']} | {r['arm']} | {'PASS' if r['passed'] else 'FAIL'} | "
            f"{r['wall_s']:.2f} | {r['tokens']['input']} | {r['tokens']['output']} | `{ans}` |"
        )
    md_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return json_path, md_path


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
                prompt = build_prompt(t, arm, {"PID": "<pid>"})
                print(f"opencode run -m {args.model} --format json {json.dumps(prompt)}")
        return 0

    if shutil.which("opencode") is None:
        print("opencode not found in PATH", file=sys.stderr)
        return 1

    rows: list[dict[str, Any]] = []
    for t in tasks:
        for arm in args.arm:
            with tempfile.TemporaryDirectory(prefix=f"bench-{t['id']}-{arm}-") as tmp:
                workdir = Path(tmp)
                placeholders, proc = setup_task_fixture(t["id"], workdir)
                prompt = build_prompt(t, arm, placeholders)
                start = time.monotonic()
                try:
                    env = os.environ.copy()
                    res = subprocess.run(
                        ["opencode", "run", "-m", args.model, "--format", "json", prompt],
                        cwd=workdir,
                        env=env,
                        capture_output=True,
                        text=True,
                        timeout=args.timeout,
                    )
                    answer, tokens = parse_opencode_json(res.stdout)
                except subprocess.TimeoutExpired:
                    answer, tokens = "TIMEOUT", {"input": 0, "output": 0, "reasoning": 0}
                finally:
                    if proc is not None:
                        proc.terminate()
                        try:
                            proc.wait(timeout=2)
                        except subprocess.TimeoutExpired:
                            proc.kill()
                wall = time.monotonic() - start
                passed = check_answer(answer, str(t["expected_answer"]))
                row = {
                    "task": t["id"],
                    "arm": arm,
                    "passed": passed,
                    "wall_s": round(wall, 3),
                    "tokens": tokens,
                    "answer": answer,
                    "expected": str(t["expected_answer"]),
                }
                rows.append(row)
                print(f"[{'PASS' if passed else 'FAIL'}] {t['id']} / {arm}: {wall:.2f}s answer={answer!r}")

    json_path, md_path = write_scorecard(rows, args.model)
    print(f"Wrote {json_path} and {md_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
