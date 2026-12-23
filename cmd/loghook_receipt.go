package cmd

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/fslock"
)

// eventClaims holds how to claim an event of each agent that may deliver it through
// several hooks: its own, Claude Code's, and those of the project and the user.
var eventClaims = map[*agent.Agent]func(dir, logName string, payload []byte) (receipt *os.File, release func(), recorded bool, err error){
	agent.Copilot: claimCopilotEvent,
	agent.Cursor:  claimCursorEvent,
}

// claimReceipt serializes copies of the event that key identifies, including any
// shell snapshots. A receipt is marked only after the log append succeeds and
// survives the log being folded between calls.
func claimReceipt(dir string, key []byte) (*os.File, func(), bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, false, fmt.Errorf("creating event receipts: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256(key))), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, false, fmt.Errorf("opening event receipt: %w", err)
	}
	unlock, err := fslock.Lock(f)
	if err != nil {
		f.Close()
		return nil, nil, false, fmt.Errorf("locking event receipt: %w", err)
	}
	release := func() {
		unlock()
		f.Close()
	}
	info, err := f.Stat()
	if err != nil {
		release()
		return nil, nil, false, fmt.Errorf("checking event receipt: %w", err)
	}
	if info.Size() != 0 {
		release()
		return nil, nil, true, nil
	}
	return f, release, false, nil
}
