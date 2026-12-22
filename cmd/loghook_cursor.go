package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

// claimCursorEvent claims a Grok Build event (see claimReceipt) by its whole payload,
// the same in every copy. The desktop app reuses a tool_use_id for several calls.
func claimCursorEvent(dir, logName string, payload []byte) (*os.File, func(), bool, error) {
	return claimReceipt(filepath.Join(dir, "cursor-receipts"), append([]byte(logName+"\x00"), payload...))
}

// snapshotEdit brackets a call of an edit tool: it saves the file's content before, and
// records on rec the lines it changed, unless the payload says as much itself.
func snapshotEdit(store snapshot.Store, ev agent.Event, rec *events.Record) (settle func(logged bool)) {
	settle = func(bool) {}
	t := ev.Tool
	id := snapshot.EditID(t.File, t.UseID)
	defer store.LockEdits()()
	if ev.Name == "PreToolUse" {
		_ = store.BeforeEdit(id, t.File) // if it fails, the call's end finds nothing saved
		return
	}
	pre, ok := store.Load(id)
	if ok {
		settle = settleClaimed(store, id)
	}
	// The CLI reports a failed edit as a call that ended, with a message for a result. In
	// case the message is about something else, see whether the file has the edit.
	unsure := t.Status == agent.StatusFailed && ev.Name == "PostToolUse" && (t.Content != nil || t.Replace != nil)
	if t.Status != agent.StatusOK && !unsure {
		return
	}
	// A replacement may end inside a line, whose rest the payload doesn't have.
	needed := t.BeforeUnknown || t.Replace != nil && !strings.HasSuffix(t.Replace.New, "\n")
	if t.File == "" {
		if needed {
			rec.Snapshot = events.SnapshotNoOriginal
		}
		return
	}
	root, change, err := store.Edited(pre, t.File, func(before string) (string, bool, error) {
		after, read, err := contentAfter(t, before)
		if unsure && err == nil {
			if now, rerr := snapshot.ReadFile(t.File); read || rerr != nil || now != after {
				err = errNotApplied
			}
		}
		return after, read, err
	})
	switch {
	case root == "" || unsure && err != nil:
		return
	case err != nil:
		if needed && (t.Edits || pre != nil) {
			rec.Snapshot = events.SnapshotNoOriginal
		}
		return
	case len(change.Hunks) == 0:
		if t.Edits && !unsure {
			rec.Snapshot = events.SnapshotUnchanged // so its payload isn't read for the edit
		}
		return
	case !unsure && t.Edits && !t.BeforeUnknown && t.Replace == nil &&
		len(agent.Lookup(rec.Agent).Edits(rec.Event, attribution.Within(root))) > 0:
		return // the payload has the lines
	}
	fc := events.FileChange{Path: change.Path}
	if rec.Git == nil || root != rec.Git.Root {
		fc.Root = root
	}
	for _, h := range change.Hunks {
		fc.Hunks = append(fc.Hunks, h.Encode())
	}
	fc.Hunks = events.JoinReplaced(fc.Hunks)
	rec.Changes = []events.FileChange{fc}
	return
}

var errNotApplied = errors.New("the file doesn't have the edit")

// contentAfter is the file's content after the edit. It is read from the file unless the
// payload has the edit, in a form we know, and the edit fits what the file held before.
func contentAfter(t agent.Tool, before string) (after string, read bool, err error) {
	if t.Content != nil {
		return *t.Content, false, nil
	}
	if r := t.Replace; r != nil && r.Old != "" {
		old, text := r.Old, r.New
		if strings.Contains(before, "\r\n") && strings.Contains(before, crlf(old)) {
			old, text = crlf(old), crlf(text) // the payload has LF
		}
		if strings.Contains(before, old) {
			n := 1
			if r.All {
				n = -1
			}
			return strings.Replace(before, old, text, n), false, nil
		}
	}
	after, err = snapshot.ReadFile(t.File)
	return after, true, err
}

func crlf(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}
