package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/swarmia/swarmia-cli/internal/fslock"
)

// claimCopilotEvent serializes copies of one event, including any shell
// snapshots. A receipt is marked only after the log append succeeds and
// survives the log being folded between calls.
func claimCopilotEvent(dir, logName string, payload []byte) (*os.File, func(), bool, error) {
	var event struct {
		Name      string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
		ToolUseID string `json:"tool_use_id"`
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(payload, &event) != nil || event.Name == "" || event.SessionID == "" {
		return nil, nil, false, nil
	}
	if event.ToolUseID != "" {
		// The tool call ID identifies the event even if timestamps differ.
		event.Timestamp = ""
	} else if event.Timestamp == "" {
		return nil, nil, false, nil // no stable identity for this event
	}
	key, err := json.Marshal([]string{logName, event.Name, event.SessionID, event.ToolUseID, event.Timestamp})
	if err != nil {
		return nil, nil, false, err
	}
	dir = filepath.Join(dir, "copilot-receipts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, false, fmt.Errorf("creating Copilot event receipts: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256(key))), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, false, fmt.Errorf("opening Copilot event receipt: %w", err)
	}
	unlock, err := fslock.Lock(f)
	if err != nil {
		f.Close()
		return nil, nil, false, fmt.Errorf("locking Copilot event receipt: %w", err)
	}
	release := func() {
		unlock()
		f.Close()
	}
	info, err := f.Stat()
	if err != nil {
		release()
		return nil, nil, false, fmt.Errorf("checking Copilot event receipt: %w", err)
	}
	if info.Size() != 0 {
		release()
		return nil, nil, true, nil
	}
	return f, release, false, nil
}
