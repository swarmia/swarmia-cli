package report

import (
	"runtime/debug"
	"slices"

	"github.com/swarmia/swarmia-cli/internal/errlog"
)

// Codes for the stages that recover from panics. They are fixed strings: the
// panic value may contain user data.
const (
	FailedFold        = "panic_fold"
	FailedUsage       = "panic_usage"
	FailedAttribution = "panic_attribute"
	FailedPayload     = "panic_payload"
)

// stageHook, if set, runs before and after every stage Try guards. Tests use
// it to make a stage panic.
var stageHook func(code string, s *Session, after bool)

// Try runs one stage of processing on the session. If the stage panics, Try
// recovers, records code in s.Failed, logs the panic and returns false;
// otherwise it removes code from s.Failed. A stage must not leave state shared
// with other sessions half-written when it panics.
func (s *Session) Try(code string, stage func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil && r != errCommitsPanicked { // ok stays false
			errlog.Panic(code, s.ID, r, debug.Stack())
		}
		s.setFailed(code, !ok)
	}()
	if stageHook != nil {
		stageHook(code, s, false)
	}
	stage()
	if stageHook != nil {
		stageHook(code, s, true)
	}
	return true
}

// setFailed adds code to s.Failed, or removes it.
func (s *Session) setFailed(code string, failed bool) {
	s.Failed = slices.DeleteFunc(s.Failed, func(c string) bool { return c == code })
	if failed {
		s.Failed = append(s.Failed, code)
	}
	if len(s.Failed) == 0 {
		s.Failed = nil
	}
}
