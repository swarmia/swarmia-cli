# AGENTS.md

This file provides guidance to coding agents working with code in this repository.

## Open source

This is a public, open-source repository. Never include customer names, customer data, internal Swarmia backend details, or other sensitive information in code, comments, tests, docs, commit messages or PR descriptions.

## Commands

The Go version is pinned in `go.mod` only; `mise.toml` reads it from there. Change it in `go.mod`.

- `make build` — build `./swarmia-cli`
- `make test` — run unit tests (`go test ./...`); single test: `go test ./internal/attribution -run TestName`
- `make vet` — `go vet`, including the `e2e`-tagged package
- `make e2e` — end-to-end suite against a real coding agent (slow; see `docs/e2e.md`); `E2E_AGENT=codex`, `copilot` or `cursor` for the others

## Architecture

A Go CLI that hooks into coding agents (Claude Code, Codex, GitHub Copilot, Grok Build), records what the agent writes, works out locally which committed lines came from which session, and — only if a token is configured — sends line ranges and session metadata to Swarmia. No source code leaves the machine.

The pipeline is **capture → attribute → deliver**:

- `cmd/` — CLI commands (`log-hook`, `process`, `report`, `send`, `install`). Agent hooks call `log-hook`, which appends events to a per-user local log; session end triggers a background `process`.
- `internal/` — the logic: event log and snapshots, git matching and attribution, redaction, payload building and delivery.

See `README.md` for design principles (privacy, redaction) and `docs/` for deeper topics.

## Performance

The agent waits for every hook, so keep `log-hook` cheap. For most events it appends to the local log and reads a few small files such as `.git/HEAD`. Don't add `git` processes, network calls or transcript reads to that path. For shell commands that may write, `log-hook` also runs `git status` before and after the command, and `snapshot.Budget` limits the time each side may take. For Grok Build's edit tools and Copilot's `edit`, it copies the file before the call and compares it afterwards. The README's "Never in the way" section lists the measured costs; update it when the hook path changes.

Put heavier work in `process`. It runs detached, but it still uses the developer's machine while they work. A slow run also delays the delivery of a session's last events, because the session-end run waits for the lock. Avoid work that scales with all past transcripts or a repository's whole history: cache results across runs, as attribution does, and stay within the sessions that retention keeps. When work stops early, record that it did, as the snapshot does with `over-budget`, so `report` can show it.
