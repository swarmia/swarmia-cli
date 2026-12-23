# Grok Build (formerly Cursor)

How swarmia-cli captures Grok Build sessions, and what it doesn't cover. Cursor was renamed Grok Build on 2026-11-30. Its name in session payloads and in this code is `cursor`; text for people says Grok Build.

Verified in December 2026 on macOS against hook payloads captured from the desktop app and from both builds of the `grok` CLI (see [CLI](#cli)). The guide the CLI installs in `~/.grok/docs/user-guide/` is more accurate than the vendor's website.

## Hooks

The desktop app and the CLI both run Claude Code's hooks, so swarmia-cli has no hooks of its own for Grok Build. Install Claude Code's: `swarmia-cli install` adds them to a repository that has a `.claude` directory, and creating an empty one opts in.

| Hook file | Desktop app | `grok` CLI |
|---|---|---|
| `.claude/settings.json`, `.claude/settings.local.json`, `~/.claude/settings.json` | Yes, unless the developer turned off third-party imports | Yes, once the folder is trusted (`/hooks-trust`) |
| `.cursor/hooks.json` | Yes | Only with `[features] cursor_hook_entries`, which is off by default |
| `.grok/hooks/*.json`, `~/.grok/hooks/*.json` | Not checked | Yes, once the folder is trusted |

In a folder that isn't trusted, the CLI holds back the developer's own hooks too, except in a headless run (`grok -p`), which runs those but not the repository's.

The CLI doesn't support the `statusMessage` that swarmia-cli 0.3.2 to 0.4.0 gave these hooks. It runs them, but says "Hooks loaded with 7 errors". Running a newer `install` removes it.

`log-hook --agent claude-code` recognizes the payloads and logs them as Grok Build's. The desktop app's have `cursor_version`, and the CLI's have `hookEventName`. The CLI's also have a `timestamp`, which is how Copilot's payloads are recognized, so Grok Build is checked for first. A hook of your own can run `log-hook --agent cursor`, but not every hook gets enough: with `cursor_hook_entries`, the CLI ran the hooks in `.cursor/hooks.json` without a `preToolUse` for `Write`, and some `postToolUse` payloads had only the file's path, so those edits can't be recorded. Don't add one to `.cursor/hooks.json` with `cursor_hook_entries` on if Claude Code's hooks are installed too: the CLI sends the two different payloads, so each event would count twice.

If several hooks deliver an event, it is logged once. All copies have the same payload, so a receipt is kept per payload. A `tool_use_id` can't identify a call: before a `Write`, the desktop app reads the file, and both calls have the same id.

swarmia-cli 0.4.0 and older log these events as Claude Code's. If your own hook runs a different version than the repository's, both log each event, and it can count twice. Update both.

Both surfaces set `$CLAUDE_PROJECT_DIR`, which the installed project hooks need to find the repository's swarmia-cli.

## Desktop app

`hook_event_name` is camelCase (`preToolUse`, `beforeSubmitPrompt`, `stop`), also in Claude Code's hooks. Tool events carry a placeholder model, `headless`; prompts and turn ends carry the real one. The editor's own chat panel sends the same payloads as the Agents Window, but its tool events have the real model too.

The app runs a repository's hooks only if the repository's own folder is open. With a parent folder open, nothing is recorded.

| Tool | `tool_input` | Captured as |
|---|---|---|
| `Write`, for new files and edits | `file_path`, `content`: the whole new file | the difference from the file's content before |
| `Shell` | `command`, `cwd`, `timeout` | worktree snapshots, like Claude Code's Bash |

A `Write` payload doesn't say what the file held before. Taking all of `content` as the agent's would credit it with lines the developer hasn't committed yet. The app waits for `preToolUse` hooks before it writes. So `log-hook` saves the file's content in the snapshot store then, and at `postToolUse` it logs the changed lines. If either content is missing or can't be compared (over 1 MiB, or binary), the edit isn't recorded, and `report` counts it.

**Turns** are told apart by `generation_id`, which a prompt and its `stop` share. Two kinds of turns are stored as automatic:

- When a stop hook makes the agent go on, the app sends the hook's text like a developer's prompt, as a new turn. The `loop_count` of that turn's `stop` is above 0, and 0 again for the developer's next prompt. Until then, it counts as the developer's.
- When a background command or subagent ends, the agent goes on without a prompt event, and its `stop` has an id that no prompt had. The turn counts from the agent's first tool call after the turn before, or else from its end.

**Subagents** have a session id of their own. `parent_agent_id` in their tool events names the parent, and the events are folded into its session. A subagent's own subagents name that subagent, whose earlier events name its parent, so they are folded into the same session. Their usage isn't reported, and the parent's doesn't seem to include it.

**Background commands** return a result without an exit code, which is taken as still running. As in the CLI, they are logged but not compared.

**Line endings:** for a file with CRLF, `content` has LF after a replacement and CRLF after a rewrite. The lines are compared without their endings.

**Session end** isn't reported: `sessionEnd` didn't fire in our tests. So at a turn's end, `log-hook` starts a process (`process --delayed`) that does a run once 15 minutes have passed since the last one started, or right away if they have. One waits at a time per state directory. If Swarmia can't be reached, it waits and tries again, up to five times in all. The session is never marked ended.

A native `afterFileEdit` hook would get the replaced text, but only from `.cursor/hooks.json`, and without an id that ties it to its `Write`.

**Usage** comes from `stop`, which has the turn's token counts. `input_tokens` includes cache reads. The counts seem to cover every request of the turn: one with about six requests reported some six times the tokens of a single one. How many requests a turn took isn't reported, so each turn counts as one.

**Replies** aren't captured. Only a native `afterAgentResponse` hook gets them. They are also in the session's transcript, but only the editor's payloads name that file.

## CLI

There are two builds of the CLI, and both are covered:

- The **standard** build is what the vendor's install script and npm (`@xai-official/grok`) give. It runs without a background service, which its guide calls the "shell route". We tested 1.0.116 with a scripted model on a local endpoint (`[model.<name>]` with a `base_url` in `~/.grok/config.toml`), which needs no account.
- The **unified** build signs in with a Cursor account and runs a background service, the "daemon route". `grok --version` says `[unified]`. We tested 2.0.25.

Payloads have Claude Code's field names next to grok's own, and grok's tool names.

| Tool | `tool_input` | Captured as |
|---|---|---|
| `write` | `file_path`, `content` | the old and new text in the result |
| `search_replace` | `file_path`, `old_string`, `new_string`, `replace_all` | the replacement, applied to the file's content before |
| `run_terminal_command` | `command` | worktree snapshots |

- **Replacements:** an edit can end in the middle of a line, and no payload has the rest of it. So `log-hook` saves the file's content before these calls too, and logs the whole lines that changed. If the replaced text isn't in the saved content, the file is read again instead. If the file then has no new lines, the record is marked `snapshot: unchanged` and no edit is counted: another call's record may have it. Without saved content, as for a file over 1 MiB, an edit is recorded from the payload only if it ends at the end of a line, and is counted as unrecorded otherwise.
- **Large edits:** grok drops a tool's result over 128 KiB, and shortens such an input. The edit is then found from the content saved before it, as in the desktop app.
- **Failures:** a failed edit arrives as `PostToolUse`, with the error as its result. In case a message isn't about an error, the edit is recorded anyway if the file holds exactly what it would have written. A shell command that exits nonzero does too, and is read as `failed` with its exit code, or without a status if a large output pushed the exit code out of the payload.
- **Background commands** are logged but not compared, as their writes can't be told apart from later work.
- **Subagents** have a session id of their own. In the unified build, their transcript's path names the parent, and their events are folded into its session. A subagent's own subagents are folded into the same session. In the standard build, no payload names it, but the parent's directory has a `subagents/<id>`, which grok creates before the subagent's first event. A background run looks it up once and keeps the answer in the session. If neither names the parent, they are a session of their own. A subagent's first events have no transcript path yet and are left out. A later one without it counts in the session that an earlier one named.
- **`Execute` cells** run JavaScript that can write files, run commands and start agents. In the unified build, each of these runs the hooks as a call of its own, and is captured like the model's own calls. The results are JSON in a string: `{"file_path":…,"success":true}` or `{"output":…,"exitCode":0}`. A write that fails is a `PostToolUseFailure`.
- **Line endings:** for a file with CRLF, the payloads have LF. The lines are compared without their endings.
- **Turns of its own:** when a background task ends, grok goes on without a prompt hook, and only a `Stop` follows. Its `promptId` is one that no prompt had, so it is stored as an automatic turn. When that turn started isn't said: it counts from the first tool call after the turn before, or else from its end. The standard build does run the prompt hook, with a text in `<system-reminder>`, which makes the turn automatic too.
- **Turn end:** `Stop` has the reply. A second `Stop` fires when the session ends; only one with `reason: "end_turn"` ends a turn.
- **Usage** is read turn by turn from `usage.json`: in `~/.grok/agent-host/sessions/<id>/`, or, in the standard build, next to the transcript in `~/.grok/sessions/<folder>/<id>/`. In our tests, grok had always written it before the `SessionEnd` hooks ran. The file's session totals include the session a fork was made from. A parent's file has its subagents' turns too. Their `turnId` names the subagent's session (`usage:<session>:…`), where the parent's own is the prompt's id, so their usage is marked as a subagent's. If the file later has less usage than was counted, the higher counts are kept and the error log says so, as it does if the file has no turns in a form we know. The standard build adds a subagent's usage to the parent's turn, so there it counts as the parent's.

## Other edit tools

grok has more edit tools than those above, depending on the agent type and settings. Its guide names `StrReplace`, `EditNotebook` and `hashline_edit`, and says that under the Cursor preset `StrReplace` and `Write` name the file in `path`, `Write` has the text in `contents`, and `EditNotebook` names it in `target_notebook`. We haven't seen their payloads. For these, and a few names other agents use, `log-hook` saves the file before the call and compares it with the file afterwards, unless the result has the replaced and new text as whole lines. Lines that were only reformatted, as by a formatter that ran in between, don't count. An edit without a file to compare, such as a patch, is counted as unrecorded. If the file didn't change, the call may have failed, so it has no status.

Calls that edit the same file at the same time are told apart only by when they finish: a change found in the file counts for the first that does.

A tool with a name we don't know is treated the same way if it names a file, but only a change is recorded: without one, it may not be an edit tool. MCP tools are left out.

## Not covered

- **Sandboxed sessions:** under `grok --sandbox workspace` and stricter profiles, hooks can write only to the working directory, some of `~/.grok` and temporary directories. The state directory is in none of these, so nothing is recorded, and the error log can't say so either. We saw this with `workspace` on macOS. `SWARMIA_STATE_DIR` can point to a directory the profile allows.
- **Fast models:** usage is always sent with the speed `standard`, as neither the payloads nor `usage.json` say otherwise.
- **Skills:** the skills a session used aren't reported.
- **Tab completions** and restored checkpoints in the editor have no Claude Code hook.

## Not yet verified

- The payloads of the other edit tools.
- Whether the desktop app ever repeats a payload, for example by running the same command twice under one `tool_use_id`. The second would be taken for a copy of the first. None did in our captures.
- Which hooks run for what saved workflows and `monitor` commands write. Workflows use the same functions as `Execute` cells, so we expect theirs to be captured.
- A desktop session that is continued in the CLI. Its usage from the CLI wouldn't be counted.
- Cloud agents, and Windows.
