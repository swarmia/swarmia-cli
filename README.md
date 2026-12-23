# swarmia-cli

The Swarmia Agent CLI answers a question coding-agent analytics can't: **which
lines of which commits came from an AI coding agent, and from which session?**

It hooks into your coding agent (Claude Code, Codex, GitHub Copilot or
Grok Build, formerly Cursor), records what the agent writes, works out on your
machine which committed lines those edits became, and — once configured —
sends Swarmia line numbers and session metadata.
Never your source code.

> **Status:** early, but end-to-end tested against real Claude Code, Codex and
> Copilot CLI releases. Grok Build support is new: its end-to-end tests haven't run with a real model yet.
> Gemini CLI is planned. Without a token configured, nothing leaves your machine.

## How it works

```
coding agent ──hooks──▶ swarmia-cli log-hook ──▶ local event log
                                                      │  (session end, in the background)
                                                      ▼
                     your git history ──▶ swarmia-cli process ──▶ per-session attribution
                                                      │  (only with a token)
                                                      ▼
                                          Swarmia: line ranges + session metadata
```

1. **Capture.** On every prompt, tool call and session start/end, the agent
   runs `swarmia-cli log-hook`, which appends the event to a log in a per-user
   state directory. Edits made through the agent's edit tools are in the
   events; edits made through shell commands (`sed`, codegen, scripts) are
   found by snapshotting the working tree around each command.
2. **Attribute.** When a session ends, a background `swarmia-cli process` folds
   the log into a compact per-session record and matches the session's edits to
   your commits, line by line: each committed line it introduced is `exact`,
   `normalized` (only a formatter touched it) or `modified` (edited by a human).
3. **Deliver.** If a Swarmia token is configured, changed sessions are sent:
   your git email, line ranges in *pushed* commits, prompts and the agent's
   final replies (redacted, replies stripped of code), tool names, commands
   (stripped of code) and the names of skills the agent loaded, token
   usage, and the app the agent runs in (e.g. Orca, herdr).

`swarmia-cli report` shows all of this locally, at any time.

## Design principles

### Privacy

- **No source code leaves your machine.** Attribution is line numbers in
  pushed commits; where code needs to be shown, Swarmia can read it from your
  Git provider, which it's already connected to. Shell commands are sent with heredoc bodies, inline scripts and
  long quoted strings removed, prompts without the content you pasted into
  them or their code blocks, and the agent's replies without their code blocks. Tool output is never sent.
- **Secrets are redacted** from prompts, replies and commands before sending (provider
  tokens, private keys, passwords in URLs and connection strings, secret-looking
  assignments, random-looking strings), each becoming `[REDACTED:<kind>]`.
- **You're identified by your git email** — the one your commits carry
  (`$GIT_AUTHOR_EMAIL`, else `user.email`), which Swarmia already sees on your
  commits. It's how Swarmia attributes sessions to you, and the only
  identifying detail sent. Without either, sessions are sent without one.
- **Local details are masked:** the repository root becomes `<repo>`, your home
  directory `~`, your user name `<user>`; file paths are repository-relative.
- **You can withhold your prompts** (`SWARMIA_PROMPTS=0`), and the agent's
  replies with them, whatever the team's configuration says. Only their
  timing is then sent.
- **Nothing is sent without a token**, and only pushed commits are ever sent.
  Local state lives outside your repositories, readable only by you.

Prompts can still contain code outside code blocks that the agent doesn't mark
as pasted; redaction can't tell.

### Never in the way

The agent waits for each hook before it continues, so every millisecond a hook
takes is a millisecond added to your session. swarmia-cli treats hook latency
as a budget:

| Hook | Typical cost |
|---|---|
| Prompts, edits, reads and other tool calls | ~5–7 ms per event: an append to a local file, a read of `.git/HEAD`, of a few environment variables and, for tool calls, of the `.swarmia.json` files that apply, with no `git` process |
| Shell commands (Bash) | read-only ones (`grep`, `cat`, `sed -n`, `git log`, …): like other tool calls; the rest: one `git status` before and after, for the snapshot: ~35 ms per command in a small repository, ~140 ms in a 14k-file one, at most 500 ms per side, or ~7 ms while a worktree is skipped because its snapshots got nowhere in that time (see below) |
| Session end, and a turn end at most every 15 minutes (in the Grok Build desktop app, any turn end) | starts the background run and returns immediately |

- Anything heavier — folding the log, matching edits to commits, delivery,
  deleting old snapshots — runs in a detached background process after a turn or
  the session ends, never while the agent waits.
- Hooks are passive: they always exit 0 and never print to the agent, so a
  failure can't block or derail a tool call. A failure is written to the
  state directory's `errors.log` instead; the hook only opens that file when
  something failed.
- GitHub Copilot and Grok Build run a repository's Claude Code hooks as well as
  their own, so their hooks also take a receipt per event, a small file and its
  lock, and an event delivered to both is logged once.
- Grok Build's edit tools and Copilot's `edit` don't always say which lines they
  changed, so their hooks also save the file's content before and compare it after. For a
  1,000-line file that takes under 1 ms each, or ~2 ms after a call that changes
  every line; for one close to the 1 MB limit, 7–13 ms, or up to ~25 ms after a call that
  changes every line.
- A user-scope hook first reads the project's hook settings, to stand down if
  the project runs swarmia-cli itself. If those run it from `$PATH`, it also
  looks it up there once: ~10–30 µs.
- Concurrent hooks are serialized with file locks; nothing is written into your
  repository, git config or git hooks.
- Delivery failures back off and retry; nothing is lost while the network or
  Swarmia is unavailable.

Numbers are from a MacBook (Apple Silicon); `git status` cost grows with the
size of the repository's working tree.

### Accurate, and honest about what it doesn't know

- Matching runs locally, where both the agent's exact output and your committed
  files are available. It survives formatters, line wrapping, small human
  edits, moved code, amends, squashes and rebases.
- A commit is only credited with lines **it introduced**, so later commits
  that carry the agent's lines along get nothing.
- Lines the CLI can't attribute are **unknown, not human**: a person may have
  written them — or an agent session that wasn't recorded.

### Tested against reality

- **Unit and golden tests**, including cases recorded from real agent sessions.
- **Two fuzzers** that track every line's true origin: one for the matcher
  (human edits, formatter runs, moved code), one for the whole pipeline in real
  git repositories (partial commits, amends, squashes, rebases onto a
  teammate's commits). CI enforces minimum precision and recall.
- **An end-to-end suite** ([docs/e2e.md](docs/e2e.md)) that runs real Claude
  Code, Codex, Copilot CLI and `grok` CLI releases (each on two release channels)
  nightly on an open-source TypeScript repository: the agent writes code, a script formats, tweaks, commits, rebases, squashes and
  pushes, and the suite checks capture, attribution, token usage and payload
  privacy against an independent oracle.

## Using it

### 1. Install the binary

As a devDependency of the repository, so everyone working in it gets the same
version:

```sh
pnpm add -D @swarmia/cli      # or: npm install -D @swarmia/cli
```

Where there's no binary package for the system (an unsupported architecture,
or optional dependencies omitted), the hooks do nothing, so they don't get in
the way of teammates there. This needs a POSIX shell to run the hooks: on
native Windows, agents that run hooks in `cmd.exe` or PowerShell still report
them as failing.

Without npm, commit a launcher instead: `swarmia-cli install --launcher`
(run with swarmia-cli installed as below) writes `.swarmia/swarmia-cli`, a
short script that runs that swarmia-cli version, and points the project hooks
at it.

```sh
swarmia-cli install --launcher
git add .swarmia/swarmia-cli .claude/settings.json .codex/hooks.json
```

