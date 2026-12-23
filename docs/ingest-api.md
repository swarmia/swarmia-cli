# Swarmia Agent CLI — Ingest API (v1)

This is the contract between `swarmia-cli` (the client, this repository) and
Swarmia's ingest endpoint. It describes exactly what the client sends, and what
it expects back.

**Processing is asynchronous.** The endpoint checks each request's shape,
queues every session for processing, and answers with a result per session.
Resolving the token to an organization, checking the repository and storing the
data happen afterwards. So `accepted` means *queued*: the client learns about
shape problems (`rejected`), but not about sessions Swarmia later drops (for
example, because the repository isn't connected to the token's organization).

- **Base URL:** `https://hook.swarmia.com/cli` (clients can override it with the
  `endpoint` setting, e.g. to test against a local server).
- **One endpoint:** `POST /sessions` → `https://hook.swarmia.com/cli/sessions`.
- **Schema version:** `1` (in the request body).

## What the data is

A coding agent (Claude Code, Codex, GitHub Copilot and Grok Build today; Gemini
CLI later) works in one or more of a developer's git repositories: it may be started
inside a repository, edit a sibling one, or be started in a directory holding
many. The CLI records the session locally, works out on the developer's machine
which lines of which commits came from the agent, and sends Swarmia one
**session payload** per agent session (except empty ones — no turns, tool
calls or usage — which an agent leaves behind when it replaces a session as
soon as it started it, or is quit right away):

- session metadata: agent, the app the agent runs in, model, start/end time,
  whether it has ended;
- the **repositories** the session worked in;
- the session's **turns**: when each prompt was submitted and when the agent
  finished working on it, with the developer's prompt and the agent's final
  reply (secrets redacted, code blocks stripped from replies; the text is
  withheld if the developer or repository opted out, the timing never is);
- the **tool calls** the agent made: tool name, the repository and the file path
  within it, shell commands with code stripped and secrets redacted, and the
  name of a skill the agent loaded (never its arguments);
- **line attribution**: for each *pushed* commit that contains lines the agent
  wrote, which line ranges of which files, classified as `exact`, `normalized`
  or `modified`;
- two counts per repository: how many lines the agent wrote, and how many of
  them landed in pushed commits unchanged or only reformatted;
- **token usage** per model, read from the agent's transcript (no cost: the
  server prices it).

**No source code is sent.** Attribution is line numbers only. Tool output
(file contents, command output) is never included. Shell commands lose heredoc
bodies, inline interpreter scripts and long quoted strings. The agent's replies
lose fenced code blocks and long inline code. Prompts lose content the agent
marks as pasted and fenced code blocks. The one exception the client can't
prevent: a prompt may still contain code outside a code block that the agent
didn't mark as pasted (and a reply may still quote a
short snippet inline).

## Delivery semantics (read this first)

- **Full replacement, not deltas.** Every send of a session carries its complete
  current payload. The server keeps the **latest version per session** (upsert)
  and replaces the previous one wholesale.
- **The same session is sent many times.** It is resent whenever its payload
  changes: the session continued, a commit containing its lines was pushed, a
  commit was rebased/amended and re-attributed, or a new matcher re-attributed
  it (`matcher_version` changes). A new `cli_version` alone doesn't count as a
  change, so an upgrade doesn't resend every stored session. Expect a session
  to arrive a
  handful of times over hours or days; most sessions are first sent when they
  end and again when their commits are pushed. While a session is running it is
  resent at most every 15 minutes.
- **Retries may duplicate.** If a request times out after the server processed
  it, the client sends the same payload again. Upserts make this harmless.
- **Ordering.** Use the request's `sent_at` to drop stale writes: if the stored
  version of a session came from a request with a later `sent_at`, ignore the
  incoming one (still answer `accepted`).
- **Batching.** One request carries 1–25 sessions and at most ~4 MB of JSON
  before compression. Sessions in a batch are independent: the server answers
  for each one separately and never fails the batch as a whole because of one
  session.
