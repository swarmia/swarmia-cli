package deliver

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/payload"
	"github.com/swarmia/swarmia-cli/internal/report"
)

var now = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// server is a fake ingest endpoint recording what it receives. reply decides
// the response for each request; by default every session is accepted.
type server struct {
	mu       sync.Mutex
	requests []Request
	reply    func(req Request, w http.ResponseWriter)
	srv      *httptest.Server
}

func newServer(t *testing.T) *server {
	s := &server{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/cli/sessions" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		if r.Header.Get("Content-Encoding") != "gzip" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers: %v", r.Header)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "swarmia-cli/") {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var req Request
		if err := json.NewDecoder(zr).Decode(&req); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		reply := s.reply
		s.mu.Unlock()
		if reply == nil {
			reply = acceptAll
		}
		reply(req, w)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func acceptAll(req Request, w http.ResponseWriter) {
	var resp Response
	for _, p := range req.Sessions {
		resp.Results = append(resp.Results, Result{SessionID: p.SessionID, Status: "accepted"})
	}
	json.NewEncoder(w).Encode(resp)
}

func (s *server) sessionsSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, r := range s.requests {
		for _, p := range r.Sessions {
			ids = append(ids, p.SessionID)
		}
	}
	return ids
}

func (s *server) opts(t *testing.T, at time.Time) Options {
	return Options{Endpoint: s.srv.URL + "/cli", Token: "tok", CLIVersion: "test", StateDir: t.TempDir(), Now: at,
		Context: payload.Context{Prompts: true, Repo: func(string) payload.RepoInfo {
			return payload.RepoInfo{Slug: "github.com/acme/app", Prompts: true}
		}}}
}

func sess(id string, ended bool) *report.Session {
	return &report.Session{ID: id, Agent: "claude-code", StartedAt: now, EndedAt: now, Ended: ended, Root: "/repo",
		Turns: []report.Turn{{At: now, Text: "hello " + id}}}
}

func TestNoTokenSendsNothing(t *testing.T) {
	srv := newServer(t)
	o := srv.opts(t, now)
	o.Token = ""
	out, err := Deliver([]*report.Session{sess("a", true)}, o)
	if err != nil || out.Skipped == "" || len(srv.sessionsSent()) != 0 {
		t.Errorf("out=%+v err=%v sent=%v", out, err, srv.sessionsSent())
	}
}

// A session in no repository Swarmia could know isn't sent.
func TestSessionOutsideRepositoriesIsNotSent(t *testing.T) {
	srv := newServer(t)
	s := sess("a", true)
	s.Root = ""
	out, err := Deliver([]*report.Session{s}, srv.opts(t, now))
	if err != nil || out.Sent != 0 || len(srv.sessionsSent()) != 0 {
		t.Errorf("out=%+v err=%v sent=%v", out, err, srv.sessionsSent())
	}
}

func TestSendsChangedSessionsOnce(t *testing.T) {
	srv := newServer(t)
	a, b := sess("a", true), sess("b", false)
	o := srv.opts(t, now)

	out, err := Deliver([]*report.Session{a, b}, o)
	if err != nil || out.Accepted != 2 || len(srv.requests) != 1 {
		t.Fatalf("first run: out=%+v err=%v requests=%d", out, err, len(srv.requests))
	}
	if srv.requests[0].SchemaVersion != SchemaVersion || a.Delivery == nil || a.Delivery.Rejected != "" {
		t.Errorf("request/delivery: %+v %+v", srv.requests[0].SchemaVersion, a.Delivery)
	}

	// Unchanged: nothing to send.
	if out, _ := Deliver([]*report.Session{a, b}, o); out.Sent != 0 {
		t.Errorf("unchanged sessions resent: %+v", out)
	}

	// Both change. b is still going and was sent moments ago: throttled. a
	// has ended: sent.
	a.Turns = append(a.Turns, report.Turn{At: now, Text: "more"})
	b.Turns = append(b.Turns, report.Turn{At: now, Text: "more"})
	o.Now = now.Add(time.Minute)
	Deliver([]*report.Session{a, b}, o)
	if got := srv.sessionsSent(); strings.Join(got, ",") != "a,b,a" {
		t.Errorf("sent = %v, want a,b then a", got)
	}
	// After the resend interval, b goes too.
	o.Now = now.Add(MinResendInterval + time.Minute)
	Deliver([]*report.Session{a, b}, o)
	if got := srv.sessionsSent(); strings.Join(got, ",") != "a,b,a,b" {
		t.Errorf("sent = %v, want b resent after the interval", got)
	}
}

