package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeAlertmanager answers the alert groups API from groups.
type fakeAlertmanager struct {
	groups []map[string]any
	status int
	auth   []string // Authorization headers seen
}

func (f *fakeAlertmanager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if r.URL.Path != "/api/v2/alerts/groups" {
		http.NotFound(w, r)
		return
	}
	if f.status != 0 {
		http.Error(w, "boom", f.status)
		return
	}
	if f.groups == nil {
		f.groups = []map[string]any{}
	}
	json.NewEncoder(w).Encode(f.groups)
}

func group(receiver string, labels map[string]string) map[string]any {
	return map[string]any{"receiver": map[string]string{"name": receiver}, "labels": labels, "alerts": []any{}}
}

var (
	// diskFull is the group msg() sends notifications about.
	diskFull = group("github", map[string]string{"alertname": "DiskFull", "namespace": "db"})
	// watchdog stands for everything else that fires.
	watchdog = group("github", map[string]string{"alertname": "Watchdog"})
)

// reconcileSetup is a receiver with one open issue, a clock the test moves,
// and an Alertmanager that lists the given groups.
func reconcileSetup(t *testing.T, groups ...map[string]any) (*fakeGitHub, *fakeAlertmanager, *Receiver, func(time.Duration) error) {
	t.Helper()
	f, _, r := setup(t)
	am := &fakeAlertmanager{groups: groups}
	srv := httptest.NewServer(am)
	t.Cleanup(srv.Close)
	now := r.now()
	r.now = func() time.Time { return now }
	post(t, r, msg("firing", alert("firing", "db-0")))
	rec := &reconciler{am: &Alertmanager{url: srv.URL, client: srv.Client()}, after: 15 * time.Minute}
	// later moves the clock and runs one round.
	later := func(d time.Duration) error {
		now = now.Add(d)
		return r.Reconcile(context.Background(), rec)
	}
	return f, am, r, later
}

func mustRound(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func TestReconcileClosesAfterGrace(t *testing.T) {
	f, am, r, later := reconcileSetup(t, watchdog, diskFull)
	is := f.issues[0]

	mustRound(t, later(time.Hour)) // still firing
	am.groups = []map[string]any{watchdog}
	mustRound(t, later(5*time.Minute)) // first found missing
	mustRound(t, later(14*time.Minute))
	if is.State != "open" {
		t.Fatal("closed before the grace was over")
	}
	mustRound(t, later(time.Minute))
	if is.State != "closed" || is.Reason != "completed" {
		t.Fatalf("state = %s/%s", is.State, is.Reason)
	}
	if c := f.comments[1]; len(c) != 1 || !strings.Contains(c[0], "since 2026-01-02T04:09:05Z") {
		t.Errorf("comments = %v", c)
	}
	if r.reconciled.Load() != 1 || r.closed.Load() != 0 {
		t.Errorf("reconciled = %d, closed = %d", r.reconciled.Load(), r.closed.Load())
	}
	for _, a := range am.auth {
		if a != "" {
			t.Fatal("the GitHub token was sent to Alertmanager")
		}
	}
	// Firing again is a new incident, as after a resolve.
	post(t, r, msg("firing", alert("firing", "db-0")))
	if len(f.issues) != 2 {
		t.Fatalf("want a new issue, got %d", len(f.issues))
	}
}

func TestReconcileStartsOverWhenTheGroupReturns(t *testing.T) {
	f, am, _, later := reconcileSetup(t, watchdog)
	mustRound(t, later(0))
	mustRound(t, later(10*time.Minute))
	am.groups = []map[string]any{watchdog, diskFull}
	mustRound(t, later(4*time.Minute))
	am.groups = []map[string]any{watchdog}
	mustRound(t, later(10*time.Minute))
	mustRound(t, later(10*time.Minute))
	if f.issues[0].State != "open" {
		t.Fatal("the time missing before the group returned was counted")
	}
	mustRound(t, later(5*time.Minute))
	if f.issues[0].State != "closed" {
		t.Fatal("not closed after a full grace")
	}
}

// A group is the receiver's own: the same labels under another receiver say
// nothing about it.
func TestReconcileComparesTheReceiver(t *testing.T) {
	f, _, _, later := reconcileSetup(t, group("chat", map[string]string{"alertname": "DiskFull", "namespace": "db"}))
	mustRound(t, later(0))
	mustRound(t, later(15*time.Minute))
	if f.issues[0].State != "closed" {
		t.Fatal("another receiver's group kept the issue open")
	}
}

// A round that could not compare closes nothing and starts the grace over,
// whatever failed: Alertmanager, its memory, or GitHub.
func TestReconcileFailedRound(t *testing.T) {
	for name, tc := range map[string]struct {
		fail, recover func(*fakeGitHub, *fakeAlertmanager)
		want          error
	}{
		"alertmanager error": {
			fail:    func(_ *fakeGitHub, am *fakeAlertmanager) { am.status = http.StatusServiceUnavailable },
			recover: func(_ *fakeGitHub, am *fakeAlertmanager) { am.status = 0 },
		},
		"alertmanager empty": {
			fail:    func(_ *fakeGitHub, am *fakeAlertmanager) { am.groups = nil },
			recover: func(_ *fakeGitHub, am *fakeAlertmanager) { am.groups = []map[string]any{watchdog} },
			want:    errNoAlerts,
		},
		"github error": {
			fail:    func(f *fakeGitHub, _ *fakeAlertmanager) { f.failNext = true },
			recover: func(*fakeGitHub, *fakeAlertmanager) {},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, am, _, later := reconcileSetup(t, watchdog)
			mustRound(t, later(0))
			tc.fail(f, am)
			if err := later(time.Hour); err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("err = %v", err)
			}
			tc.recover(f, am)
			mustRound(t, later(time.Minute))
			if f.issues[0].State != "open" {
				t.Fatal("closed without a full grace after the failed round")
			}
			mustRound(t, later(15*time.Minute))
			if f.issues[0].State != "closed" {
				t.Fatal("not closed after a full grace")
			}
		})
	}
}

