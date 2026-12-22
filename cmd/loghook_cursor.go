package cmd

import (
	"os"
	"path/filepath"
)

// claimCursorEvent claims a Grok Build event (see claimReceipt) by its whole payload,
// the same in every copy. The desktop app reuses a tool_use_id for several calls.
func claimCursorEvent(dir, logName string, payload []byte) (*os.File, func(), bool, error) {
	return claimReceipt(filepath.Join(dir, "cursor-receipts"), append([]byte(logName+"\x00"), payload...))
}