func TestRejectedSessionsAreNotRetriedUntilChanged(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		var resp Response
		for _, p := range req.Sessions {
			r := Result{SessionID: p.SessionID, Status: "accepted"}
			if p.SessionID == "bad" {
				r = Result{SessionID: p.SessionID, Status: "rejected", Error: "repository not in organization"}
			}
			resp.Results = append(resp.Results, r)
		}
		json.NewEncoder(w).Encode(resp)
	}
	bad, good := sess("bad", true), sess("good", true)
	o := srv.opts(t, now)
	out, _ := Deliver([]*report.Session{bad, good}, o)
	if out.Rejected != 1 || out.Accepted != 1 || bad.Delivery.Rejected != "repository not in organization" {
		t.Errorf("out=%+v delivery=%+v", out, bad.Delivery)
	}
	if out, _ := Deliver([]*report.Session{bad, good}, o); out.Sent != 0 {
		t.Errorf("rejected session retried unchanged: %+v", out)
	}
}

// If the server does return per-session results, a session it left out is
// retried on the next run.
func TestMissingResultIsRetried(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) { w.Write([]byte(`{"results":[]}`)) }
	a := sess("a", true)
	o := srv.opts(t, now)
	Deliver([]*report.Session{a}, o)
	if a.Delivery != nil {
		t.Fatalf("marked delivered without a result: %+v", a.Delivery)
	}
	srv.reply = nil
	Deliver([]*report.Session{a}, o)
	if a.Delivery == nil || len(srv.sessionsSent()) != 2 {
		t.Errorf("not retried: delivery=%+v sent=%v", a.Delivery, srv.sessionsSent())
	}
}

func TestServerErrorsBackOff(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) { http.Error(w, "boom", http.StatusInternalServerError) }
	a := sess("a", true)
	o := srv.opts(t, now)
	if _, err := Deliver([]*report.Session{a}, o); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v", err)
	}
	if a.Delivery != nil {
		t.Error("failed attempt marked the session delivered")
	}
	// Inside the backoff window: skipped without a request.
	srv.reply = nil
	o.Now = now.Add(30 * time.Second)
	out, _ := Deliver([]*report.Session{a}, o)
	if out.Skipped == "" || len(srv.requests) != 1 {
		t.Errorf("didn't back off: %+v, %d requests", out, len(srv.requests))
	}
	// After it, it goes through and the backoff resets.
	o.Now = now.Add(2 * time.Minute)
	if out, err := Deliver([]*report.Session{a}, o); err != nil || out.Accepted != 1 {
		t.Errorf("after backoff: %+v %v", out, err)
	}
	if st := loadState(o.StateDir); st.Failures != 0 {
		t.Errorf("backoff not reset: %+v", st)
	}
}

func TestAuthFailureBacksOffLongAndRetryAfterIsHonoured(t *testing.T) {
	for _, tc := range []struct {
		status     int
		retryAfter string
		want       time.Duration
	}{
		{http.StatusUnauthorized, "", authBackoff},
		{http.StatusTooManyRequests, "120", 2 * time.Minute},
		{http.StatusServiceUnavailable, "", time.Minute},
	} {
		srv := newServer(t)
		srv.reply = func(req Request, w http.ResponseWriter) {
			if tc.retryAfter != "" {
				w.Header().Set("Retry-After", tc.retryAfter)
			}
			w.WriteHeader(tc.status)
		}
		o := srv.opts(t, now)
		Deliver([]*report.Session{sess("a", true)}, o)
		if got := loadState(o.StateDir).NextAttempt.Sub(now); got != tc.want {
			t.Errorf("HTTP %d: next attempt in %v, want %v", tc.status, got, tc.want)
		}
	}
}

