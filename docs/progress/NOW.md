# Now

Overwritten at every handoff (AGENTS.md › Session protocol › End). At most 40 lines; history lives in [LOG.md](LOG.md).

- **Updated:** 2026-12-08, Claude with Lukas (P1-06 done)
- **Phase:** 1 Foundations, in progress (6/15 done)
- **Active item:** none
- **Branch:** main

## State

- Docs v4.1 (docs/01–04) are the source of truth.
  - P1-01–P1-03: Go skeleton, Taskfile, lint; local stack (PostgreSQL 18.6 on `127.0.0.1:55432`, Redis 8.10.3), migration runner, `dbtest`; `internal/platform` (`money`, `ids`, `config`, `db.InTx`/`MapError`, `logx`).
  - P1-04: `internal/archtest` import rules (E1, E2).
  - P1-05: ledger schema `0002_ledger.sql` (triggers own balances, guards raise 23514, app locks only through `ledger.lock_accounts`).
  - P1-06: ledger Go API in `internal/kit/ledger`: `Service` with `Class` registry, `OpenAccount` (advisory lock, bounded accounts unsharded), `Batch` `Lock`/`Post`/`Resolve`/`Flush`; sqlc v1.31.1 (`task gen`; generated code in `internal/kit/ledger/internal/ledgerdb`, E16). `OpenAccount` and `Flush` need READ COMMITTED (AD-09).
- Baseline: `task check` → `check OK` (now includes `sqlc diff`). Full suite: `task test` (needs Docker; green under `-race`).
- Environment: WSL2, Go 1.27.4, task 3.54.0, Docker Desktop 4.97 (Engine 29.9.2); enable WSL integration for the distro. A native PostgreSQL on the Windows host holds 5432, hence 55432. When Docker Desktop's pulls fail: `go run github.com/google/go-containerregistry/cmd/crane@v0.20.6 pull <image> <file>.tar`, then `docker load -i <file>.tar`.
- Loop: item brief (G1) → tests (G2, unless `Skip: G2`) → implementation → G3–G5 → owner's `approve` → merge `--no-ff` (AGENTS.md).

## Next step

1. Owner runs `/clear`, then `/catchup`. Propose P1-07 Ledger sealer and chain verification, or P1-08 Ledger property tests (both critical, both unblocked by P1-06); start with the item brief (G1).

## Open questions (owner decides)

- Spec gap (P1-03 D15): TD §1.5 maps `55P03` (`lock_timeout`), but no section sets a `lock_timeout` value, so without one a lock wait never times out. Decide with the item that defines API and worker timeouts.
- Docker Desktop cannot pull images (proxy `http.docker.internal:3128` → `EOF`); workaround above. If `docker ps` hangs or testcontainers stay `Created`: restart Docker Desktop, then remove containers labelled `org.testcontainers`.
- Integration tests flake about 1 run in 4: testcontainers `get state … context deadline exceeded` after 60 s, `invalid body length`, or `docker.sock: no such file` when Docker Desktop restarts. Rerun; a lasting fix (Docker Engine inside WSL, or longer waits) is the owner's call.
- CI on GitHub Actions (TD §34.4): deferred by the owner on 2026-10-28.

## Recent decisions

- 2026-12-08: P1-06: sqlc now (generated code under the kit, resolving the P1-04 question); shard per batch; `Class` + `OpenAccount`; review round 1: `OpenAccount` keeps bounded accounts unsharded under an advisory lock, a locked batch decides by account id and creates no account; round 2: `AnyShard` after `Lock` uses the lowest locked shard (brief D5–D8).
- 2026-12-07: P1-05: guards beyond TD §3.1, now in TD; column-level INSERT for the app role; `ledger.lock_accounts`.
- 2026-12-07: govulncheck GO-2026-6974 fixed on main by bumping otel to v1.47.0 (0835e1a).