On first use, the launcher downloads its version from the GitHub release into
`~/.cache/swarmia/cli` and checks it against the checksums it holds. Hooks
don't wait for that: they start the download in the background and do nothing
until it's done. To upgrade, `.swarmia/swarmia-cli install --launcher
--launcher-version <version>`. To download from a mirror of the releases, set
`SWARMIA_CLI_DOWNLOAD_URL`; curl and wget use your proxy settings.

Or for yourself, from a [GitHub
release](https://github.com/swarmia/swarmia-cli/releases): download the
tarball for your platform (`darwin-arm64`, `darwin-x64`, `linux-arm64` or
`linux-x64`) and `SHA256SUMS`, then

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS    # or: sha256sum -c --ignore-missing
tar xzf swarmia-cli_*.tar.gz swarmia-cli
mv swarmia-cli ~/.local/bin/                     # or anywhere on your $PATH
```

Keep it at that path: `local` and `user` hooks point at the binary by absolute
path (see below), so upgrade by replacing the file in place.

Or with [mise](https://mise.jdx.dev), which installs from the same releases:

```sh
mise use -g github:swarmia/swarmia-cli     # for yourself
mise use github:swarmia/swarmia-cli@0.3.3  # pinned in the repository's mise.toml
```

Project hooks then find `swarmia-cli` on `$PATH`, so every developer needs
mise activated in the shell they start their coding agent from; for anyone
without it, the hooks do nothing.

macOS and Linux are supported, on arm64 and x64. To build from source:
`git clone https://github.com/swarmia/swarmia-cli && cd swarmia-cli && make
build` (Go 1.26+).

Then run it as `pnpm exec swarmia-cli` (or `npx swarmia-cli`) if it's a
devDependency, or as `swarmia-cli`.

### 2. Install the hooks

`swarmia-cli install` adds its hooks to the coding agents configured in a
repository (Claude Code: a `.claude` directory; Codex: a `.codex` directory;
GitHub Copilot: `.github/hooks`, `.github/copilot` or
`.github/copilot-instructions.md`). Pick a **scope**:

| Scope | Claude Code | Codex | GitHub Copilot | Use it when |
|---|---|---|---|---|
| `project` (default) | `.claude/settings.json` (committed) | `.codex/hooks.json` (committed) | `.github/hooks/swarmia.json` (committed) | the whole team should be tracked in this repository |
| `local` | `.claude/settings.local.json` (gitignored) | — (Codex has no such file) | `.github/copilot/settings.local.json` (gitignore it) | you want it for yourself in one repository |
| `user` | `~/.claude/settings.json` | `~/.codex/hooks.json` | `~/.copilot/hooks/swarmia.json` | you want it in every repository on this machine |

```sh
swarmia-cli install                              # project scope, in the current repository
swarmia-cli install --scope local                # just you, here
swarmia-cli install --scope local --dir ../app   # just you, in another repository
swarmia-cli install --dry-run                    # preview
swarmia-cli install --trust                      # also trust the Codex hooks for yourself
```

Things to know:

- **`project`** hooks reference the CLI the way the repository provides it: a
  `swarmia-cli` binary at the repository root (development), its launcher
  (`.swarmia/swarmia-cli`), the npm devDependency's launcher
  (`node_modules/@swarmia/cli/bin/swarmia-cli`), or one on `$PATH`. Until the
  repository's one exists — in a fresh clone or worktree, before `make build`
  or `pnpm install` — the hooks quietly do nothing. So do hooks that find it
  on `$PATH`, for teammates who don't have it there; `install` warns about
  those.
- **`local`** and **`user`** hooks point at the binary that ran `install`, by
  absolute path — rebuilding it updates them. Installed by a package manager
  that keeps each version in its own directory, they point at its link to the
  current version instead (mise's `latest`, Homebrew's `bin/`), and run from
  the repository's npm devDependency (`pnpm exec swarmia-cli install --scope
  local`) or launcher (`.swarmia/swarmia-cli install --scope local`), at that
  launcher, so upgrading doesn't break them.
- **`local`** settings live in one checkout: new git worktrees don't get them,
  so run `install --scope local --dir <worktree>` there too.
- **`user`** scope captures every repository you open a coding agent in,
  personal projects included. That stays local unless a token applies there —
  but a token in your *user* config applies everywhere, and Swarmia only drops
  repositories outside your organization after they've been sent. Prefer
  `project` or `local` scope for work repositories.
- `install` is idempotent, keeps your other settings and hooks — and their
  order and formatting, so the diff shows only what it changed — and warns if a
  repository would end up with hooks in both of its settings files (every
  event would be logged twice).

Then activate them:

- **Claude Code:** reload hooks with `/hooks`, or start a new session.
- **Codex** runs a hook only once *you* have trusted it — each developer, for
  project hooks too — and skips the others silently. Run `/hooks` in Codex and
  approve swarmia-cli's six hooks, or let `swarmia-cli install --trust` record
  that approval in your `~/.codex/config.toml` (it adds trust entries for
  swarmia-cli's hooks and leaves the rest of the file as it was). Codex also
  reads a project's `.codex/` only once you've trusted the project folder,
  which it asks about the first time. `swarmia-cli config` warns about hooks
  Codex won't run. Changing a hook's command (say, reinstalling with another
  binary, or an `install` that reports updated hooks) needs trusting again:
  for project hooks, by everyone; until then, Codex skips them silently.
- **GitHub Copilot** (Copilot CLI, and VS Code and the GitHub Copilot app,
  which run the same agent and hooks) runs a repository's hooks once you've
  trusted its folder; start a new session. Copilot also runs a repository's
  Claude Code hooks, so a repository with only those already captures Copilot
  sessions, as Copilot's; with both installed, events are logged once. See
  [docs/copilot.md](docs/copilot.md) for what is and isn't covered.
- **Grok Build** (formerly Cursor; its desktop app and the `grok` CLI) has no
  hooks of its own to install: it runs a repository's Claude Code hooks, and its
  sessions are logged as Grok Build's. Create a `.claude` directory if the
  repository has none, so that `install` adds them. In the CLI, trust the folder
  with `/hooks-trust`. See [docs/cursor.md](docs/cursor.md) for what is and isn't
  covered.

### 3. See what it captured

```sh
swarmia-cli report                 # the 5 most recent sessions
swarmia-cli report --limit 0       # all of them
swarmia-cli report --json          # exactly what would be sent
```

```
Session 7999d991  claude-opus-4-8  2026-10-06 16:43 → 17:00
  2 prompt(s), 2 response(s), 10 edit(s) (3 via shell), 1698 AI line(s) at session end
  277 model call(s): 100.3M input tokens (98% cache reads), 408k output
  59e69c6  pushed  Add line-level matcher for attributing agent edits to commi…
      internal/attribution/align.go                 339 line(s)  (318 exact, 2 normalized, 19 modified)
      internal/attribution/normalize.go              77 line(s)
  960 of 1698 AI line(s) committed unchanged or reformatted (56%)
```

### 4. Send to Swarmia

Configure a token (from Swarmia; it looks like `swm_cli_…`). It is
**write-only** — it can submit sessions for its organization and nothing else —
so a team can commit it in `.swarmia.json` at the repository root. If you keep
many repositories in one directory, a `.swarmia.json` in that directory applies
to every repository below it that doesn't have its own. Or keep it in
`~/.config/swarmia/config.json`, which applies everywhere:

```json
{ "token": "swm_cli_…" }
```

Settings can also come from the environment: `SWARMIA_TOKEN`,
`SWARMIA_ENDPOINT` (default `https://hook.swarmia.com/cli`), and
`SWARMIA_PROMPTS=0` to withhold your prompts and the agent's replies. The environment wins over your
user file, which wins over the repository's, which wins over a directory's.
A session is sent whole with the settings where the agent was started, even if
it worked in other repositories too. An `endpoint` in a repository's or
directory's file is only used with a token from that same file, so a
repository you cloned can't send your token elsewhere. Check what applies:

```sh
swarmia-cli config
```

From then on, sessions are sent in the background when they end, and again
when they change (for instance when you push a commit). `swarmia-cli send`
sends right away; `send --dry-run` shows how many would go. `send --all`
sends every session stored for the repository again, even ones that haven't
changed. You don't normally need it, but Swarmia support may ask you to run it.

### Commands

| Command | What it does |
|---|---|
| `install` | add hooks to the coding agents in a repository (`--trust`: trust them in Codex; `--launcher`: write a launcher to commit) |
| `report` | show recent sessions and the committed lines they produced |
| `config` | show the effective configuration and where it comes from; warn about untrusted Codex hooks |
| `send` | send changed sessions to Swarmia now (`--all`: every stored session; `--dry-run`: only count them) |
| `process` | fold the event log and attribute sessions (runs automatically) |
| `state-dir` | print where this repository's local state lives |
| `log-hook` | the hook itself; agents call it |
| `version` | print version and build information |

## Troubleshooting

### Why aren't my sessions being delivered?

Ensure your firewall allows outbound connections to the backend endpoint
(default: `https://hook.swarmia.com/cli`, TCP `hook.swarmia.com:443`). Run
`swarmia-cli config` to check your configured endpoint.

Sessions that were sent with a wrong token aren't sent again on their own.
After fixing the token, run `swarmia-cli send --all` in each repository where
you started agents with the wrong one. Sessions started outside a repository
are stored by directory, so run it in those directories too.

### Where do I see what failed?

Hooks and background runs have nowhere to print errors, so swarmia-cli writes
what fails to `errors.log` in the state directory (`swarmia-cli state-dir`).
That includes failed deliveries, recovered panics with their stack, session
files that couldn't be read, and runtime crashes of background runs. A
failure that repeats is logged once a day, and each kind of failure at most
five times a day. `report` says when the last 7 days have logged errors; it
doesn't count runtime crashes, which have no timestamp. The file stays on your machine and is capped at 1 MB; the
oldest entries are dropped first. Paths in the state directory are written
relative to it, but entries can still name other local paths and
network hosts, so check the file before sharing it.

## Internals

### Capture: `log-hook`

Each hook payload is appended to `events.jsonl` in the repository's state
directory, one record per line, with a timestamp and the repository's position
— worktree root, HEAD commit and branch, read from `.git` files without
spawning git:

```json
{"logged_at":"2026-07-10T19:02:37Z","git":{"root":"/src/app","head":"ec37b5d…","branch":"main"},"event":{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"npm test"}}}
```

Hooks call `log-hook --agent codex` for Codex (Claude Code is the default),
and the agent is recorded with each event. Codex runs hooks in the session's
working directory and passes no project directory, so its project hooks walk
up to the repository's `swarmia-cli` in `sh` (well under a millisecond; `git
rev-parse` would cost ~10 ms per hook). Codex edits files with `apply_patch`;
each patch chunk's lines before and after are diffed like an Edit tool's old
and new strings. Its `SessionEnd` hook gets at most 3 seconds, which is
enough: the processing it triggers runs detached.

Copilot's hooks call `log-hook --agent copilot`. Configured under Claude
Code's event names, they send Claude-shaped payloads; what differs (edit
inputs, subagents, background shells, the turn's reply) is in
[docs/copilot.md](docs/copilot.md). Copilot also runs a repository's Claude
Code hooks: `log-hook` recognizes its payloads there and logs them as
Copilot's, deduplicating events delivered by more than one hook.

Grok Build runs them too, with payloads of its own that differ between its
desktop app and the `grok` CLI. `log-hook` logs them as agent `cursor`; how
they are read is in [docs/cursor.md](docs/cursor.md).

Around each Bash call, `log-hook` snapshots the worktree's dirty files before
the command and, when it finishes (`PostToolUse` or `PostToolUseFailure`),
diffs what changed and stores it as `changes` on that record. Only lines the
command *authored* count: a line's normalized text must occur more often
afterwards than in the file before the command or in HEAD, which excludes
formatter runs over human code and content restored by git (`stash`,
`checkout`, `pull`). When a rebase, cherry-pick, revert or merge stops part
way, the commits it's applying (`REBASE_HEAD` and the like) and the conflict
markers count as references too, and so does a stash entry the command popped.
If the command leaves such an operation stopped without naming the commit it
applies (a rebase at a `break`), nothing is recorded: the record is marked
`snapshot: git-operation`. Files over 1 MB and binary files are skipped; human
edits saved while a command runs are indistinguishable from the command's.

Commands that can only read (`grep`, `cat`, `sed -n 1,80p`, `git log`,
`gh pr view`, …, recognized conservatively: no redirections to files, command
substitution or unknown programs) aren't snapshotted. Each snapshot gets at
most 500 ms; past that the command's edits go unrecorded, its record is marked
`snapshot: over-budget`, and `report` counts such commands per session. A
snapshot that runs out of time keeps the file contents it stored, so the next
one gets further. When two in a row get nowhere (`git status` doesn't finish,
or no file is read), later commands skip that worktree for a minute, or until
its index changes, and are marked `snapshot: skipped`, which `report` counts
too. If the next snapshot after a skip gets nowhere again, the next skip is
twice as long, up to 10 minutes. A stale index is the usual cause: after
files are copied or touched, `git status` re-reads all of them until a command
that may write the index, such as your own `git status`, refreshes it.

Grok Build's edit tools and Copilot's `edit` get a snapshot of the one file they
edit, with the same size limit, as their payloads may not say which whole lines
they replaced. If the file's earlier content isn't known, the edit is read from its
payload alone. A Grok Build payload doesn't always have enough for that, and then
the record is marked `snapshot: no-original`, which `report` counts.

The log file is `--file`, else `$SWARMIA_LOG_FILE`, else the state directory's
`events.jsonl`. Appends are serialized with a file lock. User-scope hooks run
`log-hook --skip-if-project-hooks`. For Claude Code and Codex they stand down
when the project has its own matching hooks; for Copilot and Grok Build the
first hook to record the event wins, regardless of scope.

### State directory

Local state lives outside the repository, so it never shows up in `git status`
and survives `git clean -fdx`. One directory per repository, keyed by its git
common dir, so all worktrees of a clone share it:

| OS | Location |
|---|---|
| macOS | `~/Library/Application Support/swarmia/repos/<id>/` |
| Linux | `$XDG_STATE_HOME/swarmia/repos/<id>/` (default `~/.local/state/…`) |

It holds `events.jsonl`, `sessions/` (one JSON record per session),
`snapshots/` (for shell commands, and Grok Build's and Copilot's edits), `errors.log` (what failed; see
Troubleshooting) and `repo.json` (which repository it is).
Around a shell command, `log-hook` copies the text files that differ from
`HEAD`, up to 1 MB each, to `snapshots/`, and before a Grok Build or Copilot edit the
file it edits, even one that git ignores, such as `.env`. If the edit was denied, its
copy stays until a background run a day or more later. These copies are never sent. Each background run deletes the
copies over 10 minutes old that nothing needs any more, so those of a
repository's last session stay until an agent works there again.
Files are owner-only (`0600`). A session file that can't be parsed is renamed
to `<session>.corrupt`, which keeps the file's contents for 30 days. Override
the base with `$SWARMIA_STATE_DIR`; `swarmia-cli state-dir` prints it.

Worktrees can have different swarmia-cli versions sharing this state, so
event records and session files carry a `format` version. A version leaves
what a newer one wrote, in a format it doesn't know, alone: such sessions,
and their records in the log, wait for a newer version to process them.

### Processing: `process`

- **Fold:** the raw log becomes one compact record per session — prompts, tool
  calls, edit hunks and the lines each edit replaced, without the whole-file
  payloads (~6× smaller) — and the log is emptied. Identical records logged
  twice fold once.
- **Usage:** token counts are read incrementally from the agent's transcript
  (usage fields only), counting each API response once. Codex records running
  totals, so each response is the difference between consecutive ones.
  Copilot records each request's usage in its session's `events.jsonl`, and the
  `grok` CLI each turn's in its session's `usage.json`. The Grok Build desktop
  app's hooks report each turn's.
- **Attribute:** see below. Results are cached per session and recomputed only
  when its edits or candidate commits change.
- **Prune:** sessions inactive for 30 days are deleted.
- **Deliver**, if a token is configured.

It runs detached from `log-hook` at session end, when the log passes 8 MB (at
most every 5 minutes), and at the end of a turn at most every 15 minutes (so a
session that never ends, as in a container that is killed, still delivers), and
before `report`. A lock keeps it to one run at a time: the run at session end
waits for one in progress, since that one may have read the log before the
session's last events, and the others skip.

The Grok Build desktop app doesn't report that a session ended. After a turn
there, one background process does the run, waiting first until 15 minutes have
passed since the last one, so the session's last turns are delivered even if
nobody uses an agent again. If Swarmia can't be
reached, it tries up to four more times, 15 minutes apart. After that, the next
run delivers them.

Every run, whether it delivers or not, notes the repository and the prompt setting of
each worktree a session worked in, and the session keeps them as they were the last
time a run saw the worktree. So it is still sent in full, and
withheld prompts stay withheld, once a worktree is removed. If the one it was started
in is removed before any run saw it, its prompts are withheld. The hooks also note when
the `.swarmia.json` of a worktree the agent works in, or of a directory above it,
withholds prompts, in case the worktree is removed before a run. Once prompts are withheld
because of a file in a worktree, deleting that file doesn't share those of existing
sessions; setting `"prompts": true` in it does.

If a worktree is removed, commits made there after the last run that saw it are lost. If no
run saw it, so are most agents' edits there.

If a step panics on a session, the step is skipped for that session, which is
marked with a fixed code for the step (`panic_fold`, `panic_usage`,
`panic_attribute` or `panic_payload`). The other sessions go through. If a
record panics while folding, its session stays as it was and all of the
session's new records stay in the log. A session whose payload can't be built
isn't delivered. Every run tries the failed steps again. A panic while listing a
repository's commits marks every session that edited in it.

### Attribution

- **Candidate commits:** non-merge commits reachable from any ref, made after
  the session's edits, touching an edited file, and yours — authored with your
  `user.email`, or created on this machine according to your worktrees'
  reflogs (other emails, rebase picks, cherry-picks). Amended or rebased-away
  commits are unreachable, so they drop out and their replacements are matched.
- **Matching:** each edit hunk is located in the committed file with a
  line-level local alignment; matching lines are classed `exact`, `normalized`
  (equal once whitespace, quotes, trailing commas and line wrapping are
  ignored) or `modified` (at least half the tokens shared). A `modified` match
  against a line the edit itself replaced is dropped: that commit holds the
  pre-edit version. The alignment keeps lines in order, so after it, lines a
  formatter reordered (sorted imports) are fixed up on exact text alone: a
  `modified` or unmatched line equal to one of the hunk's added lines is
  credited to it, and a `modified` one equal to a context line is dropped.
- **Introduced lines only:** a commit is credited only with lines it added
  relative to its parent.
- **Matcher version** (`internal/attribution.Version`) travels with every
  result so results from a version later found wrong can be discounted.

Not yet covered: code moved to another file (renames).

### Delivery

Each changed session's full payload — exactly `report --json` — goes in a
gzipped `POST <endpoint>/sessions` with the token as a bearer token; the
server keeps the latest version per session. Sessions are resent when their
payload changes, at most every 15 minutes while still running; `send --all`
resends every stored session at once. The endpoint
answers per session (`accepted` = queued, or `rejected` with a reason that
`report` shows); failures back off exponentially, honouring `Retry-After`, and
for six hours on an unusable token. Swarmia can also ask a version to
upgrade: `config`, `report` and `send` show its message, and a version it no
longer accepts stops sending until it's upgraded. swarmia-cli never updates
itself or checks for updates. The contract is
[docs/ingest-api.md](docs/ingest-api.md).

## Development

The Go version is pinned in `go.mod`. With [mise](https://mise.jdx.dev),
`mise install` provides it (see `mise.toml`); without it, `go` downloads the
pinned toolchain itself.

```sh
make build         # compile ./swarmia-cli
make test          # unit tests, golden cases and fuzzers (with CI thresholds)
make vet           # go vet (including the e2e package)
make fmt           # gofmt -w
make e2e           # end-to-end with a real Claude Code release (docs/e2e.md)
make e2e E2E_AGENT=codex   # ... or Codex
make e2e E2E_AGENT=copilot # ... or Copilot CLI
make e2e E2E_AGENT=cursor  # ... or Grok Build's CLI
make npm-pack VERSION=1.2.3   # build the npm packages into dist/npm
make npm-smoke-test VERSION=1.2.3   # ... and install them with npm and pnpm
```

This repository runs its own hooks from `.claude/settings.json`, which invokes
`${CLAUDE_PROJECT_DIR}/swarmia-cli` — run `make build` before starting Claude
Code here, then watch events with `tail -f "$(./swarmia-cli state-dir)/events.jsonl"`.

Exploring attribution quality beyond the CI settings:

```sh
go test ./internal/attribution -run TestAttributionFuzzer -v -fuzz.trials=5000 -fuzz.maxops=60
go test ./internal/report -run TestPipelineFuzzer -v -pfuzz.trials=100 -pfuzz.steps=30
go test ./internal/attribution -run '^$' -fuzz FuzzMatchHunk -fuzztime 1m   # invariants
```

Design notes and plans: [docs/roadmap.md](docs/roadmap.md).

### Layout

```
main.go            entrypoint → cmd.Execute()
cmd/               the commands (cobra): install, log-hook, process, report,
                   config, send, state-dir, version; detached background runs
internal/
  events/          the local event log format
  gitrepo/         finds the repository and reads HEAD and reflogs without spawning git
  snapshot/        what shell commands, and Grok Build's and Copilot's edits, changed
  attribution/     matching agent edits to committed files (golden cases in testdata/)
  report/          folding the log into sessions; attributing them to commits
  errlog/          the local error log
  usage/           token usage from agent transcripts (Claude Code), rollouts (Codex) and
                   session events (Copilot)
  codex/           Codex's hooks files and hook trust
  jsonedit/        rewriting edited settings files without reformatting them
  config/          layered configuration
  redact/          secret redaction and code stripping
  payload/         what delivery sends, with the privacy rules applied
  deliver/         sending to the ingest endpoint
  fslock/          cross-process file locks
e2e/               the end-to-end suite (build tag e2e)
npm/               the npm packages (launcher + one binary package per platform)
docs/              roadmap, ingest API, end-to-end suite
```

### npm packaging

`@swarmia/cli` follows the esbuild model: a small launcher (`npm/cli/bin`) plus
one binary-only package per platform under `optionalDependencies`, so npm and
pnpm install only the host's binary. The launcher is POSIX `sh` that forks
nothing on its common path — it adds ~6 ms per hook, where starting Node added
~85 ms — and project-scope hooks call it directly rather than through
`node_modules/.bin`, whose pnpm shim forks several processes of its own. The
packages in `npm/` carry a placeholder version; a release stamps its tag's.
Releasing: [RELEASING.md](RELEASING.md). Windows builds compile but aren't
packaged or tested yet.

## License

MIT. See [LICENSE](LICENSE).
