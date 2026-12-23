package payload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/redact"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/usage"
)

var at = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

var app = RepoInfo{Slug: "github.com/acme/app", Prompts: true, AuthorEmail: "me@acme.com"}

// contextFor is a Context, sharing prompts, whose worktrees are known by
// root; any other is in no identifiable repository, and shares prompts too.
func contextFor(repos map[string]RepoInfo) Context {
	return Context{CLIVersion: "0.9.0", Prompts: true, Repo: func(root string) RepoInfo {
		if ri, ok := repos[root]; ok {
			return ri
		}
		return RepoInfo{Prompts: true}
	}}
}

// only builds s, which must be sent.
func only(t *testing.T, s *report.Session, ctx Context) Payload {
	t.Helper()
	p, ok := Build(s, ctx)
	if !ok {
		t.Fatal("session not sent")
	}
	return p
}

func session() *report.Session {
	return &report.Session{
		ID: "s1", Agent: "claude-code", Model: "m", StartedAt: at, EndedAt: at.Add(time.Hour), Root: "/src/app",
		Turns: []report.Turn{{At: at, Text: "use key ghp_" + strings.Repeat("a1B2", 9) + " to fix it"}},
		Tools: []report.Tool{
			{At: at, Name: "Bash", Root: "/src/app", Command: "cat > /src/app/x.go <<'EOF'\nfunc Code() {}\nEOF\ngo test ./..."},
			{At: at, Name: "Edit", Root: "/src/app", File: "/src/app/internal/x.go"},
			{At: at, Name: "Read", File: "/home/me/.claude/plans/plan.md"},
		},
		AILinesByRoot: map[string]map[string]int{"/src/app": {"internal/x.go": 5}},
		Attribution: &report.Attribution{Commits: []report.Commit{
			{Root: "/src/app", SHA: "pushed1", Pushed: true, Files: []report.File{{Path: "internal/x.go", Lines: []report.Range{{Start: 1, End: 3, Class: attribution.Exact}}}}, Kept: []report.Span{{Start: 0, End: 2}}},
			{Root: "/src/app", SHA: "local1", Pushed: false, Files: []report.File{{Path: "internal/x.go", Lines: []report.Range{{Start: 4, End: 5, Class: attribution.Exact}}}}, Kept: []report.Span{{Start: 3, End: 4}}},
		}},
	}
}

func TestBuildAppliesPrivacyRules(t *testing.T) {
	p := only(t, session(), contextFor(map[string]RepoInfo{"/src/app": app}))

	if len(p.Turns) != 1 || !strings.Contains(p.Turns[0].Prompt, "[REDACTED:github-token]") || strings.Contains(p.Turns[0].Prompt, "ghp_") {
		t.Errorf("prompt not redacted: %+v", p.Turns)
	}
	if want := "cat > <repo:github.com/acme/app>/x.go <<'EOF'\n[1 lines omitted]\nEOF\ngo test ./..."; p.Tools[0].Command != want {
		t.Errorf("command = %q, want %q", p.Tools[0].Command, want)
	}
	if p.Tools[0].Repo != app.Slug || p.Tools[1].Repo != app.Slug || p.Tools[1].File != "internal/x.go" || p.Tools[2].Repo != "" || p.Tools[2].File != "" {
		t.Errorf("tools = %+v; want the repository's with relative files, the other without either", p.Tools)
	}
	if want := []Commit{{Repo: app.Slug, SHA: "pushed1", Path: "internal/x.go", Lines: []report.Range{{Start: 1, End: 3, Class: attribution.Exact}}}}; !reflect.DeepEqual(p.Commits, want) {
		t.Errorf("commits = %+v, want only the pushed one", p.Commits)
	}
	if want := []Repo{{Repo: app.Slug, AILines: 5, AILinesKept: 3}}; !reflect.DeepEqual(p.Repos, want) {
		t.Errorf("repos = %+v, want %+v", p.Repos, want)
	}
	if p.Ended || p.AuthorEmail != "me@acme.com" || p.MatcherVersion != attribution.Version || p.CLIVersion != "0.9.0" {
		t.Errorf("payload = %+v", p)
	}

	// Nothing in the serialized payload should carry the local home directory.
	data, _ := json.Marshal(p)
	if strings.Contains(string(data), "/home/me") {
		t.Errorf("payload leaks a local path: %s", data)
	}
}

