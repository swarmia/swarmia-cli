package deliver

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

// A partial session would replace the whole session on the server, so it
// isn't sent, not even by send or send --all.
func TestPartialSessionIsNotSent(t *testing.T) {
	for _, force := range []bool{false, true} {
		srv := newServer(t)
		s := sess("a", true)
		s.Partial = true
		o := srv.opts(t, now)
		o.Force, o.All = force, force
		out, err := Deliver([]*report.Session{s}, o)
		if err != nil || out.Sent != 0 || len(srv.sessionsSent()) != 0 {
			t.Errorf("force=%v: out=%+v err=%v sent=%v", force, out, err, srv.sessionsSent())
		}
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

	// Another version retries only the rejected one, once, even when the two
	// versions take turns.
	older, newer := o, o
	newer.CLIVersion = "newer"
	if out, _ := Deliver([]*report.Session{bad, good}, newer); out.Sent != 1 || out.Rejected != 1 {
		t.Errorf("newer version: %+v, want only the rejected session retried", out)
	}
	for _, opts := range []Options{newer, older, newer} {
		if out, _ := Deliver([]*report.Session{bad, good}, opts); out.Sent != 0 {
			t.Errorf("%s retried the rejected session again: %+v", opts.CLIVersion, out)
		}
	}
}

func TestUpgradeAloneDoesNotResend(t *testing.T) {
	srv := newServer(t)
	a := sess("a", true)
	o := srv.opts(t, now)
	o.CLIVersion, o.Context.CLIVersion = "1.0.0", "1.0.0"
	Deliver([]*report.Session{a}, o)

	o.CLIVersion, o.Context.CLIVersion = "1.1.0", "1.1.0"
	if out, _ := Deliver([]*report.Session{a}, o); out.Sent != 0 {
		t.Errorf("unchanged session resent after an upgrade: %+v", out)
	}
	a.Turns = append(a.Turns, report.Turn{At: now, Text: "more"})
	if out, _ := Deliver([]*report.Session{a}, o); out.Sent != 1 {
		t.Fatalf("changed session not sent: %+v", out)
	}
	if got := srv.requests[1].Sessions[0].CLIVersion; got != "1.1.0" {
		t.Errorf("cli_version = %q, want 1.1.0", got)
	}
}

// If the server does return per-session results, a session it left out is
// retried on the next run.
func TestMissingResultIsRetried(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) { w.Write([]byte(`{"results":[]}`)) }
	a := sess("a", true)
	o := srv.opts(t, now)
	if out, _ := Deliver([]*report.Session{a}, o); out.Unanswered != 1 {
		t.Errorf("out=%+v, want 1 unanswered", out)
	}
	if a.Delivery != nil {
		t.Fatalf("marked delivered without a result: %+v", a.Delivery)
	}
	srv.reply = nil
	Deliver([]*report.Session{a}, o)
	if a.Delivery == nil || len(srv.sessionsSent()) != 2 {
		t.Errorf("not retried: delivery=%+v sent=%v", a.Delivery, srv.sessionsSent())
	}
}

// A redirect is followed only if it keeps the sessions on the same host, over
// https and in a POST; otherwise nothing counts as sent.
func TestRedirects(t *testing.T) {
	var status, posts, received int
	var location string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cli/sessions" {
			posts++
			w.Header().Set("Location", location)
			w.WriteHeader(status)
			return
		}
		if body, _ := io.ReadAll(r.Body); r.Method == http.MethodPost && len(body) > 0 && r.Header.Get("Authorization") == "Bearer tok" {
			received++
		}
		w.WriteHeader(http.StatusAccepted)
	})
	self, other := httptest.NewTLSServer(handler), httptest.NewTLSServer(handler)
	defer self.Close()
	defer other.Close()
	// The default client, but trusting the test servers' certificate, which is
	// for example.com, and reaching self for every host but other.
	transport := self.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != other.Listener.Addr().String() {
			addr = self.Listener.Addr().String()
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}
	old := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = old }()

	for _, tc := range []struct {
		name     string
		status   int
		location string
		follow   bool
	}{
		{"308 on the same host", 308, "https://example.com/new", true},
		{"307 on the same host", 307, "https://example.com/new", true},
		{"the default port written out", 308, "https://example.com:443/new", true},
		{"the host in another case", 308, "https://EXAMPLE.com/new", true},
		{"302 loses the body", 302, "https://example.com/new", false},
		{"another host", 308, other.URL + "/new", false},
		{"another port", 308, "https://example.com:8443/new", false},
		{"http", 308, "http://example.com/new", false},
		{"loop", 308, "https://example.com/cli/sessions", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, location, posts, received = tc.status, tc.location, 0, 0
			a := sess("a", true)
			opts := (&server{srv: self}).opts(t, now)
			opts.Endpoint = "https://example.com/cli"
			out, err := Deliver([]*report.Session{a}, opts)
			if tc.follow {
				if err != nil || out.Accepted != 1 || received != 1 {
					t.Errorf("out = %+v, err = %v, received %d; want it delivered", out, err, received)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.status)) {
				t.Errorf("err = %v, want HTTP %d", err, tc.status)
			}
			if out.Sent != 0 || a.Delivery != nil || received != 0 {
				t.Errorf("out = %+v, delivery = %+v, received %d; want nothing sent", out, a.Delivery, received)
			}
			if posts > maxRedirects+1 {
				t.Errorf("%d requests, want at most %d", posts, maxRedirects+1)
			}
		})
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

