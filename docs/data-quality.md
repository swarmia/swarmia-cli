# Data quality: known issues

What `report` and the payload get wrong today, and which way each issue skews
the numbers. Found by dogfooding on a large repository where every committed
line was written by an agent, so any line classed `modified` (human-edited) or
left unattributed points at a gap in recording or matching.

The rule we hold to, borrowed from git-ai: **attribution gaps are acceptable;
misattribution is not.** When we can't tell whose lines a change holds, we
record nothing rather than guess.

The numbers involved:

- `ai_lines_generated`: lines the agent wrote that were still there after its
  last edit to each file (the denominator).
- `ai_lines_committed`: of those, how many commits hold `exact` or
  `normalized` (the numerator).
- Per committed line: `exact`, `normalized`, `modified`, or not attributed.

## Recording: shell commands

Lines written by shell commands are found by snapshotting the worktree before
and after each command (see `internal/snapshot`).

### Content restored by git without a trace is credited to the agent

**Skews:** `ai_lines_generated` up, and can credit one session with lines
another session (or a person) wrote.

Lines a command restores from git are excluded when git leaves evidence of
where they came from: HEAD before and after the command, the commits a stopped
rebase, cherry-pick, revert or merge is applying (`REBASE_HEAD` and the like),
and a stash entry the command popped. Some commands restore content and leave
nothing behind:

- `git stash apply` (the entry stays, so the stash ref doesn't move)
- `git cherry-pick --no-commit`, `git checkout <rev> -- <path>`,
  `git restore --source`, `git apply`

Fixing these means parsing the command for the revision it reads from, or
treating any content found in recent commits as not authored. Both have false
negatives; neither is done.

### Lines a shell command wrote are never subtracted

**Skews:** `ai_lines_generated` up, so survival down.

For the agent's own edit tools, lines it wrote and then replaced don't count: the
count is recomputed from the file's content after each edit, or, if the payload
lacks that (as Codex's and Copilot's do), the replaced lines that were the agent's
are taken off. An edit that only deletes lines isn't recorded, so it takes
nothing off.

A replaced line can be someone else's and still equal one of the agent's own, such as
`return nil`. For Grok Build and Copilot's `edit`, the agent's is therefore only taken
off if the file has too few copies left. If it was the agent's own line that was
replaced, the other copy keeps it on the count, for Claude Code too. For Codex and
Copilot's patches the copies aren't known, so the line is always taken off, and the count
can be too low.

For shell commands, the added lines are only ever added
on: a debug line written with `sed` and removed again still counts, and a line
rewritten several times counts once per version.
Fixing it means recomputing the count from the worktree after shell commands
too, which the snapshot already reads.

### Background commands go unrecorded

**Skews:** `ai_lines_generated` and `ai_lines_committed` down.

A shell command the agent runs in the background reports back as soon as it's
started, so the snapshot after it sees none of its changes. The next command's
snapshot treats them as already there, so they're never credited. Typical
case: a slow `pnpm add` that edits `package.json`.

For Copilot, `report` counts these commands as unchecked. Polling a background
shell for completion doesn't trigger another diff: it could credit intervening
human edits to the agent.

### Commands over the time budget, or that fail closed, go unrecorded

**Skews:** both counts down. **Visible:** `report` counts these commands per
session.

Each snapshot gets at most 500 ms. Large changes (a codemod over hundreds of
files, a big checkout) can exceed it. In a worktree where two snapshots in a
row get nowhere in that time (`git status` doesn't finish, as with a stale
index or a repository on a slow mount, or no file is read), commands skip the
snapshot for a minute at first, doubling up to 10 minutes while it stays slow,
or until the worktree's index changes (`snapshot: skipped`). A command that leaves a rebase stopped without naming
the commit it applies (a `break`) is not recorded on purpose (`snapshot:
git-operation`). If the copy of a file from before the command is missing or
couldn't be made, that file's changes are left out (`snapshot: failed`).

### Edits found by comparing the file can include others' lines

**Skews:** `ai_lines_generated` and `ai_lines_committed` up.

Some of Grok Build's edit tools have payloads that don't say what they changed. The
file is then compared with its content from before the call, so new lines that the
developer or another tool saved in the meantime count as the agent's. So they do for
Copilot's `edit` and grok's `search_replace` if the text they replace isn't in the
saved content. Lines that a formatter only reformatted don't count, nor do those the
agent itself only re-indented. See [cursor.md](cursor.md#other-edit-tools).

### Other recording gaps

- **Parallel shell commands and human saves while a command runs** are
  credited to the command: the snapshot can't tell them apart.
- **Files over 1 MB and binary files** are skipped. That's intended for
  lockfiles and bundles, but it also skips large hand-written files.
  A file that was binary before a command and is text after it is skipped too.
- **Events the hooks never see:** a command that resets the agent's settings
  file to a version without the hooks isn't logged, nor is anything after it
  until the hooks are back. Sessions on other machines or in the cloud aren't
  seen either: their commits arrive by `git pull` and stay unattributed, which
  is correct, but the report doesn't say why.
- **Recorded data isn't repaired.** Fixes to recording apply to commands run
  after the upgrade. Sessions already recorded keep what was recorded then,
  e.g. a stopped rebase credited to the session that ran it (fixed in the
  snapshot, still present in older sessions).

## Matching: committed lines

### Reflowed code is classed `modified`

**Skews:** `modified` up (a false claim of human editing), survival down.

The alignment matches one line wrapped into up to four, or up to four joined
into one. A formatter that re-splits a multi-line expression differently (the
agent wrote a call one argument per line; the formatter puts the arguments on
the first line and wraps only the last object) is an m:n reflow, and its lines
come out `modified`. Comparing the concatenated text of a short run of lines on
each side would cover it.

### `modified` rests on similarity

**Skews:** `modified` up.

`modified` means at least half the line's tokens match one of the agent's
lines. That's an inference from similarity, which git-ai refuses to make. In
the dogfooding data, after the reorder fix, every remaining `modified` line was
a formatter artifact or another agent's edit, never a human one. Open question:
keep reporting `modified`, rename it to something weaker ("changed after the
agent"), or report such lines as unknown.

### Renames lose authorship

**Skews:** `ai_lines_committed` down.

Lines moved to a new path (`git mv` and an edit) count only the edit. Lines a
commit only moved aren't "introduced" by it, and the hunks recorded for the old
path aren't matched against the new one.

## Totals across sessions

### The same lines can be credited to two sessions

**Skews:** organization-level totals up, if summed per session.

Within a session each line counts once, however many commits hold it. Across
sessions nothing prevents two sessions from claiming the same committed line,
for example when one session's shell command restores lines another session
wrote (see "Content restored by git without a trace"). A server summing across
sessions should count each (commit, path, line) once.