func TestBuildMasksLocalPaths(t *testing.T) {
	s := session()
	s.Root = "/home/jdoe/src/app"
	s.Tools = []report.Tool{
		{At: at, Name: "Bash", Root: s.Root, Command: "cd /home/jdoe/src/app && ls /home/jdoe/notes /tmp/claude-501/-home-jdoe-src/x"},
		// A sibling directory sharing the root's name isn't the root.
		{At: at, Name: "Bash", Root: s.Root, Command: "diff /home/jdoe/src/app/a /home/jdoe/src/app-v2/a"},
	}
	s.Turns = []report.Turn{{At: at, Text: "see /home/jdoe/src/app/README. Paths are relative to /home/jdoe/src/app. Not /home/jdoe/src/app.old"}}
	ctx := contextFor(map[string]RepoInfo{s.Root: {Slug: "github.com/jdoe/app", Prompts: true}})
	ctx.Home, ctx.UserName = "/home/jdoe", "jdoe"
	p := only(t, s, ctx)
	// The user name is masked, but not inside the slug, which isn't local.
	for i, want := range []string{
		"cd <repo:github.com/jdoe/app> && ls ~/notes /tmp/claude-501/-home-<user>-src/x",
		"diff <repo:github.com/jdoe/app>/a ~/src/app-v2/a",
	} {
		if p.Tools[i].Command != want {
			t.Errorf("command = %q, want %q", p.Tools[i].Command, want)
		}
	}
	if want := "see <repo:github.com/jdoe/app>/README. Paths are relative to <repo:github.com/jdoe/app>. Not ~/src/app.old"; p.Turns[0].Prompt != want {
		t.Errorf("prompt = %q, want %q", p.Turns[0].Prompt, want)
	}
}

// Redaction takes a long worktree name with a number in it for a secret. Redacted first, the
// root would no longer match its mask, and the rest of the path would be sent.
func TestBuildMasksRandomLookingDirectories(t *testing.T) {
	const name = "fix-1042-mask-paths-before-redacting-commands"
	if !strings.Contains(redact.Text(name), "[REDACTED:high-entropy]") {
		t.Fatalf("%s isn't redacted, so this tests nothing", name)
	}
	root, project, home := "/src/"+name, "/work/"+name, "/home/"+name
	s := session()
	s.Root = root
	s.Tools = []report.Tool{
		{At: at, Name: "Bash", Root: root, Command: "ls " + root + "/internal " + project + "/a " + home + "/b"},
		{At: at, Name: "Skill", Root: root, Skill: "local:" + root + "/x"},
	}
	ctx := contextFor(map[string]RepoInfo{root: app})
	ctx.ProjectDir, ctx.Home = project, home
	p := only(t, s, ctx)
	if want := "ls <repo:github.com/acme/app>/internal <project>/a ~/b"; p.Tools[0].Command != want {
		t.Errorf("command = %q, want %q", p.Tools[0].Command, want)
	}
	if want := "local:<repo:github.com/acme/app>/x"; p.Tools[1].Skill != want {
		t.Errorf("skill = %q, want %q", p.Tools[1].Skill, want)
	}
}

// Masking changes a command's length, but not which code is dropped from it or where it's cut.
func TestBuildLimitsCommandsWithMaskedPaths(t *testing.T) {
	s := session()
	s.Root = "/src/" + strings.Repeat("long-name/", 10) + "app"
	script := "cd " + s.Root + " && sed -i s/old/new/ x.go"
	s.Tools = []report.Tool{
		{At: at, Name: "Bash", Root: s.Root, Command: `bash -c "` + script + `"`},
		{At: at, Name: "Bash", Root: s.Root, Command: "cat" + strings.Repeat(" "+s.Root+"/x.go", 200)},
	}
	p := only(t, s, contextFor(map[string]RepoInfo{s.Root: app}))
	if want := fmt.Sprintf(`bash -c "[%d chars omitted]"`, len(script)); p.Tools[0].Command != want {
		t.Errorf("command = %q, want %q", p.Tools[0].Command, want)
	}
	if got := p.Tools[1].Command; len(got) != 1000+len("…") || strings.Contains(got, "\x00") {
		t.Errorf("command of %d bytes = %q, want it cut at 1000", len(got), got)
	}
}

// Replies are limited like commands: by their own text, not by the masks' placeholders.
func TestBuildLimitsRepliesWithMaskedPaths(t *testing.T) {
	s := session()
	s.Root = "/src/some/long/way/down/app"
	build := func(response string) string {
		s.Turns = []report.Turn{{At: at, Text: "go", EndedAt: &at, Response: response}}
		return only(t, s, contextFor(map[string]RepoInfo{s.Root: app})).Turns[0].Response
	}

	span := strings.TrimSpace(strings.Repeat(s.Root+"/x.go ", 5))
	if got, want := build("Ran `"+span+"`."), fmt.Sprintf("Ran `[%d chars omitted]`.", len(span)); got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
	// The limit falls before, inside and after the masked root.
	masked := "<repo:" + app.Slug + ">"
	for before := 8000 - len(masked) - 2; before <= 8001; before++ {
		padding := strings.Repeat("a", before)
		want := string((padding + masked + " and more")[:8000]) + "…"
		if got := build(padding + s.Root + " and more"); got != want {
			t.Errorf("root at %d: response ends in %q, want %q", before, got[len(got)-40:], want[len(want)-40:])
		}
	}
	if got := build(strings.Repeat(s.Root+"/x.go\n", 1000)); len(got) != 8000+len("…") {
		t.Errorf("response of %d bytes, want it cut at 8000", len(got))
	}
}

