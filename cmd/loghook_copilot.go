package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// claimCopilotEvent claims a Copilot event (see claimReceipt).
//
// Copilot stamps an event once: every hook it runs for the event, from
// .github/hooks or .claude, gets the same timestamp (CLI 1.0.112), so the
// timestamp tells copies of an event without a tool call ID from a later,
// identical one, such as the same prompt sent again.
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
		event.Timestamp = "" // the tool call ID identifies it
	} else if event.Timestamp == "" {
		return nil, nil, false, nil // no stable identity for this event
	}
	key, err := json.Marshal([]string{logName, event.Name, event.SessionID, event.ToolUseID, event.Timestamp})
	if err != nil {
		return nil, nil, false, err
	}
	return claimReceipt(filepath.Join(dir, "copilot-receipts"), key)
}
