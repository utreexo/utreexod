# AGENTS.md

Guide for coding agents working in `utreexod`, a Bitcoin full node with
Utreexo accumulator support forked from `btcd` and mid-way through a
bottom-up migration back to upstream `btcd` modules.

## Package Ownership & Boundaries

| Category | Packages | Rule |
| --- | --- | --- |
| **Utreexod-owned** | `bip182`, `bip183`, `utreexoblock`, `utreexoparams`, `blockchain`, `blockchain/indexers`, `netsync`, `wallet`, `bdkwallet`, `electrum`, root (`server.go`, `config.go`, `rpcserver.go`), `cmd/*` | Put new utreexo logic here. Strict linters cover only part of this set (see below). |
| **Upstream-bound `btcd` forks** | `txscript`, `btcutil` (+ subpackages), `btcjson`, `rpcclient`, `connmgr`, `addrmgr`, `peer`, `mempool`, `database` (+ `ffldb`), `mining` | Slated for replacement by upstream `btcd` modules. Do **not** add new utreexo imports or fields here, and do not regress to `btcd` v1 imports where `/v2` exists. |
| **Pure `btcd/wire` mirror** | `internal/btcdwire` | `btcd/wire` framing/helpers only, kept in sync with upstream except for the changes listed at the top of `message.go`. Zero utreexo or `utreexod/*` imports. |

Strict linters (`errcheck`, `ineffassign`, `staticcheck` SA, `unused`) are
scoped in `.golangci.yml` to `bip182`, `bip183`, `utreexoblock`,
`utreexoparams`, `blockchain/indexers`, `blockchain/utreexo*.go`, `wallet`,
`electrum`, and `bdkwallet`. `netsync` gets all of them except `errcheck`.
The rest of `blockchain`, the root files, and `cmd/*` only get `govet` and
`unconvert`. `errcheck` is off in `_test.go` files.

Import boundaries are mechanically enforced by `arch_boundary_test.go`
(`go test -run TestArchBoundary .`).

## Four Node Modes (`config.go`)

1. **CSN (default):** `NoUtreexo=false`, `utreexoView != nil`, `utxoCache == nil`, `Prune=550`, optional `AssumeUtreexo`/SwiftSync TTLs and `WatchOnlyWallet` + `Electrum`.
2. **Plain full node:** `--noutreexo` (`utreexoView == nil`, `utxoCache != nil`).
3. **Archival bridge:** `--flatutreexoproofindex` or `--utreexoproofindex` with `--prune=0` (implicitly forces `NoUtreexo=true` and `NoAssumeUtreexo=true`).
4. **Pruned bridge:** `--flatutreexoproofindex` or `--utreexoproofindex` with `--prune>=550` (550 is the default).

## Hard Invariants (Do Not Violate)

- **Bridge nodes are not CSNs:** `IsUtreexoViewActive()` is `false` on bridge nodes. Never dereference `b.utreexoView` without checking it.
- **Pruned flat index partial struct:** in `FlatUtreexoProofIndex`, `targetState`, `proofState`, `leafDataState`, `ttlState`, and `proofStatsState` are uninitialized (nil `mtx`) when `config.Pruned == true`. Never touch them in pruned mode outside `migrateArchivalToPruned`, which loads the ones it reads and clears all five before returning.
- **Bridge flush ordering (`blockchain/indexers/utreexobackend.go`):** on block connect (`onConnect=true`), drain `proofPipeline`, `Sync()` flat files, call `FlushMainDB()`, and flush `utreexoState` last (forest must never get ahead of `mainDB`). On disconnect, each index's `DisconnectBlock` calls `flushUtreexoState` right after the undo, before `mainDB` drops undo/spend-journal data. On startup, if `forest.IsRecordMode()`, run `RehashAndProve(nil)` then `ExitRecordMode()` before replay.
- **Write-once proof store (`blockchain/accept.go`):** on CSNs, run `checkUtreexoContext` before `db.Update`. Persist block and proof in the same `db.Update`; failures must leave both DB and `utreexoView` unchanged.
- **CSN consensus parity (`blockchain/utreexoviewpoint.go`):** `DedupeBlock` only computes accumulator skip lists and does not validate spend order or duplicates. Consensus violations must return a `RuleError` (recording `statusValidateFailed`), not a plain error. Utreexo proof failures must stay plain errors and never mark the block invalid, since the block hash does not commit to the proof. CSNs never run the BIP30 check, which is only safe to skip below height `1,983,702`. They reject spends of the two historical unspendable leaf hashes.
- **Lock & fork quirks:** `connectBlock`, `disconnectBlock`, and `maybeAcceptBlock` temporarily unlock `chainLock` around synchronous `sendNotification` and re-lock afterward. `ProcessBlockHeader` returns `blockchain.ErrMissingParent` for an orphan header, whereas `ProcessBlock` returns no error for an orphan block and reports it in its second return value.
- **BIP-183 wire framing (`bip183/message.go`):** BIP-183 messages (`uproof`, `uttls` exceed `wire/v2`'s 4 MB cap; BIP324 short IDs 29-36) must route through `bip183.{Read,Write}*`, not `wire/v2` directly.

## Verification Commands

- **Fast loop (no `gcc`, `make`, or `nix` needed):**
  `sh ./scripts/verify.sh fast` or `sh ./scripts/verify.sh fast ./blockchain/...`
- **PR check (`-race`, `golangci-lint`, `gofmt`, auto-uses `nix develop` if needed):**
  `sh ./scripts/verify.sh pr` or `sh ./scripts/verify.sh pr ./blockchain/...`
  Package args scope only the tests. `golangci-lint` and `gofmt` always run
  repo-wide. (`make verify-fast` and `make verify-pr` are aliases inside
  `nix develop`.)
- **Integration tests (spawns real `utreexod` binaries):**
  `GOFLAGS=-buildvcs=false go test -tags=rpctest ./integration/...`
- **Full CI (includes Rust BDK wallet):**
  `make test` (runs `make build-bdk`, `cargo test`, `sh ./goclean.sh`)
- **Searching:** use `git grep` or `rg` (`.ignore` skips `.go/`, `.cargo/`, `.opencode/`, `bdkwallet/bdkgo/`, and logs).

## Git & Commit Habits

- Work in a clean `git worktree` off `origin/main` rather than a dirty root checkout. Pass `GOFLAGS=-buildvcs=false` if `go` reports VCS errors in a worktree.
- Wrap commit messages at 72 columns, prefix subjects with comma-separated package names (matching `git log`), avoid em dashes/semicolons, and omit AI `Co-Authored-By` trailers. Keep PR text plain.
- Do not push branches or open PRs without explicit user approval.