// 413 splits the batch; a session too large on its own is rejected.
func TestTooLargeSplitsBatches(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		for _, p := range req.Sessions {
			if p.SessionID == "huge" || len(req.Sessions) > 2 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
		}
		acceptAll(req, w)
	}
	var sessions []*report.Session
	for i := range 4 {
		sessions = append(sessions, sess(fmt.Sprint("s", i), true))
	}
	huge := sess("huge", true)
	sessions = append(sessions, huge)

	out, err := Deliver(sessions, srv.opts(t, now))
	if err != nil {
		t.Fatal(err)
	}
	if out.Accepted != 4 || out.Rejected != 1 || huge.Delivery.Rejected != "payload too large" {
		t.Errorf("out=%+v huge=%+v", out, huge.Delivery)
	}
}

// refuseIf answers 400 to any request carrying a session for which bad is true.
func refuseIf(bad func(id string) bool) func(Request, http.ResponseWriter) {
	return refuseWith(http.StatusBadRequest, bad)
}

// refuseWith answers status to any request carrying a session for which bad is
// true.
func refuseWith(status int, bad func(id string) bool) func(Request, http.ResponseWriter) {
	return func(req Request, w http.ResponseWriter) {
		for _, p := range req.Sessions {
			if bad(p.SessionID) {
				http.Error(w, "invalid payload", status)
				return
			}
		}
		acceptAll(req, w)
	}
}

func manySessions(n int) []*report.Session {
	var sessions []*report.Session
	for i := range n {
		sessions = append(sessions, sess(fmt.Sprint("s", i), true))
	}
	return sessions
}

// A batch refused for its content is split down to the session at fault,
// which is rejected locally; the other sessions, in that batch and later ones,
// are delivered without a backoff.
func TestContentErrorRejectsOnlyTheBadSession(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseIf(func(id string) bool { return id == "s0" })
	sessions := manySessions(maxBatchSessions + 5)
	o := srv.opts(t, now)

	out, err := Deliver(sessions, o)
	if err != nil {
		t.Fatal(err)
	}
	if out.Accepted != len(sessions)-1 || out.Rejected != 1 || out.Sent != len(sessions) {
		t.Errorf("out = %+v", out)
	}
	if d := sessions[0].Delivery; d == nil || d.Rejected != "refused by the server (HTTP 400)" {
		t.Errorf("bad session delivery = %+v", d)
	}
	for _, s := range sessions[1:] {
		if s.Delivery == nil || s.Delivery.Rejected != "" {
			t.Errorf("%s delivery = %+v", s.ID, s.Delivery)
		}
	}
	if st := loadState(o.StateDir); st.Failures != 0 || !st.NextAttempt.IsZero() {
		t.Errorf("backoff scheduled: %+v", st)
	}

	// The rejected session isn't resent until it changes.
	o.Now = now.Add(time.Hour)
	if out, _ := Deliver(sessions, o); out.Sent != 0 {
		t.Errorf("rejected session resent unchanged: %+v", out)
	}
}

// When no request gets through, a content error may be about the request
// itself: no session is rejected, and the run backs off. After a few lone
// refusals, the rest of each batch is sent whole, once.
func TestContentErrorOnEveryRequestBacksOff(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseIf(func(string) bool { return true })
	sessions := manySessions(2*maxBatchSessions + 10)
	o := srv.opts(t, now)

	if _, err := Deliver(sessions, o); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v", err)
	}
	for _, s := range sessions {
		if s.Delivery != nil {
			t.Errorf("%s marked: %+v", s.ID, s.Delivery)
		}
	}
	// The first batch: 25, 12, 6, 3, then 1, 2, 1, 1 for three lone refusals,
	// then the three halves left over. One request each for the two later
	// batches.
	if n := len(srv.requests); n != 13 {
		t.Errorf("%d requests, want 13", n)
	}
	if st := loadState(o.StateDir); st.Failures != 1 || !st.NextAttempt.After(now) {
		t.Errorf("no backoff: %+v", st)
	}
}

