# Tasks

<!-- Agent contract
     Read this file before asking what to work on.
     Claim a task by appending (@agent-id) to its line, before starting.
     Remove a task only when its Verification command succeeds. Your belief that
     it works is not evidence.
     Add work you discover under the tier it belongs to, with an ID and a
     Verification command. Default to P2 when unsure.
     Do not reprioritize someone else's task. Record the concern in its Details
     and leave the priority alone.
-->

<!-- A task is a checkbox plus nested metadata fields, as in the P1 example.
     Completed tasks are removed, never checked off: put `closes <id>` in the
     commit and git log becomes the archive.
     Priority: P0 broken or users blocked. P1 planned work. P2 valuable, not
     blocking. P3 someday, kept for reference.
     Full field reference: README, Task tracking section.
-->

<!-- policy: Run tests before every commit. Never skip CI checks.
     policy: Prefer fixing root causes over symptoms. -->

## P0

## P1

## P2

## P3

- [ ] Re-check Tier 2 control set after any mechanism change to `ids.go`
  - **ID**: tier2-ids-recheck
  - **Tags**: verification, z3
  - **Details**: If a change alters the allocator's mechanism rather than its
    constants, re-run `verify/z3/id_mapping.py` and re-derive the theorem rather
    than only regenerating `core.json`.
  - **Acceptance**: All Tier 2 Z3 obligations and negative controls pass.
  - **Verification**: `go run ./tools/verify --tier 2`
  - **Files**: `internal/core/ids.go`, `verify/z3/id_mapping.py`
  - **Touches**: `verify/z3/`

- [ ] Revisit `Table.graveyard` growth if long-lived sessions restart thousands of times
  - **ID**: table-graveyard-growth
  - **Tags**: core, memory
  - **Details**: Tombstones are dropped when a server is released, so the map
    stays bounded by restarts of live servers. Revisit only if long-lived
    sessions restart thousands of times without release.
  - **Acceptance**: Bounds analysis or eviction strategy documented and verified
    against `internal/core` purity and Tier 2 invariants.
  - **Verification**: `go test -race ./internal/core/... && go run ./tools/verify --tier 2`
  - **Files**: `internal/core/`
  - **Touches**: `internal/core/`