- **A session can span repositories.** One payload carries the whole session;
  `repos` lists the repositories it worked in, and each tool call and commit
  says which one it belongs to. The session's identity doesn't depend on its
  repositories: `repos` only grows as the session continues, and every send
  lists all of them.
- **One organization per session.** A developer reports to one organization:
  the whole session is sent with the token configured where the agent was
  started, whatever the repositories it worked in are configured with. A
  session is never split between tokens, so its prompts and usage are sent
  once. Prompts are withheld if that configuration or any repository the
  session worked in opts out.
- **Partly connected sessions.** The server keeps a session if at least one of
  its `repos` is connected to the token's organization, and discards whatever
  belongs to the others (their entries in `repos`, `commits` and the `repo`
  and `file` of their tool calls).

## Request

```
POST /cli/sessions HTTP/1.1
Host: hook.swarmia.com
Authorization: Bearer <token>
Content-Type: application/json
Content-Encoding: gzip
User-Agent: swarmia-cli/<cli version>

<gzip-compressed JSON body>
```

The body is always gzip-compressed. The server must decompress it (and should
cap the decompressed size, see Limits).

### Body

```json
{
  "schema_version": 1,
  "cli_version": "0.4.0",
  "sent_at": "2026-10-06T21:59:12Z",
  "sessions": [ <SessionPayload>, ... ]
}
```

| Field | Type | Description |
|---|---|---|
| `schema_version` | integer | Always `1` for this version of the contract. |
| `cli_version` | string | The client's version (e.g. `0.4.0`, or a git describe string like `5141f98-dirty` for development builds). |
| `sent_at` | string, RFC 3339 UTC | When the client built this request. Use it to order versions of a session. |
| `sessions` | array of SessionPayload, 1–25 items | The sessions in this batch. |

### SessionPayload

```json
{
  "session_id": "7999d991-42b2-47e9-932e-224855021364",
  "agent": "claude-code",
  "agent_wrapper": "herdr",
  "model": "claude-opus-4-8[1m]",
  "matcher_version": "0.1.0",
  "cli_version": "0.4.0",
  "author_email": "dev@acme.com",
  "started_at": "2026-10-06T20:43:00Z",
  "ended_at": "2026-10-06T21:41:57Z",
  "ended": true,
  "last_activity_at": "2026-10-06T20:49:40Z",
  "turns": [
    {
      "started_at": "2026-10-06T20:43:12Z",
      "ended_at": "2026-10-06T20:49:40Z",
      "prompt": "Add retries to the webhook sender. The test key is [REDACTED:stripe-key].",
      "response": "Added exponential backoff to `sendWebhook`:\n\n[ts code omitted: 18 lines]\n\nThe tests in `sender.test.ts` pass."
    }
  ],
  "prompts_withheld": false,
  "tools": [
    { "at": "2026-10-06T20:44:01Z", "name": "Read", "repo": "github.com/acme/app", "file": "src/webhooks/sender.ts", "status": "ok" },
    { "at": "2026-10-06T20:45:30Z", "name": "Edit", "repo": "github.com/acme/app", "file": "src/webhooks/sender.ts", "status": "ok" },
    { "at": "2026-10-06T20:46:10Z", "name": "Bash", "repo": "github.com/acme/app", "command": "cat > src/webhooks/retry.ts <<'EOF'\n[24 lines omitted]\nEOF", "status": "ok" },
    { "at": "2026-10-06T20:46:55Z", "name": "Bash", "repo": "github.com/acme/app", "command": "pnpm test src/webhooks", "status": "failed", "exit_code": 1 },
    { "at": "2026-10-06T20:47:20Z", "name": "Skill", "repo": "github.com/acme/app", "skill": "db-migration", "status": "ok" },
    { "at": "2026-10-06T20:48:02Z", "name": "Edit", "repo": "github.com/acme/common", "file": "lib/http.ts", "status": "ok" }
  ],
  "commits": [
    {
      "repo": "github.com/acme/app",
      "sha": "59e69c61608f8b15237770925b6daafd7496f7eb",
      "path": "src/webhooks/sender.ts",
      "lines": [
        { "start": 40, "end": 58, "class": "exact" },
        { "start": 59, "end": 61, "class": "modified" },
        { "start": 62, "end": 72, "class": "normalized" }
      ]
    },
    {
      "repo": "github.com/acme/app",
      "sha": "59e69c61608f8b15237770925b6daafd7496f7eb",
      "path": "src/webhooks/retry.ts",
      "lines": [ { "start": 1, "end": 24, "class": "exact" } ]
    }
  ],
  "repos": [
    { "repo": "github.com/acme/app", "ai_lines_generated": 61, "ai_lines_committed": 54 },
    { "repo": "github.com/acme/common", "ai_lines_generated": 3, "ai_lines_committed": 0 }
  ],
  "usage": [
    {
      "model": "claude-opus-4-8", "speed": "standard",
      "requests": 277, "input_tokens": 554, "output_tokens": 408901,
      "cache_read_input_tokens": 99049271,
      "cache_creation_5m_input_tokens": 0, "cache_creation_1h_input_tokens": 1246914
    },
    {
      "model": "claude-fable-5-1", "speed": "standard", "subagent": true,
      "requests": 12, "input_tokens": 40, "output_tokens": 9120,
      "cache_read_input_tokens": 310442,
      "cache_creation_5m_input_tokens": 0, "cache_creation_1h_input_tokens": 28110,
      "web_fetch_requests": 2
    }
  ]
}
```