// failingTransport fails every request, as a network error would.
type failingTransport struct{ calls int }

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return nil, errors.New("connection refused")
}

// Errors that aren't about the batch stop the run at the first batch and back
// off, without splitting it.
func TestRequestErrorsStopTheRun(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := newServer(t)
			srv.reply = func(req Request, w http.ResponseWriter) { w.WriteHeader(status) }
			o := srv.opts(t, now)
			sessions := manySessions(maxBatchSessions + 5)
			if _, err := Deliver(sessions, o); err == nil {
				t.Error("no error")
			}
			if n := len(srv.requests); n != 1 {
				t.Errorf("%d requests, want the run to stop after the first", n)
			}
			assertUnmarkedAndBackingOff(t, sessions, o)
		})
	}
	t.Run("network", func(t *testing.T) {
		srv := newServer(t)
		o := srv.opts(t, now)
		transport := &failingTransport{}
		o.Client = &http.Client{Transport: transport}
		sessions := manySessions(maxBatchSessions + 5)
		if _, err := Deliver(sessions, o); err == nil {
			t.Error("no error")
		}
		if transport.calls != 1 {
			t.Errorf("%d requests, want the run to stop after the first", transport.calls)
		}
		assertUnmarkedAndBackingOff(t, sessions, o)
	})
}

func assertUnmarkedAndBackingOff(t *testing.T, sessions []*report.Session, o Options) {
	t.Helper()
	for _, s := range sessions {
		if s.Delivery != nil {
			t.Errorf("%s marked: %+v", s.ID, s.Delivery)
		}
	}
	if st := loadState(o.StateDir); st.Failures != 1 || !st.NextAttempt.After(o.Now) {
		t.Errorf("no backoff: %+v", st)
	}
}

// assertDelivered checks that the sessions with the given ids are rejected
// and all the others are accepted.
func assertDelivered(t *testing.T, sessions []*report.Session, rejected ...string) {
	t.Helper()
	for _, s := range sessions {
		want := ""
		for _, id := range rejected {
			if s.ID == id {
				want = "refused by the server (HTTP 400)"
			}
		}
		if s.Delivery == nil || s.Delivery.Rejected != want {
			t.Errorf("%s delivery = %+v, want rejected %q", s.ID, s.Delivery, want)
		}
	}
}

// The first sessions in the queue being refused doesn't keep the others from
// being sent, and once they are, the refused ones are rejected.
func TestRefusedSessionsAtTheFront(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseIf(func(id string) bool { return id == "s0" || id == "s1" || id == "s2" })
	sessions := manySessions(10)
	o := srv.opts(t, now)
	if _, err := Deliver(sessions, o); err != nil {
		t.Fatal(err)
	}
	assertDelivered(t, sessions, "s0", "s1", "s2")
	if st := loadState(o.StateDir); st.Failures != 0 {
		t.Errorf("backoff scheduled: %+v", st)
	}
}

