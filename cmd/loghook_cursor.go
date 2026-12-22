package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/swarmia/swarmia-cli/internal/agent"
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
	if ev.Name == "PreToolUse" {
		_ = store.BeforeEdit(id, t.File) // if it fails, the call's end finds nothing saved
		return
	}
	pre, ok := store.Load(id)
	if ok {
		settle = settleClaimed(store, id)
	}
	if t.Status != agent.StatusOK {
		return
	}
	// A replacement may end inside a line, whose rest the payload doesn't have.
	needed := t.BeforeUnknown || t.Replace != nil && !strings.HasSuffix(t.Replace.New, "\n")
	root, change, err := store.Edited(pre, t.File, func(before string) (string, error) { return contentAfter(t, before) })
	switch {
	case root == "":
		return
	case err != nil:
		if needed {
			rec.Snapshot = events.SnapshotNoOriginal
		}
		return
	case len(change.Hunks) == 0 || !t.BeforeUnknown && t.Replace == nil:
		return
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

// contentAfter is the file's content after the edit. It is read from the file unless the
// payload has the edit, and the edit fits what the file held before.
func contentAfter(t agent.Tool, before string) (string, error) {
	if t.Content != nil {
		return *t.Content, nil
	}
	if r := t.Replace; r != nil && r.Old != "" && strings.Contains(before, r.Old) {
		n := 1
		if r.All {
			n = -1
		}
		return strings.Replace(before, r.Old, r.New, n), nil
	}
	return snapshot.ReadFile(t.File)
}