| Field | Type | Description |
|---|---|---|
| `session_id` | string | The agent's session id (a UUID for Claude Code and Codex). Unique per agent session; together with the organization (from the token) it identifies the session. Treat it as opaque. |
| `agent` | string | Which coding agent: `claude-code`, `codex`, `copilot` (GitHub Copilot's agent, in Copilot CLI, VS Code or the GitHub Copilot app) or `cursor` (Grok Build, formerly Cursor: its desktop app and the `grok` CLI). A Grok Build session that swarmia-cli 0.4.0 or older sent first keeps the name `claude-code`. Future values: `gemini-cli`. Accept unknown values. |
| `agent_wrapper` | string, optional | The app the agent runs in, e.g. `herdr`, `conductor`, `orca` or `paseo`. A best guess from inherited environment variables, so it can outlive the app, e.g. in a `tmux` server started in a herdr pane. Accept unknown values. The agent vendor's own apps, such as Claude Desktop, are not wrappers. The first one seen in the session. A wrapper started inside another can show as the outer one. Absent when none is detected, and from older clients. |
| `model` | string, optional | The model the session started with, as the agent reports it (e.g. `claude-opus-4-8[1m]`): it keeps that value when the session is resumed with another. It is the agent's setting, which can be an alias, so group by `usage[].model` (the API's model ids) for the models a session used. A headless session (`claude -p`) reports none at its start: it gets the API model id that made the most requests instead, or, once resumed interactively, the model it was resumed with. Omitted if neither is known. |
| `matcher_version` | string (semver) | Version of the client's attribution rules. If a version is later found to attribute wrongly, the server can discount or flag results from it. |
| `cli_version` | string | Client version that built this payload. |
| `author_email` | string, optional | The email the developer's commits carry, in the first of `repos`: `$GIT_AUTHOR_EMAIL`, else `user.email` (never one git guesses; absent if neither is set). Use it to map the session to a Swarmia identity. It's self-asserted — anyone with the token, which may be committed, can send any email — so it's fine for analytics but must not grant access to anything. For sessions with `commits`, those commits' authors, as Swarmia knows them from the Git provider, are the stronger mapping. |
| `started_at` | string, RFC 3339 UTC | First event of the session. |
| `ended_at` | string, RFC 3339 UTC | Last event seen so far (not necessarily the end — see `ended`). |
| `last_activity_at` | string, RFC 3339 UTC, optional | When the developer last worked in the session: its last prompt, agent reply, tool call or edit. Unlike `ended_at`, not the session starting or ending, which can come long after its last activity: a session resumed only to look at it, or one ended when its terminal was closed days later. Automatic turns (`turns[].automatic`, such as a background task's notification) and the work in them don't count, since they can come hours after the developer left. A turn the developer interrupted counts until its last tool call, as no reply marks its end. Use it, not `ended_at`, for how long a session was worked in. Absent if the session had no such activity (model usage alone has no timestamps), and from older clients. |
| `ended` | boolean | Whether the agent reported the session's end. Always `false` for the Grok Build desktop app, which doesn't. A later version may flip it back to `false` if the session is resumed. |
| `turns` | array of Turn | The session's turns in order: each prompt and the agent's work on it. Always sent, also when prompts are withheld: then turns carry their timing only. |
| `prompts_withheld` | boolean | `true` if the developer, or the configuration of any repository in `repos`, opted out of sharing prompts (prompts belong to the whole session, so the strictest setting wins). Also `true` if that isn't known: the worktree the session was started in was removed before the client read its configuration, or the configuration can't be read. The setting covers the agent's replies too: then no turn has a `prompt` or `response` — that is not the same as turns without them. |
| `repos` | array of Repository | The repositories the session worked in, sent to this token: those the agent edited, read or searched, or ran shell commands in. Never empty: a session that worked in no repository configured with this token isn't sent to it. The first is the one the session was started in, or else the first it worked in. |
| `tools` | array of Tool | The agent's tool calls, in order (only completed calls, successful or failed). |
| `commits` | array of CommitAttribution | Line attribution, one entry per (commit, file). Only commits that were **pushed** (contained in a remote-tracking branch on the developer's machine) when the payload was built, across all of `repos`. Empty if nothing has been pushed yet. |
| `usage` | array of Usage, optional | The session's token usage so far, read from the agent's transcript (including its subagents' transcripts). Empty if unknown; absent from older clients. Cumulative: each send carries the totals to date, replacing the previous ones. |

#### Repository

| Field | Type | Description |
|---|---|---|
| `repo` | string | The repository as `host/path`, derived from the `origin` remote (e.g. `github.com/acme/app`; GitLab subgroups give `gitlab.com/group/sub/repo`). Every way of cloning gives the same value: credentials, port, query, a trailing `.git` and `/` are dropped, the host is lowercased, `~/.ssh/config` host aliases are resolved, and `ssh.github.com`, `altssh.gitlab.com` and `altssh.bitbucket.org` become `github.com`, `gitlab.com` and `bitbucket.org`. Azure DevOps Services remotes, in any of their forms (`dev.azure.com/org/project/_git/repo`, `org.visualstudio.com/…`, SSH `v3/org/project/repo`), give `dev.azure.com/org/project/repo`, with the project filled in when the URL leaves it out and percent-encoding decoded (`My Project`). The path is otherwise sent as the remote has it, so the server matches it to the repositories it knows: compare it case-insensitively (the hosts route paths that way), and expect self-hosted instances under a path prefix (`example.com/gitlab/group/repo`) and Bitbucket Data Center HTTPS remotes, whose paths start with `scm/` where their SSH ones don't. A repository with no `origin` remote, or a local path as its remote, can't be identified and isn't listed. Each repository appears once. |
| `ai_lines_generated` | integer | Non-blank lines the agent wrote that were still present after its last edit to each file. Lines it wrote and then replaced itself don't count. Includes lines written through shell commands. Says nothing about human-written lines. |
| `ai_lines_committed` | integer | How many of the agent's lines `commits` holds `exact` or `normalized`. Each line counts once, however many commits hold it: a commit and its rebased copy both appear in `commits`, but don't double the count. It counts the agent's lines, not committed ones, so a line a formatter wrapped into several still counts as one (and lines it joined into one count separately). From matcher 0.3.0; before that, it summed the commits' lines and could exceed `ai_lines_generated`. The ratio `ai_lines_committed / ai_lines_generated` is the session's "survival" rate in this repository, but note the numerator only covers pushed commits. Says nothing about the commits' other lines, which are unknown. |

#### Usage

One bucket per (model, speed, main session vs subagents). The client doesn't
compute cost — prices change and depend on contracts — so the server prices
these counts. Each API response counts once (Claude Code writes one transcript
line per content block, which the client deduplicates by message and request
id; Codex records each response's usage alongside a cumulative total, and the
client counts a response when the total changes). In Claude Code, a session
forked or resumed under a new id starts with a copy of its parent's transcript; the copied
responses, from before the session's `started_at`, count only in the parent.

| Field | Type | Description |
|---|---|---|
| `model` | string | Model id as the agent reports it, e.g. `claude-opus-4-8` or `gpt-6` (Copilot's own ids, e.g. `claude-sonnet-5.5`, `gpt-5.6-sol`); `unknown` if a Codex rollout didn't name it. |
| `speed` | string | `standard` or `fast` (fast mode is priced differently). Always `standard` for Codex. Accept other values. |
| `subagent` | boolean, optional | `true` for calls made by the session's subagents (e.g. Claude Code's Task tool, Copilot's agents); absent for the main session. Not yet reported for Codex, or for Grok Build's desktop app. The standard build of the `grok` CLI counts its subagents' calls as the main session's. |
| `requests` | integer | Model calls (API responses). The Grok Build desktop app doesn't report them, so there each turn counts as one. |
| `input_tokens` | integer | Uncached input tokens. |
| `output_tokens` | integer | Output tokens (including thinking and reasoning). |
| `reasoning_output_tokens` | integer, optional | Of `output_tokens`, those spent on reasoning (Codex, Copilot, the `grok` CLI). |
| `cache_read_input_tokens` | integer | Input tokens read from the prompt cache. |
| `cache_creation_5m_input_tokens` | integer | Input tokens written to the 5-minute cache (0 for Codex, whose caching is automatic). |
| `cache_creation_1h_input_tokens` | integer | Input tokens written to the 1-hour cache (0 for Codex). |
| `web_search_requests` | integer, optional | Server-side web searches. |
| `web_fetch_requests` | integer, optional | Server-side web fetches. |

#### Turn

A turn runs from a prompt to the end of the agent's work on it: the agent's
final reply, when it hands control back to the developer. The time until the
next turn starts is the agent waiting on the developer (or idle).

| Field | Type | Description |
|---|---|---|
| `started_at` | string, RFC 3339 UTC | When the prompt was submitted. |
| `ended_at` | string, RFC 3339 UTC, optional | When the agent ended the turn. Absent if the agent didn't report it: the developer interrupted the turn, it's still running (the last turn of a session that hasn't ended), a new prompt arrived while it ran, or the agent or an older client doesn't report turn ends. |
| `automatic` | boolean, optional | `true` for a turn the agent started itself, on a message it submits (a background task's notification, a subagent's report, a prompt made only of `<system-reminder>` blocks, or a stop hook's text in Grok Build's desktop app) once it had ended the previous turn; such a message arriving mid-turn is part of that turn. Grok Build's desktop app and the unified build of its CLI report only the end of a turn that follows a background task, so that turn's `started_at` is an estimate. Absent otherwise. An automatic turn has no `prompt`. |
| `skill` | string, optional | The skill the developer invoked by typing it in the prompt (Claude Code: `/db-migration add a column`; Codex: `$db-migration`): its name, e.g. `db-migration`, or `<plugin>:<skill>` for a Claude Code plugin's. Checked and redacted as Tool `skill` is. Only the first, if a prompt typed several. Sent also when prompts are withheld; the rest of the prompt is part of `prompt`. Absent for other prompts, including built-in commands (`/init`). Skills Claude Code loads itself are tool calls instead (see Tool `skill`); those Codex loads itself (by reading the skill's file) aren't reported. |
| `prompt` | string, optional | The developer's prompt, without the `<system-reminder>` blocks an agent or its hooks add to prompts (e.g. a worktree's path), with content the agent marked as pasted replaced by `[pasted content omitted: <n> lines]`, fenced code blocks by `[<language> code omitted: <n> lines]`, secrets replaced by `[REDACTED:<kind>]` and local details masked (see Redaction markers). Can be long, and can contain code outside code blocks that the agent didn't mark as pasted. Absent for automatic turns and when prompts are withheld. |
| `response` | string, optional | The agent's final reply: the text it ended the turn with, not its narration between tool calls nor its reasoning. Fenced code blocks are replaced by `[<language> code omitted: <n> lines]` and inline code over 120 characters by `` `[<n> chars omitted]` ``; secrets are redacted and local details masked, as in `prompt`. Markdown, capped at 8000 characters (then ending in `…`). Absent without `ended_at`, for the Grok Build desktop app, when the agent ended the turn without a reply, and when prompts are withheld. |

#### Tool

| Field | Type | Description |
|---|---|---|
| `at` | string, RFC 3339 UTC | When the tool call finished. |
| `name` | string | The agent's tool name, e.g. `Read`, `Edit`, `Write`, `MultiEdit`, `Bash`, `Grep`, `Glob`, `WebFetch`, `Task`, `mcp__<server>__<tool>` (Claude Code), `apply_patch`, `Bash` (Codex) or `Read`, `Edit`, `Write`, `Bash`, `Agent`, `read_bash` (Copilot, which reports most of its tools under Claude Code's names), `Read`, `Write`, `Shell` (the Grok Build desktop app) or `read_file`, `write`, `search_replace`, `run_terminal_command` (the `grok` CLI). Agent-specific; accept anything. |
| `repo` | string, optional | The repository the call worked in, as listed in `repos`: the one holding `file`, or for a call without one (a shell command, a search) the one its working directory is in. Omitted if that isn't one of `repos`. |
| `file` | string, optional | The file the tool acted on, relative to the root of `repo`, `/`-separated (for Codex's `apply_patch`, which can change several, the first). Omitted if the tool has no file or it lies outside every repository in `repos`. |
| `command` | string, optional | For shell tools: the command, with heredoc bodies replaced by `[N lines omitted]`, inline interpreter scripts (`python -c`, `node -e`, …) by `'[script omitted]'`, quoted strings over 120 characters by `'[N chars omitted]'`, secrets redacted, local paths masked, and capped at ~1000 characters (truncation ends with `…`). |
| `skill` | string, optional | For skill tools (Claude Code's `Skill`): the skill the agent loaded, e.g. `db-migration`, or `<plugin>:<skill>` for a plugin's. Its arguments are never sent. The model names the skill, so a value that doesn't look like a skill's name (up to 100 letters, digits and `._:/@-`, not starting with `/`) is left out, and secrets are redacted as in `command`. Sent also when prompts are withheld: like `name`, it identifies the tool, not what the developer wrote. |
| `status` | string, optional | How the call ended: `ok`, `failed` (the agent reported an error) or `interrupted` (the developer stopped it). Accept other values. Absent when unknown: Codex reports failed calls like successful ones, so its calls have none for now, and neither do calls recorded by older clients. A shell command that exits nonzero may still be `ok`: the agent decides, and Claude Code counts e.g. `grep` finding nothing as success. Copilot and Grok Build report exit statuses, so their nonzero exits are `failed`; if a large output pushed the status out of grok's payload, this is absent. |
| `exit_code` | integer, optional | For shell tools whose call failed or was interrupted: the command's exit status, when the agent reports it (e.g. `1`, `2`, `127` for a missing command, `130` for an interrupt). Never present on `ok` calls, whose exit status agents don't report. The error message itself is never sent. |

#### CommitAttribution

| Field | Type | Description |
|---|---|---|
| `repo` | string | The repository holding the commit, as listed in `repos`. |
| `sha` | string | Full commit SHA (40 hex characters, or 64 for SHA-256 repositories). The same commit appears once per attributed file. |
| `path` | string | File path within the repository at that commit, `/`-separated. |
| `lines` | array of LineRange, ascending, non-overlapping | The lines of `path` *as of `sha`* that came from this session. |

Only lines that **this commit introduced** (relative to its first parent) are
attributed to it. A later commit that merely carries the agent's lines along is
not listed for them. Merge commits are never listed.

Lines a commit introduced that no session lists are **unknown**, not human:
the CLI has no evidence about who wrote them. A human may have, or an agent
session that wasn't recorded (hooks not installed, another machine, another
agent), or the code moved from another file (renames aren't followed yet), or a
shell edit the snapshots missed.

#### LineRange

| Field | Type | Description |
|---|---|---|
| `start` | integer ≥ 1 | First line, 1-based, in the file as of the commit (the "new side" of the commit's diff). |
| `end` | integer ≥ `start` | Last line, inclusive. |
| `class` | string | `exact` — identical to what the agent wrote (ignoring trailing whitespace). `normalized` — equal once formatting is ignored (whitespace, indentation, quote style, trailing commas/semicolons, line wrapping), i.e. a formatter changed it. `modified` — recognisably the agent's line but edited by a human (at least half its tokens shared). Lines not listed are *unknown*, not human-written (see CommitAttribution). |

Blank lines are never attributed, so ranges break at blank lines.

### Redaction markers

Free text (`turns[].prompt`, `turns[].response`, `tools[].command`) may contain:

- `[REDACTED:<kind>]` — a secret the client removed. Kinds: `swarmia-token`, `github-token`,
  `gitlab-token`, `slack-token`, `slack-webhook`, `aws-access-key`,
  `google-api-key`, `stripe-key`, `anthropic-key`, `openai-key`, `npm-token`,
  `sendgrid-key`, `jwt`, `private-key`, `password`, `secret`, `high-entropy`.
  New kinds may appear.
- `[pasted content omitted: <n> lines]` (prompts), `[<language> code omitted:
  <n> lines]` (prompts and replies), `[N lines omitted]` and similar (commands) — content
  the client dropped.
- `<repo:host/path>` — the local root directory of that repository in `repos`
  (e.g. `<repo:github.com/acme/common>`).
- `<repo>` — the local root directory of a repository not in `repos`.
- `<project>` — the directory the session was started in, when it isn't inside
  a repository.
- `~` — the developer's home directory.
- `<user>` — the developer's local user name.

Display them as-is. Never try to reverse them.

## Response

### 200 OK — per-session results

Once the request passes the whole-request checks below, the server answers
`200` with one result per session it could identify:

```json
{
  "results": [
    { "session_id": "7999d991-42b2-47e9-932e-224855021364", "status": "accepted" },
    { "session_id": "0b3c2f6e-1111-4222-8333-944455556666", "status": "rejected", "error": "repository unknown" }
  ]
}
```

| Field | Type | Description |
|---|---|---|
| `results[].session_id` | string | Echoes the session's id. |
| `results[].status` | string | `accepted` — queued for processing; `rejected` — failed a shape check. |
| `results[].error` | string, only for `rejected` | `invalid payload: <field>` (a required field missing or of the wrong type), `repository unknown` (`repos` is empty), or `session too large` (over ~9 MiB). Shown to the developer by `swarmia-cli report`. |

Client behaviour:

- `accepted`: marked sent; resent only when the payload changes.
- `rejected`: marked rejected with the reason; **not retried until the payload
  changes or a CLI version that hasn't tried it yet runs** (e.g. after an `origin` remote is added, `repository unknown` goes
  away on the next change).
- **Left out of `results`:** treated as not sent and retried on the next run.

Whether Swarmia later stores or drops an accepted session isn't visible to the
client.

### Asking a client version to upgrade

Swarmia decides which `cli_version`s it still accepts; the client never
compares versions itself. There are two levels:

- **Deprecated** — still accepted: any `2xx` reply may carry an `upgrade`
  object. The client records the message for its version and shows it in
  `swarmia-cli config`, `report` and `send`; a reply without one clears it.

  ```json
  {
    "results": [ … ],
    "upgrade": { "message": "swarmia-cli 0.1.0 won't be accepted after 2026-12-01; upgrade @swarmia/cli" }
  }
  ```

- **Refused** — `426 Upgrade Required`, for the whole request, with a body of
  `{"message": "…"}` (or plain text). The client stops sending from this
  version: background runs send nothing, without asking again, for 30 days,
  while `swarmia-cli send` asks again each time. It shows the message in the
  same places. Sessions aren't marked as sent, so once the developer upgrades,
  the sessions this version held back are sent. The request
  that got the `426` carried sessions; the server should discard them.

Messages are shown to developers as plain text: the client drops control
characters and keeps the first 300 characters. Name the version and say how
to upgrade.

### Errors — the whole request

| Status | When | Client behaviour |
|---|---|---|
| `400` | Body isn't valid gzip or JSON (or not an object), `schema_version` isn't `1`, `cli_version` or `sent_at` is missing or invalid, or `sessions` is empty. | Backs off exponentially (1 min doubling, max 6 h) and retries. |
| `401` | No `Authorization` header, or the token isn't `swm_cli_` followed by 64+ lowercase hex characters. | Pauses delivery for 6 hours. (`swarmia-cli config` and `send` warn about a malformed token up front.) |
| `404` / `405` | Any path other than `/cli/sessions`, or any method other than `POST`. | Backs off exponentially (a misconfigured `endpoint`). |
| `413` | More than 25 sessions. | Splits the batch in half and retries (the client never sends more than 25). |
| `426` | Swarmia no longer accepts this `cli_version` (see [above](#asking-a-client-version-to-upgrade)). | Stops sending from this version; shows the message. |
| `429` | Rate limited. | Waits for `Retry-After` (seconds) if given, else backs off exponentially. |
| `503` | None of the sessions could be queued. | Waits for `Retry-After` if given, else backs off exponentially. |
| other `5xx` | Unexpected failures. | As `503`. |

Error bodies are only logged (first ~200 characters). Network errors and
timeouts (the client waits 30 s) back off like `5xx`. Because the client retries
after timeouts, the same payload can arrive twice; the server's upserts make
that harmless.

## Authentication and tokens

- `Authorization: Bearer <token>`. The token identifies the **organization**.
- **Format:** `swm_cli_` followed by 64 or more lowercase hex characters. The
  CLI redacts `swm_cli_…` strings from prompts and commands.
- **The token is write-only and may be public.** Teams can commit it to a
  repository's `.swarmia.json` so every developer's CLI picks it up. Anyone who
  can read that repository can submit data with it, but it allows nothing else:
  no reads, and only sessions for repositories connected to its organization
  are kept.
- Tokens are also distributed by MDM, user config files, a `.swarmia.json` in a
  directory holding repositories, or the `SWARMIA_TOKEN` environment variable.

## Limits

| Limit | Client guarantee |
|---|---|
| Sessions per request | ≤ 25 (the server answers `413` beyond that). |
| Request size (uncompressed JSON) | ≤ 4 MB, except a single session can exceed it. |
| Session size | Usually < 100 KB; long sessions with many prompts can reach a few MB. The server rejects sessions over ~9 MiB (`session too large`). |
| Request rate | One request per batch per background run; background runs happen at session ends. |

## Versioning

- Additive changes (new optional fields, new `agent` values, new redaction
  kinds, new tool names) don't change `schema_version`; the server ignores
  unknown fields and accepts unknown enum-like values except `class`.
- Breaking changes bump `schema_version`. The server keeps accepting the
  previous version for a transition period, since developers update the CLI at
  their own pace.

## Checking payloads with the CLI

The CLI shows exactly what it would send, without sending anything:

```sh
swarmia-cli report --json            # the session payloads delivery would send
swarmia-cli report --json --session <id>
swarmia-cli send --dry-run           # how many sessions would be sent now
swarmia-cli config                   # resolved token, endpoint and prompt sharing
```

To test a server implementation, point the CLI at it and send:

```sh
SWARMIA_ENDPOINT=http://127.0.0.1:8080/cli SWARMIA_TOKEN=swm_cli_$(openssl rand -hex 32) swarmia-cli send
```
