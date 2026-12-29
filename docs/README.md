# MCP-to-DAP router: documentation

This directory holds long-form documentation. The two files at the repository
root are inputs, not outputs: `handoff.md` states the objective and the
three-tier verification mandate, and `supplement.md` extends it with the
dynamic-lifecycle requirements. Everything else here is written by the project.

| Document          | Covers                                                                                                              |
| ----------------- | ------------------------------------------------------------------------------------------------------------------- |
| `architecture.md` | The Functional Core / Imperative Shell split, the trust boundaries, and why the tiers are divided the way they are. |
| `verification.md` | How to run each tier, what each tier does and does not prove, and the negative-control discipline.                  |
| `tiers.md`        | Per-tier status: what is done, what is blocked, and what is deliberately out of scope.                              |

Tier-specific notes live next to their artefacts rather than here, so they
cannot drift from the thing they describe:

| Note                                                      | Lives at                   |
| --------------------------------------------------------- | -------------------------- |
| Tier 2 proof method, circularity check, negative controls | `verify/z3/README.md`      |
| Tier 1 lifecycle model bounds and liveness caveats        | `spec/lifecycle/`          |
| Tier 1 boundary custody model and the H1 defect           | `spec/boundary/`           |
| Tier 3 imperative shell plan                              | `internal/shell/README.md` |

The single entry point for running everything is `go run ./tools/verify` at the
root. It takes `-list` to show the checks, `-tier N` and `-name N` to run a
subset, and `-v` to stream tool output.

Vendored tool jars live in `bin/` (ignored by git, checksums pinned in
`schema/SHA256SUMS`): `tla2tools.jar` for TLC and `apalache/` for symbolic
model checking.

| Tool                     | Purpose                                                             |
| ------------------------ | ------------------------------------------------------------------- |
| `tools/verify`           | Runs every verification check; the single entry point.              |
| `tools/gen-dap-types`    | Generates `internal/protocol/dap/types.gen.go` from the DAP schema. |
| `tools/gen-dap-dispatch` | Generates `internal/protocol/dap/dispatch.gen.go`.                  |