func TestReconcileLeavesOtherIssuesAlone(t *testing.T) {
	f, _, _, later := reconcileSetup(t, watchdog, diskFull)
	gone := labelsMarker(labelsID("github", map[string]string{"alertname": "Gone"}))
	for _, body := range []string{
		"",
		"written by a person",
		// Opened before issues carried the labels marker.
		marker(strings.Repeat("a", 20)) + "\n\n**Status:** firing",
		// Alert text, not our own marker.
		"see " + marker(strings.Repeat("a", 20)) + "\n" + gone + "\n",
		marker(strings.Repeat("a", 20)) + "\n\n" + gone + "\n",
	} {
		f.issues = append(f.issues, &fakeIssue{Number: len(f.issues) + 1, Body: body, State: "open", Labels: []string{"alert"}})
	}
	mustRound(t, later(0))
	mustRound(t, later(time.Hour))
	for _, is := range f.issues {
		if is.State != "open" {
			t.Errorf("issue %d closed, body %q", is.Number, is.Body)
		}
	}
}

// GitHub's web editor saves a body with CRLF line endings.
func TestEditedIssueIsStillFound(t *testing.T) {
	f, _, r, later := reconcileSetup(t, watchdog)
	f.issues[0].Body = strings.ReplaceAll(f.issues[0].Body, "\n", "\r\n")
	mustRound(t, later(0))
	mustRound(t, later(15*time.Minute))
	if f.issues[0].State != "closed" {
		t.Error("reconcile missed it")
	}
	f.issues[0].State = "open"
	post(t, r, msg("resolved", alert("resolved", "db-0")))
	if f.issues[0].State != "closed" {
		t.Error("the resolve missed it")
	}
}

// An issue from an older version gets the marker with its next notification.
func TestFiringAddsTheLabelsMarker(t *testing.T) {
	f, _, r, _ := reconcileSetup(t)
	first, rest, _ := strings.Cut(f.issues[0].Body, "\n")
	_, rest, _ = strings.Cut(rest, "\n")
	f.issues[0].Body = first + "\n" + rest
	if labelsInBody.MatchString(f.issues[0].Body) {
		t.Fatal("the test did not remove the marker")
	}
	post(t, r, msg("firing", alert("firing", "db-0")))
	if len(f.issues) != 1 || !labelsInBody.MatchString(f.issues[0].Body) {
		t.Fatalf("issues = %d, body = %q", len(f.issues), f.issues[0].Body)
	}
}

func TestLabelsID(t *testing.T) {
	a := labelsID("github", map[string]string{"a": "1", "b": "2"})
	if a != labelsID("github", map[string]string{"b": "2", "a": "1"}) {
		t.Error("depends on map order")
	}
	for _, other := range []string{
		labelsID("chat", map[string]string{"a": "1", "b": "2"}),
		labelsID("github", map[string]string{"a": "1"}),
		labelsID("github", map[string]string{"a": `1","b"="2`}),
		labelsID("github", nil),
	} {
		if a == other {
			t.Error("two groups share an ID")
		}
	}
}

func TestEveryNotificationIsLogged(t *testing.T) {
	_, _, r := setup(t)
	var out bytes.Buffer
	r.log = slog.New(slog.NewJSONHandler(&out, nil))
	post(t, r, msg("firing", alert("firing", "db-0")))
	post(t, r, msg("firing", alert("firing", "db-0"))) // changes nothing, still logged
	post(t, r, msg("resolved", alert("resolved", "db-0")))
	post(t, r, msg("resolved", alert("resolved", "db-0")))
	log := out.String()
	if n := strings.Count(log, `"msg":"notification"`); n != 4 {
		t.Errorf("%d notification lines, want 4:\n%s", n, log)
	}
	if n := strings.Count(log, "matched no open issue"); n != 1 || r.unmatched.Load() != 1 {
		t.Errorf("%d unmatched lines, counter %d, want 1:\n%s", n, r.unmatched.Load(), log)
	}
}

func TestReconcileMetricsOnlyWhenOn(t *testing.T) {
	_, _, r := setup(t)
	read := func() string {
		w := httptest.NewRecorder()
		r.metrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return w.Body.String()
	}
	const last = "alertmanager_github_issues_reconcile_last_success_timestamp_seconds"
	if strings.Contains(read(), last) {
		t.Error("an install without reconcile exports a last success of 0")
	}
	r.reconciles = true
	r.reconciledAt.Store(42)
	if !strings.Contains(read(), last+" 42\n") {
		t.Errorf("metrics = %s", read())
	}
}

func TestReconcileLoop(t *testing.T) {
	_, am, r, _ := reconcileSetup(t, watchdog)
	srv := httptest.NewServer(am)
	defer srv.Close()
	rec := &reconciler{am: &Alertmanager{url: srv.URL, client: srv.Client()}, after: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.runReconcile(ctx, rec, time.Millisecond, time.Second); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); r.reconciledAt.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no round finished")
		}
	}
	cancel()
	<-done
}