// A worktree root can also occur in a URL, where masking it must not hide a secret.
func TestBuildRedactsURLSecretsContainingARoot(t *testing.T) {
	// The webhook is split so that secret scanners don't flag this file.
	secrets := "curl https://hooks.slack.com/" + "services/T0AAAAAAA/B0AAAAAAA/abcdefgh12345678 postgres://admin:hunter2pass@db/prod"
	want := "curl [REDACTED:slack-webhook] postgres://admin:[REDACTED:password]@db/prod"
	for _, root := range []string{"/", "/services"} {
		s := session()
		s.Root = root
		s.Tools = []report.Tool{{At: at, Name: "Bash", Root: root, Command: secrets}}
		s.Turns = []report.Turn{{At: at, Text: secrets, EndedAt: &at, Response: secrets}}
		p := only(t, s, contextFor(map[string]RepoInfo{root: app}))
		for field, got := range map[string]string{
			"command": p.Tools[0].Command, "prompt": p.Turns[0].Prompt, "response": p.Turns[0].Response,
		} {
			if got != want {
				t.Errorf("root %s: %s = %q, want %q", root, field, got, want)
			}
		}
	}
}

// Masking a directory named like a secret must not hide that a value is assigned to it.
func TestBuildRedactsSecretsAssignedToARoot(t *testing.T) {
	for _, root := range []string{"/api/token", "/src/auth-token.d", "/src/password", "/src/pwd"} {
		s := session()
		s.Root = root
		in := "curl https://example.com" + root + "=short/password " + root + "/x"
		want := "=[REDACTED:secret] <repo:github.com/acme/app>/x"
		if root == "/src/password" || root == "/src/pwd" {
			want = "=[REDACTED:password] <repo:github.com/acme/app>/x"
		}
		want = "curl https://example.com<repo:github.com/acme/app>" + want
		s.Tools = []report.Tool{{At: at, Name: "Bash", Root: root, Command: in}}
		s.Turns = []report.Turn{{At: at, Text: in, EndedAt: &at, Response: in}}
		p := only(t, s, contextFor(map[string]RepoInfo{root: app}))
		for field, got := range map[string]string{
			"command": p.Tools[0].Command, "prompt": p.Turns[0].Prompt, "response": p.Turns[0].Response,
		} {
			if got != want {
				t.Errorf("root %s: %s = %q, want %q", root, field, got, want)
			}
		}
	}
}

func TestBuildMasksARootWithASpaceInACodeFence(t *testing.T) {
	s := session()
	s.Root = "/work/customer name/api"
	in := "See " + s.Root + ":\n```" + s.Root + "/x.go\ncode\n```"
	s.Turns = []report.Turn{{At: at, Text: in, EndedAt: &at, Response: in}}
	p := only(t, s, contextFor(map[string]RepoInfo{s.Root: app}))
	want := "See <repo:github.com/acme/app>:\n[code omitted: 1 line]"
	if p.Turns[0].Prompt != want || p.Turns[0].Response != want {
		t.Errorf("prompt = %q, response = %q, want %q", p.Turns[0].Prompt, p.Turns[0].Response, want)
	}
}

func TestBuildDropsAPasteThatFollowsAURL(t *testing.T) {
	s := session()
	s.Turns = []report.Turn{{At: at, Text: "https://user:<pasted_content>alice@example.com\nprivate source code\n</pasted_content>"}}
	p := only(t, s, contextFor(map[string]RepoInfo{s.Root: app}))
	if want := "https://user:[pasted content omitted: 2 lines]"; p.Turns[0].Prompt != want {
		t.Errorf("prompt = %q, want %q", p.Turns[0].Prompt, want)
	}
}

// The user name is masked after redaction: masked first, it would split a
// secret that happens to contain it into pieces no detector recognizes.
func TestBuildRedactsSecretsContainingTheUserName(t *testing.T) {
	s := session()
	s.Root = "/home/jdoe/src/app"
	// The Stripe key is split so that secret scanners don't flag this file.
	secrets := "Use sk_" + "live_51Hxyzjdoe9aBcDeFgHiJkLmNoP, ghp_A1b2C3d4E5f6G7h8I9j0jdoeK1l2M3n4O5p6Q7r8 and token: a8f3jdoe92kd in /home/jdoe/src/app."
	s.Turns = []report.Turn{{At: at, Text: secrets, EndedAt: &at, Response: secrets}}
	ctx := contextFor(map[string]RepoInfo{s.Root: {Slug: "github.com/jdoe/app", Prompts: true}})
	ctx.Home, ctx.UserName = "/home/jdoe", "jdoe"
	p := only(t, s, ctx)
	want := "Use [REDACTED:stripe-key], [REDACTED:github-token] and token: [REDACTED:secret] in <repo:github.com/jdoe/app>."
	if got := p.Turns[0].Prompt; got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
	if got := p.Turns[0].Response; got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
}