// Several refused sessions in a later batch are all rejected.
func TestRefusedSessionsInALaterBatch(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseIf(func(id string) bool { return id == "s3" || id == "s25" || id == "s26" || id == "s27" })
	sessions := manySessions(maxBatchSessions + 5)
	if _, err := Deliver(sessions, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	assertDelivered(t, sessions, "s3", "s25", "s26", "s27")
}

// When the server starts refusing every request partway through a run, a
// streak of 3 or more refusals after the last success isn't blamed on the
// sessions.
func TestRefusalsAfterTheServerStartsRefusingEverything(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		if len(srv.requests) == 1 {
			acceptAll(req, w)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
	}
	sessions := manySessions(maxBatchSessions + 5)
	if _, err := Deliver(sessions, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	assertDelivered(t, sessions[:maxBatchSessions])
	for _, s := range sessions[maxBatchSessions:] {
		if s.Delivery != nil {
			t.Errorf("%s marked: %+v", s.ID, s.Delivery)
		}
	}
}

// A lone session rejected as too large doesn't count as a request getting
// through, so it doesn't confirm the other refusals.
func TestLoneTooLargeDoesNotConfirmRefusals(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		if len(req.Sessions) == 1 && req.Sessions[0].SessionID == "huge" {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
	}
	huge := sess("huge", true)
	others := manySessions(2) // fewer refusals than a streak, so only success would confirm them
	o := srv.opts(t, now)
	if _, err := Deliver(append([]*report.Session{huge}, others...), o); err == nil {
		t.Error("no error")
	}
	if huge.Delivery == nil || huge.Delivery.Rejected != "payload too large" {
		t.Errorf("huge delivery = %+v", huge.Delivery)
	}
	assertUnmarkedAndBackingOff(t, others, o)
}

// A single refused session at the end of the queue is rejected, confirmed by
// the successes before it.
func TestRefusedSessionLastInTheQueue(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseIf(func(id string) bool { return id == "s4" })
	sessions := manySessions(5)
	if _, err := Deliver(sessions, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	assertDelivered(t, sessions, "s4")
}

// Any 4xx not about authentication, the endpoint or timing counts as a refusal.
func TestOtherContentErrorIsARefusal(t *testing.T) {
	srv := newServer(t)
	srv.reply = refuseWith(http.StatusUnprocessableEntity, func(id string) bool { return id == "s1" })
	sessions := manySessions(5)
	if _, err := Deliver(sessions, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	if d := sessions[1].Delivery; d == nil || d.Rejected != "refused by the server (HTTP 422)" {
		t.Errorf("s1 delivery = %+v", d)
	}
}

// After a streak of refusals, a piece refused whole is left for the next run,
// and once a request succeeds, splitting starts again.
func TestSplittingResumesAfterASuccess(t *testing.T) {
	srv := newServer(t)
	bad := map[string]bool{"s0": true, "s1": true, "s2": true, "s3": true, "s27": true}
	srv.reply = refuseIf(func(id string) bool { return bad[id] })
	sessions := manySessions(maxBatchSessions + 5)
	if _, err := Deliver(sessions, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	// s3 to s5 are the piece refused whole, after the streak of s0 to s2.
	assertDelivered(t, sessions[6:], "s27")
	assertDelivered(t, sessions[:3], "s0", "s1", "s2")
	for _, s := range sessions[3:6] {
		if s.Delivery != nil {
			t.Errorf("%s marked: %+v", s.ID, s.Delivery)
		}
	}
}

// A 426 after a confirmed refusal records the refusal and clears the backoff.
func TestRefusalThenUpgradeRequired(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		for _, p := range req.Sessions {
			if p.SessionID == "s29" {
				w.WriteHeader(http.StatusUpgradeRequired)
				return
			}
		}
		refuseIf(func(id string) bool { return id == "s0" })(req, w)
	}
	sessions := manySessions(maxBatchSessions + 5)
	o := srv.opts(t, now)
	saveState(o.StateDir, state{Failures: 2, NextAttempt: now.Add(-time.Minute), LastError: "x"})
	if _, err := Deliver(sessions, o); !errors.Is(err, ErrUpgradeRequired) {
		t.Fatalf("err = %v, want ErrUpgradeRequired", err)
	}
	assertDelivered(t, sessions[:maxBatchSessions], "s0")
	for _, s := range sessions[maxBatchSessions:] {
		if s.Delivery != nil {
			t.Errorf("%s marked: %+v", s.ID, s.Delivery)
		}
	}
	if st := loadState(o.StateDir); st.Failures != 0 || !st.NextAttempt.IsZero() {
		t.Errorf("backoff not cleared: %+v", st)
	}
}

// A refusal confirmed by an earlier success is recorded even when a later
// batch fails on a server error.
func TestRefusalThenServerError(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		for _, p := range req.Sessions {
			if p.SessionID == "s29" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		refuseIf(func(id string) bool { return id == "s0" })(req, w)
	}
	sessions := manySessions(maxBatchSessions + 5)
	o := srv.opts(t, now)
	if _, err := Deliver(sessions, o); err == nil {
		t.Error("no error")
	}
	assertDelivered(t, sessions[:maxBatchSessions], "s0")
	assertUnmarkedAndBackingOff(t, sessions[maxBatchSessions:], o)
}

func TestForceIgnoresBackoffAndThrottle(t *testing.T) {
	srv := newServer(t)
	a := sess("a", false)
	o := srv.opts(t, now)
	Deliver([]*report.Session{a}, o)
	a.Turns = append(a.Turns, report.Turn{At: now, Text: "more"})
	saveState(o.StateDir, state{Failures: 3, NextAttempt: now.Add(time.Hour), LastError: "x"})
	o.Force, o.Now = true, now.Add(time.Second)
	if out, err := Deliver([]*report.Session{a}, o); err != nil || out.Accepted != 1 {
		t.Errorf("forced send: %+v %v", out, err)
	}
}

// The asynchronous endpoint answers with a bare 202: every session in the
// batch counts as received.
func TestBare2xxMarksBatchReceived(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent} {
		srv := newServer(t)
		srv.reply = func(req Request, w http.ResponseWriter) { w.WriteHeader(status) }
		a, b := sess("a", true), sess("b", true)
		out, err := Deliver([]*report.Session{a, b}, srv.opts(t, now))
		if err != nil || out.Accepted != 2 || a.Delivery == nil || b.Delivery == nil {
			t.Errorf("HTTP %d: out=%+v err=%v", status, out, err)
		}
	}
}

// The server refuses this CLI version with 426: nothing more is sent from it,
// sessions aren't marked, other versions sharing the state still send, and a
// manual send asks again.
func TestUpgradeRequiredStopsThisVersion(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		if req.CLIVersion != "test" {
			acceptAll(req, w)
			return
		}
		w.WriteHeader(http.StatusUpgradeRequired)
		w.Write([]byte(`{"message":"swarmia-cli 0.1.0 sends broken payloads;\n\u001b[31mupgrade @swarmia/cli"}`))
	}
	a := sess("a", true)
	o := srv.opts(t, now)
	_, err := Deliver([]*report.Session{a}, o)
	if !errors.Is(err, ErrUpgradeRequired) {
		t.Fatalf("err = %v, want ErrUpgradeRequired", err)
	}
	if a.Delivery != nil {
		t.Error("refused session marked delivered")
	}
	u, ok := UpgradeFor(o.StateDir, "test")
	if want := "swarmia-cli 0.1.0 sends broken payloads; [31mupgrade @swarmia/cli"; !ok || !u.Required || u.Message != want {
		t.Errorf("upgrade = %+v, %v; want required with %q (no escape characters)", u, ok, want)
	}
	if st := loadState(o.StateDir); st.Failures != 0 || !st.NextAttempt.IsZero() {
		t.Errorf("426 counted as a failure to back off from: %+v", st)
	}

	// Later runs of this version send nothing, without asking.
	o.Now = now.Add(24 * time.Hour)
	if out, err := Deliver([]*report.Session{a}, o); err != nil || !strings.Contains(out.Skipped, "upgrade @swarmia/cli") || len(srv.requests) != 1 {
		t.Errorf("refused version: %+v, %v, %d requests; want skipped without a request", out, err, len(srv.requests))
	}

	// Another version, sharing the state, sends, and keeps the refusal.
	other := o
	other.CLIVersion = "newer"
	if out, err := Deliver([]*report.Session{sess("b", true)}, other); err != nil || out.Accepted != 1 {
		t.Errorf("newer version: %+v, %v", out, err)
	}
	if u, _ := UpgradeFor(o.StateDir, "test"); !u.Required {
		t.Error("newer version dropped the older one's refusal")
	}

	// A manual send asks again; if the server now accepts, the refusal goes.
	srv.reply = nil
	o.Force = true
	if out, err := Deliver([]*report.Session{a}, o); err != nil || out.Accepted != 1 {
		t.Errorf("forced: %+v, %v", out, err)
	}
	if _, ok := UpgradeFor(o.StateDir, "test"); ok {
		t.Error("refusal kept after the server accepted this version")
	}
}

// An upgrade notice in a 2xx reply is recorded and doesn't stop delivery; a
// reply without one clears it.
func TestUpgradeNoticeIsRecorded(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		w.Write([]byte(`{"upgrade":{"message":"swarmia-cli 0.1.0 won't be accepted after 2026-12-01"}}`))
	}
	o := srv.opts(t, now)
	if out, err := Deliver([]*report.Session{sess("a", true)}, o); err != nil || out.Accepted != 1 {
		t.Fatalf("with a notice: %+v, %v", out, err)
	}
	if u, ok := UpgradeFor(o.StateDir, "test"); !ok || u.Required || !strings.Contains(u.Message, "2026-12-01") {
		t.Errorf("upgrade = %+v, %v; want the notice, not required", u, ok)
	}
	srv.reply = func(req Request, w http.ResponseWriter) {} // a bare 200
	o.Now = now.Add(time.Hour)
	if out, err := Deliver([]*report.Session{sess("b", true)}, o); err != nil || out.Accepted != 1 {
		t.Fatalf("bare 200: %+v, %v", out, err)
	}
	if u, ok := UpgradeFor(o.StateDir, "test"); ok {
		t.Errorf("notice kept after a reply without one: %+v", u)
	}
}

func TestDisplayable(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "fallback",
		" \x1b]0;title\x07 \n ":     "]0;title",
		"upgrade\r\nnow\tplease":    "upgrade now please",
		strings.Repeat("ä", 200):    strings.Repeat("ä", maxMessage/2) + "…",
		"plain message, unchanged.": "plain message, unchanged.",
	} {
		if got := displayable(in, "fallback"); got != want {
			t.Errorf("displayable(%q) = %q, want %q", in, got, want)
		}
	}
}