// A send --all that fails partway sends what it missed first when rerun.
func TestAllRerunSendsLeastRecentlySentFirst(t *testing.T) {
	srv := newServer(t)
	var sessions []*report.Session
	for i := range 30 {
		sessions = append(sessions, sess(fmt.Sprint("s", i), true))
	}
	o := srv.opts(t, now)
	Deliver(sessions, o) // batches of 25 and 5

	srv.reply = func(req Request, w http.ResponseWriter) {
		if len(srv.requests) > 3 {
			http.Error(w, "boom", http.StatusServiceUnavailable)
			return
		}
		acceptAll(req, w)
	}
	o.Force, o.All, o.Now = true, true, now.Add(time.Minute)
	if out, err := Deliver(sessions, o); err == nil || out.Sent != 25 {
		t.Fatalf("first send --all: out=%+v err=%v", out, err)
	}

	srv.reply = nil
	o.Now = now.Add(2 * time.Minute)
	if _, err := Deliver(sessions, o); err != nil {
		t.Fatal(err)
	}
	var first []string
	for _, p := range srv.requests[4].Sessions[:5] {
		first = append(first, p.SessionID)
	}
	if got := strings.Join(first, ","); got != "s25,s26,s27,s28,s29" {
		t.Errorf("rerun started with %s, want the sessions the failed run missed", got)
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

// A session too large by itself doesn't shrink the batches after it.
func TestTooLargeSessionDoesNotShrinkLaterBatches(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		for _, p := range req.Sessions {
			if p.SessionID == "huge" || len(req.Sessions) > 3 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
		}
		acceptAll(req, w)
	}
	sessions := []*report.Session{sess("huge", true)}
	for i := range 6 {
		sessions = append(sessions, sess(fmt.Sprint("s", i), true))
	}
	out, err := Deliver(sessions, srv.opts(t, now))
	if err != nil || out.Accepted != 6 || out.Rejected != 1 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	// 7 and 3 sessions (413), huge alone (413), 6 sessions (413), then 3 and 3.
	if len(srv.requests) != 6 {
		t.Errorf("%d requests, want 6", len(srv.requests))
	}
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

func TestAllResendsUnchangedSessionsOnce(t *testing.T) {
	srv := newServer(t)
	srv.reply = func(req Request, w http.ResponseWriter) {
		var resp Response
		for _, p := range req.Sessions {
			r := Result{SessionID: p.SessionID, Status: "accepted"}
			if p.SessionID == "bad" {
				r = Result{SessionID: p.SessionID, Status: "rejected", Error: "no such repository"}
			}
			resp.Results = append(resp.Results, r)
		}
		json.NewEncoder(w).Encode(resp)
	}
	sessions := []*report.Session{sess("a", true), sess("bad", true), sess("b", false)}
	o := srv.opts(t, now)
	if out, err := Deliver(sessions, o); err != nil || out.Sent != 3 {
		t.Fatalf("first run: out=%+v err=%v", out, err)
	}

	srv.reply = nil // the server now accepts what it rejected
	all := o
	all.Force, all.All, all.Now = true, true, now.Add(time.Second)
	if n := Pending(sessions, all); n != 3 {
		t.Errorf("Pending = %d, want 3", n)
	}
	if out, err := Deliver(sessions, all); err != nil || out.Accepted != 3 {
		t.Fatalf("send --all: out=%+v err=%v", out, err)
	}
	if got := srv.sessionsSent(); strings.Join(got, ",") != "a,bad,b,a,bad,b" {
		t.Errorf("sent = %v, want every session twice", got)
	}
	for _, s := range sessions {
		if s.Delivery == nil || s.Delivery.Rejected != "" || !s.Delivery.SentAt.Equal(all.Now) {
			t.Errorf("%s: delivery = %+v", s.ID, s.Delivery)
		}
	}

	// The next normal run finds nothing changed.
	o.Now = now.Add(MinResendInterval + time.Minute)
	if out, err := Deliver(sessions, o); err != nil || out.Sent != 0 {
		t.Errorf("resent after send --all: out=%+v err=%v", out, err)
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