func TestBuildSendsToolStatus(t *testing.T) {
	s := session()
	code := 1
	s.Tools = []report.Tool{
		{At: at, Name: "Bash", Root: "/src/app", Command: "go test ./...", Status: "failed", ExitCode: &code},
		{At: at, Name: "Edit", Root: "/src/app", File: "/src/app/x.go", Status: "ok"},
		{At: at, Name: "Skill", Root: "/src/app", Skill: "db-migration", Status: "ok"},
		{At: at, Name: "apply_patch"}, // an agent that doesn't say
	}
	data, err := json.Marshal(only(t, s, contextFor(map[string]RepoInfo{"/src/app": app})).Tools)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"at":"2026-10-01T12:00:00Z","name":"Bash","repo":"github.com/acme/app","command":"go test ./...","status":"failed","exit_code":1},` +
		`{"at":"2026-10-01T12:00:00Z","name":"Edit","repo":"github.com/acme/app","file":"x.go","status":"ok"},` +
		`{"at":"2026-10-01T12:00:00Z","name":"Skill","repo":"github.com/acme/app","skill":"db-migration","status":"ok"},` +
		`{"at":"2026-10-01T12:00:00Z","name":"apply_patch"}]`
	if string(data) != want {
		t.Errorf("tools =\n%s\nwant\n%s", data, want)
	}
}

// Headless sessions don't report their model at start; the main session's
// usage names it.
func TestBuildFallsBackToTheUsageModel(t *testing.T) {
	s := session()
	s.Model = ""
	s.TranscriptPath = ""
	s.Usage = &usage.Tracker{}
	tr := filepath.Join(t.TempDir(), "s.jsonl")
	line := func(id, model string) string {
		return `{"type":"assistant","requestId":"r` + id + `","message":{"id":"m` + id + `","model":"` + model + `","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	}
	os.WriteFile(tr, []byte(line("1", "claude-small")+line("2", "claude-big")+line("3", "claude-big")), 0o600)
	s.Usage.Update(usage.ClaudeTranscript, tr, time.Time{})
	if p := only(t, s, contextFor(map[string]RepoInfo{"/src/app": app})); p.Model != "claude-big" {
		t.Errorf("model = %q, want claude-big", p.Model)
	}
}

func TestBuildWithholdsPrompts(t *testing.T) {
	withheld := app
	withheld.Prompts = false
	p := only(t, session(), contextFor(map[string]RepoInfo{"/src/app": withheld}))
	if hasText(p) || !p.PromptsWithheld {
		t.Errorf("prompts = %+v, withheld = %v", p.Turns, p.PromptsWithheld)
	}
	if len(p.Tools) != 3 || len(p.Commits) != 1 {
		t.Error("withholding prompts must not drop tools or attribution")
	}

	ctx := contextFor(map[string]RepoInfo{"/src/app": app})
	ctx.Prompts = false // the project's configuration opts out
	if p := only(t, session(), ctx); hasText(p) || !p.PromptsWithheld {
		t.Errorf("project opt-out: prompts = %+v, withheld = %v", p.Turns, p.PromptsWithheld)
	}
}

// hasText reports whether any turn carries a prompt or a reply.
func hasText(p Payload) bool {
	for _, t := range p.Turns {
		if t.Prompt != "" || t.Response != "" {
			return true
		}
	}
	return false
}

// Turns carry the prompt and the agent's reply, stripped of code, redacted and
// masked; withholding prompts withholds both but keeps every turn's timing.
func TestBuildSendsTurns(t *testing.T) {
	end := at.Add(time.Minute)
	s := session()
	s.Turns = []report.Turn{
		{At: at, Text: "fix /src/app/x.go", EndedAt: &end,
			Response: "Fixed /src/app/x.go:\n```go\nfunc Code() {}\n```\nKey ghp_" + strings.Repeat("a1B2", 9)},
		{At: end.Add(time.Minute), Automatic: true, EndedAt: &end},
		{At: end.Add(2 * time.Minute), Text: "and the tests"}, // interrupted
	}
	repos := map[string]RepoInfo{"/src/app": app}

	p := only(t, s, contextFor(repos))
	want := []Turn{
		{StartedAt: at, EndedAt: &end, Prompt: "fix <repo:github.com/acme/app>/x.go",
			Response: "Fixed <repo:github.com/acme/app>/x.go:\n[go code omitted: 1 line]\nKey [REDACTED:github-token]"},
		{StartedAt: end.Add(time.Minute), EndedAt: &end, Automatic: true},
		{StartedAt: end.Add(2 * time.Minute), Prompt: "and the tests"},
	}
	if !reflect.DeepEqual(p.Turns, want) {
		t.Errorf("turns = %+v\nwant %+v", p.Turns, want)
	}

	withheld := app
	withheld.Prompts = false
	p = only(t, s, contextFor(map[string]RepoInfo{"/src/app": withheld}))
	for i := range want {
		want[i].Prompt, want[i].Response = "", ""
	}
	if !p.PromptsWithheld || !reflect.DeepEqual(p.Turns, want) {
		t.Errorf("withheld: turns = %+v\nwant only their timing", p.Turns)
	}
}

// A skill the developer typed is sent on the turn it started, also when
// prompts are withheld; the ones the model loads are tool calls instead.
func TestBuildSendsTypedSkills(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	ts := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
	lines := []string{
		`{"type":"user","timestamp":"` + ts(400*time.Millisecond) + `","message":{"content":"<command-message>db-migration</command-message>\n<command-name>/db-migration</command-name>\n<command-args>add a column</command-args>"}}`,
		`{"type":"user","timestamp":"` + ts(500*time.Millisecond) + `","isMeta":true,"message":{"content":"Base directory for this skill: /src/app/.claude/skills/db-migration"}}`,
		`{"type":"user","timestamp":"` + ts(2*time.Minute) + `","isMeta":true,"sourceToolUseID":"toolu_1","message":{"content":"Base directory for this skill: /src/app/.claude/skills/db-migration"}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := session()
	s.Turns = []report.Turn{
		{At: at, Text: "/db-migration add a column"}, // hook times are whole seconds
		{At: at.Add(time.Minute), Text: "now run it"},
	}
	s.Usage = &usage.Tracker{}
	if err := s.Usage.Update(usage.ClaudeTranscript, transcript, time.Time{}); err != nil {
		t.Fatal(err)
	}
	withheld := app
	withheld.Prompts = false
	p := only(t, s, contextFor(map[string]RepoInfo{"/src/app": withheld}))
	want := []Turn{{StartedAt: at, Skill: "db-migration"}, {StartedAt: at.Add(time.Minute)}}
	if !reflect.DeepEqual(p.Turns, want) {
		t.Errorf("turns = %+v\nwant %+v", p.Turns, want)
	}

	// If the hooks missed the command's turn, no other turn gets its skill.
	s.Turns = []report.Turn{{At: at.Add(-time.Minute), Text: "fix the tests"}}
	p = only(t, s, contextFor(map[string]RepoInfo{"/src/app": withheld}))
	if p.Turns[0].Skill != "" {
		t.Errorf("skill %q on a turn that isn't its command", p.Turns[0].Skill)
	}
}

// Turns stored with the system reminders an agent added to the prompt are
// sent without them; one with nothing else is the agent's, not the person's.
func TestBuildCutsSystemRemindersFromStoredPrompts(t *testing.T) {
	s := session()
	reminder := "<system-reminder>\nWorkspace path: /src/app-wt\nWorkspace name: app-wt\n</system-reminder>\n"
	s.Turns = []report.Turn{{At: at, Text: reminder + "fix it"}, {At: at, Text: reminder}}
	p := only(t, s, contextFor(map[string]RepoInfo{"/src/app": app}))
	want := []Turn{{StartedAt: at, Prompt: "fix it"}, {StartedAt: at, Automatic: true}}
	if !reflect.DeepEqual(p.Turns, want) {
		t.Errorf("turns = %+v, want %+v", p.Turns, want)
	}
}

// A session that worked in several repositories lists them all in one
// payload, whatever they're configured with: a developer reports to one
// organization. Any of them opting out of prompts withholds them.
func TestBuildAcrossRepositories(t *testing.T) {
	s := &report.Session{
		ID: "s1", Agent: "claude-code", StartedAt: at, EndedAt: at, Root: "/src/app",
		Turns: []report.Turn{{At: at, Text: "port the fix from /src/client-api to /src/lib"}},
		Tools: []report.Tool{
			{At: at, Name: "Edit", Root: "/src/client-api", File: "/src/client-api/fix.go"},
			{At: at, Name: "Bash", Root: "/src/app", Command: "cp /src/client-api/fix.go /src/lib/fix.go"},
			{At: at, Name: "Edit", Root: "/src/lib", File: "/src/lib/fix.go"},
			{At: at, Name: "Edit", Root: "/src/scratch", File: "/src/scratch/notes.go"},
		},
		AILinesByRoot: map[string]map[string]int{"/src/client-api": {"fix.go": 2}, "/src/lib": {"fix.go": 4}},
		Attribution: &report.Attribution{Commits: []report.Commit{
			{Root: "/src/client-api", SHA: "c1", Pushed: true, Files: []report.File{{Path: "fix.go", Lines: []report.Range{{Start: 1, End: 2, Class: attribution.Exact}}}}, Kept: []report.Span{{Start: 0, End: 1}}},
			{Root: "/src/lib", SHA: "l1", Pushed: true, Files: []report.File{{Path: "fix.go", Lines: []report.Range{{Start: 1, End: 4, Class: attribution.Exact}}}}, Kept: []report.Span{{Start: 2, End: 5}}},
		}},
	}
	repos := map[string]RepoInfo{
		"/src/app":        {Slug: "github.com/acme/app", Prompts: true},
		"/src/lib":        {Slug: "github.com/acme/lib", Prompts: true, AuthorEmail: "me@acme.com"},
		"/src/client-api": {Slug: "github.com/client/api", Prompts: true, AuthorEmail: "me@client.com"},
		// /src/scratch has no origin: not identifiable, never listed.
		"/src/scratch": {Prompts: true},
	}
	p := only(t, s, contextFor(repos))
	if want := []Repo{
		{Repo: "github.com/acme/app"},
		{Repo: "github.com/client/api", AILines: 2, AILinesKept: 2},
		{Repo: "github.com/acme/lib", AILines: 4, AILinesKept: 4},
	}; !reflect.DeepEqual(p.Repos, want) {
		t.Errorf("repos = %+v, want %+v", p.Repos, want)
	}
	if len(p.Commits) != 2 || p.AuthorEmail != "me@client.com" {
		t.Errorf("commits %+v, author %q", p.Commits, p.AuthorEmail)
	}
	if want := "port the fix from <repo:github.com/client/api> to <repo:github.com/acme/lib>"; len(p.Turns) != 1 || p.Turns[0].Prompt != want {
		t.Errorf("prompts = %+v, want %q", p.Turns, want)
	}
	if p.Tools[3].Repo != "" || p.Tools[3].File != "" {
		t.Errorf("unidentified repository's tool = %+v", p.Tools[3])
	}

	// Any repository the session worked in can withhold prompts, even one
	// that isn't identifiable.
	for _, root := range []string{"/src/client-api", "/src/scratch"} {
		optOut := repos[root]
		optOut.Prompts = false
		ctx := contextFor(repos)
		ctx.Repo = func(r string) RepoInfo {
			if r == root {
				return optOut
			}
			return repos[r]
		}
		if p := only(t, s, ctx); !p.PromptsWithheld || hasText(p) {
			t.Errorf("%s opts out: prompts = %+v", root, p.Turns)
		}
	}
}

// Worktrees of one repository are one entry in repos, each file relative to
// its own worktree.
func TestBuildMergesWorktreesOfARepository(t *testing.T) {
	s := &report.Session{ID: "s1", Agent: "claude-code", StartedAt: at, EndedAt: at, Root: "/src/app",
		Tools: []report.Tool{
			{At: at, Name: "Edit", Root: "/src/app", File: "/src/app/a.go"},
			{At: at, Name: "Edit", Root: "/src/app-wt", File: "/src/app-wt/pkg/b.go"},
		},
		AILinesByRoot: map[string]map[string]int{"/src/app": {"a.go": 1}, "/src/app-wt": {"pkg/b.go": 2}},
	}
	p := only(t, s, contextFor(map[string]RepoInfo{"/src/app": app, "/src/app-wt": app}))
	if want := []Repo{{Repo: app.Slug, AILines: 3}}; !reflect.DeepEqual(p.Repos, want) {
		t.Errorf("repos = %+v, want %+v", p.Repos, want)
	}
	if p.Tools[0].File != "a.go" || p.Tools[1].File != "pkg/b.go" {
		t.Errorf("tools = %+v", p.Tools)
	}
}

// A repository inside another (vendored, say) is masked as itself, even when
// the session worked in the outer one first.
func TestBuildMasksNestedRepository(t *testing.T) {
	s := session()
	s.Tools = []report.Tool{
		{At: at, Name: "Bash", Root: "/src/app", Command: "make"},
		{At: at, Name: "Bash", Root: "/src/app/vendor/lib", Command: "cd /src/app/vendor/lib && cat /src/app/go.mod"},
	}
	lib := app
	lib.Slug = "github.com/acme/lib"
	p := only(t, s, contextFor(map[string]RepoInfo{"/src/app": app, "/src/app/vendor/lib": lib}))
	if want := "cd <repo:github.com/acme/lib> && cat <repo:github.com/acme/app>/go.mod"; p.Tools[1].Command != want {
		t.Errorf("command = %q, want %q", p.Tools[1].Command, want)
	}
}

// A session started in a directory holding repositories lists them in the
// order it worked in them, and masks that directory as <project>; one that
// worked in no identifiable repository isn't sent.
func TestBuildOutsideRepository(t *testing.T) {
	s := &report.Session{ID: "s1", Agent: "claude-code", StartedAt: at, EndedAt: at,
		Tools: []report.Tool{
			{At: at, Name: "Bash", Command: "ls /work /work/b"},
			{At: at, Name: "Edit", Root: "/work/b", File: "/work/b/x.go"},
			{At: at, Name: "Edit", Root: "/work/a", File: "/work/a/y.go"},
		},
	}
	ctx := contextFor(map[string]RepoInfo{
		"/work/a": {Slug: "github.com/acme/a", Prompts: true},
		"/work/b": {Slug: "github.com/acme/b", Prompts: true},
	})
	ctx.ProjectDir = "/work"
	p := only(t, s, ctx)
	if len(p.Repos) != 2 || p.Repos[0].Repo != "github.com/acme/b" || p.Repos[1].Repo != "github.com/acme/a" {
		t.Errorf("repos = %+v, want b then a", p.Repos)
	}
	if want := "ls <project> <repo:github.com/acme/b>"; p.Tools[0].Command != want || p.Tools[0].Repo != "" {
		t.Errorf("tool = %+v, want command %q and no repo", p.Tools[0], want)
	}

	s.Tools = s.Tools[:1]
	if p, ok := Build(s, ctx); ok {
		t.Errorf("payload = %+v, want none", p)
	}
}

// A session with no turn, tool call or model request isn't sent; one with
// any of them is.
func TestBuildSkipsEmptySessions(t *testing.T) {
	ctx := contextFor(map[string]RepoInfo{"/src/app": app})
	s := &report.Session{ID: "s1", Agent: "claude-code", StartedAt: at, EndedAt: at, Root: "/src/app", Ended: true}
	if p, ok := Build(s, ctx); ok {
		t.Errorf("payload = %+v, want none", p)
	}
	s.Usage = &usage.Tracker{}
	tr := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(tr, []byte(`{"type":"assistant","requestId":"r1","message":{"id":"m1","model":"claude-test","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n"), 0o600)
	if p, ok := Build(s, ctx); ok {
		t.Errorf("payload with no requests read = %+v, want none", p)
	}
	s.Usage.Update(usage.ClaudeTranscript, tr, time.Time{})
	only(t, s, ctx)

	s.Usage = nil
	s.Turns = []report.Turn{{At: at, Text: "hi"}}
	only(t, s, ctx)

	// Once the server has the session, an empty one replaces it.
	s.Turns = nil
	s.Delivery = &report.Delivery{Hash: "h", SentAt: at, Rejected: "bad"}
	if p, ok := Build(s, ctx); ok {
		t.Errorf("payload for a rejected session = %+v, want none", p)
	}
	s.Delivery.Rejected = ""
	if p := only(t, s, ctx); len(p.Usage) != 0 {
		t.Errorf("usage = %+v, want none", p.Usage)
	}
}

// The last activity is the latest prompt, reply or tool call, not the
// session's end; a session with none has none.
func TestBuildSendsLastActivity(t *testing.T) {
	ctx := contextFor(map[string]RepoInfo{"/src/app": app})
	reply := at.Add(5 * time.Minute)
	s := &report.Session{ID: "s1", Agent: "claude-code", Root: "/src/app",
		StartedAt: at, EndedAt: at.Add(72 * time.Hour), Ended: true,
		Turns: []report.Turn{{At: at, Text: "fix it", EndedAt: &reply}},
		Tools: []report.Tool{{At: at.Add(4 * time.Minute), Name: "Edit", Root: "/src/app", File: "/src/app/x.go"}},
	}
	if p := only(t, s, ctx); p.LastActivityAt == nil || !p.LastActivityAt.Equal(reply) {
		t.Errorf("last activity = %v, want the reply at %v", p.LastActivityAt, reply)
	}
	s.Tools = append(s.Tools, report.Tool{At: at.Add(6 * time.Minute), Name: "Read", Root: "/src/app"})
	if p := only(t, s, ctx); p.LastActivityAt == nil || !p.LastActivityAt.Equal(at.Add(6*time.Minute)) {
		t.Errorf("last activity = %v, want the last tool call", p.LastActivityAt)
	}
	// A session with only an automatic turn has no activity of the
	// developer's: it's sent without one.
	s.Turns = []report.Turn{{At: at, Automatic: true, EndedAt: &reply}}
	s.Tools = []report.Tool{{At: at.Add(time.Minute), Name: "Read", Root: "/src/app"}}
	if p := only(t, s, ctx); p.LastActivityAt != nil {
		t.Errorf("last activity of a session with none = %v, want nil", p.LastActivityAt)
	}
}

func TestRepoSlug(t *testing.T) {
	for in, want := range map[string]string{
		// GitHub
		"git@github.com:acme/app.git":                "github.com/acme/app",
		"git@github.com:acme/app":                    "github.com/acme/app",
		"https://github.com/acme/app.git":            "github.com/acme/app",
		"https://github.com/acme/app/":               "github.com/acme/app",
		"https://github.com/acme/app.git/":           "github.com/acme/app",
		"https://x-token:secret@github.com/acme/app": "github.com/acme/app",
		"https://x:p@ss@github.com/acme/app":         "github.com/acme/app",
		"https://GitHub.com/Acme/App":                "github.com/Acme/App",
		"ssh://git@github.com/acme/app.git":          "github.com/acme/app",
		"ssh://git@ssh.github.com:443/acme/app.git":  "github.com/acme/app",
		"git+ssh://git@github.com/acme/app.git":      "github.com/acme/app",
		"git://github.com/acme/app.git":              "github.com/acme/app",
		"https://github.com/acme/app.git?foo=1#bar":  "github.com/acme/app",
		"https://github.com//acme/app":               "github.com/acme/app",
		"https://github.com/":                        "",
		"https://github.com":                         "",
		// GitHub Enterprise Server
		"git@ghe.example.com:acme/app.git":          "ghe.example.com/acme/app",
		"https://ghe.example.com:8443/acme/app.git": "ghe.example.com/acme/app",
		// GitLab, with subgroups, self-hosted and under a path prefix
		"git@gitlab.com:group/sub/repo.git":                      "gitlab.com/group/sub/repo",
		"https://oauth2:glpat-xyz@gitlab.com/group/sub/repo.git": "gitlab.com/group/sub/repo",
		"ssh://git@altssh.gitlab.com:443/group/repo.git":         "gitlab.com/group/repo",
		"ssh://git@gitlab.example.com/group/sub/repo":            "gitlab.example.com/group/sub/repo",
		"ssh://git@gitlab.example.com:2222/group/sub/repo.git":   "gitlab.example.com/group/sub/repo",
		"https://example.com/gitlab/group/repo.git":              "example.com/gitlab/group/repo",
		"git@[gitlab.example.com]:group/repo.git":                "gitlab.example.com/group/repo",
		// Bitbucket Cloud and Data Center (whose HTTPS URLs add scm/, kept as is)
		"git@bitbucket.org:workspace/repo.git":               "bitbucket.org/workspace/repo",
		"https://user@bitbucket.org/workspace/repo.git":      "bitbucket.org/workspace/repo",
		"ssh://git@bitbucket.example.com:7999/proj/repo.git": "bitbucket.example.com/proj/repo",
		"https://bitbucket.example.com/scm/proj/repo.git":    "bitbucket.example.com/scm/proj/repo",
		// Azure DevOps Services, in all its URL forms
		"https://dev.azure.com/acme/Web/_git/app":                      "dev.azure.com/acme/Web/app",
		"https://acme@dev.azure.com/acme/Web/_git/app":                 "dev.azure.com/acme/Web/app",
		"https://dev.azure.com/acme/Web/_git/app/":                     "dev.azure.com/acme/Web/app",
		"https://dev.azure.com/acme/_git/app":                          "dev.azure.com/acme/app/app",
		"https://dev.azure.com/acme/Web/_git/_optimized/app":           "dev.azure.com/acme/Web/app",
		"https://dev.azure.com/acme/My%20Project/_git/app":             "dev.azure.com/acme/My Project/app",
		"git@ssh.dev.azure.com:v3/acme/Web/app":                        "dev.azure.com/acme/Web/app",
		"git@ssh.dev.azure.com:v3/acme/My%20Project/app":               "dev.azure.com/acme/My Project/app",
		"ssh://git@ssh.dev.azure.com/v3/acme/Web/app":                  "dev.azure.com/acme/Web/app",
		"https://acme.visualstudio.com/Web/_git/app":                   "dev.azure.com/acme/Web/app",
		"https://acme.visualstudio.com/DefaultCollection/Web/_git/app": "dev.azure.com/acme/Web/app",
		"https://Acme.VisualStudio.com/_git/app":                       "dev.azure.com/acme/app/app",
		"acme@vs-ssh.visualstudio.com:v3/acme/Web/app":                 "dev.azure.com/acme/Web/app",
		"https://dev.azure.com/acme/Web/_git":                          "dev.azure.com/acme/Web/_git",
		"https://dev.azure.com/acme/Web/app":                           "dev.azure.com/acme/Web/app",
		// Azure DevOps Server keeps the same path over SSH and HTTPS
		"https://tfs.example.com/tfs/Coll/Web/_git/app":  "tfs.example.com/tfs/Coll/Web/_git/app",
		"ssh://tfs.example.com:22/tfs/Coll/Web/_git/app": "tfs.example.com/tfs/Coll/Web/_git/app",
		// local remotes
		"/tmp/e2e/origin.git":     "",
		"../origin":               "",
		"./origin":                "",
		"origin/repo":             "",
		"~/src/origin.git":        "",
		"file:///srv/git/app.git": "",
		"file://srv/git/app.git":  "",
		"":                        "",
	} {
		if got := RepoSlug(in, nil); got != want {
			t.Errorf("RepoSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRepoSlugSSHAlias(t *testing.T) {
	aliases := map[string]string{"github-work": "github.com", "gh": "GitHub.com"}
	resolve := func(alias string) string { return aliases[alias] }
	for in, want := range map[string]string{
		"git@github-work:acme/app.git":      "github.com/acme/app",
		"ssh://git@gh/acme/app.git":         "github.com/acme/app",
		"git@gitlab.example.com:group/repo": "gitlab.example.com/group/repo", // not an alias
		"https://github-work/acme/app.git":  "github-work/acme/app",          // not SSH
	} {
		if got := RepoSlug(in, resolve); got != want {
			t.Errorf("RepoSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// A skill's name is chosen by the model: what doesn't look like one isn't
// sent, and what does is redacted.
func TestBuildSendsOnlySkillNames(t *testing.T) {
	ctx := contextFor(map[string]RepoInfo{"/src/app": app})
	token := "ghp_" + strings.Repeat("a1B2", 9)
	cases := map[string]string{
		"db-migration":                   "db-migration",
		"plugin:pdf":                     "plugin:pdf",
		"apps/web:deploy":                "apps/web:deploy",
		"/Users/me/app/.claude/skills/x": "",
		"deploy the app to prod":         "",
		strings.Repeat("x", 101):         "",
		token:                            "[REDACTED:github-token]",
	}
	for in, want := range cases {
		s := &report.Session{ID: "s1", Agent: "claude-code", Root: "/src/app", StartedAt: at, EndedAt: at,
			Tools: []report.Tool{{At: at, Name: "Skill", Root: "/src/app", Skill: in}}}
		if got := only(t, s, ctx).Tools[0].Skill; got != want {
			t.Errorf("skill %q sent as %q, want %q", in, got, want)
		}
	}
}

// A turn has a typed skill only if its prompt typed it: Claude Code as the
// command, Codex as a mention anywhere.
func TestTyped(t *testing.T) {
	cases := []struct {
		agent, prompt, name string
		want                bool
	}{
		{"claude-code", "/greet world", "greet", true},
		{"claude-code", "  /greet", "greet", true},
		{"claude-code", "/greeting", "greet", false},
		{"claude-code", "please /greet", "greet", false},
		{"claude-code", "/plugin:review now", "plugin:review", true},
		{"codex", "$greet world", "greet", true},
		{"codex", "use $greet.", "greet", true},
		{"codex", "use $greeting, then $greet", "greet", true},
		{"codex", "use $greeting", "greet", false},
		{"codex", "greet world", "greet", false},
		{"cursor", "/greet", "greet", false},
	}
	for _, c := range cases {
		if got := typed(c.agent, c.prompt, c.name); got != c.want {
			t.Errorf("typed(%q, %q, %q) = %v, want %v", c.agent, c.prompt, c.name, got, c.want)
		}
	}
}