// A session whose payload can't be built is marked and skipped; the others are
// sent. Once building works again, it's sent and the mark is cleared.
func TestPayloadPanicSkipsOnlyThatSession(t *testing.T) {
	srv := newServer(t)
	a, b := sess("a", true), sess("b", true)
	buildPayload = func(s *report.Session, ctx payload.Context) (payload.Payload, bool) {
		if s.ID == "b" {
			panic("bad data")
		}
		return payload.Build(s, ctx)
	}
	t.Cleanup(func() { buildPayload = payload.Build })

	out, err := Deliver([]*report.Session{a, b}, srv.opts(t, now))
	if err != nil || out.Accepted != 1 || strings.Join(srv.sessionsSent(), ",") != "a" {
		t.Fatalf("out=%+v err=%v sent=%v", out, err, srv.sessionsSent())
	}
	if len(a.Failed) != 0 || strings.Join(b.Failed, ",") != report.FailedPayload || b.Delivery != nil {
		t.Errorf("a.Failed=%v b.Failed=%v b.Delivery=%+v", a.Failed, b.Failed, b.Delivery)
	}

	buildPayload = payload.Build
	if _, err := Deliver([]*report.Session{a, b}, srv.opts(t, now)); err != nil {
		t.Fatal(err)
	}
	if strings.Join(srv.sessionsSent(), ",") != "a,b" || len(b.Failed) != 0 {
		t.Errorf("retry: sent=%v b.Failed=%v", srv.sessionsSent(), b.Failed)
	}
}

// Counting what would be sent records no failures.
func TestPendingLeavesFailuresAlone(t *testing.T) {
	srv := newServer(t)
	a := sess("a", true)
	a.Failed = []string{report.FailedUsage, report.FailedPayload}
	buildPayload = func(*report.Session, payload.Context) (payload.Payload, bool) { panic("bad data") }
	t.Cleanup(func() { buildPayload = payload.Build })
	b := sess("b", true)
	if n := Pending([]*report.Session{a, b}, srv.opts(t, now)); n != 0 {
		t.Errorf("pending = %d, want 0", n)
	}
	if strings.Join(a.Failed, ",") != report.FailedUsage+","+report.FailedPayload || b.Failed != nil {
		t.Errorf("a.Failed=%v b.Failed=%v, want unchanged", a.Failed, b.Failed)
	}
}
