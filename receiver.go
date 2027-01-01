package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Issues is what the receiver needs from GitHub.
type Issues interface {
	OpenIssues(ctx context.Context, label string) ([]Issue, error)
	CreateIssue(ctx context.Context, title, body string, labels, assignees []string) (int, error)
	UpdateIssue(ctx context.Context, number int, fields map[string]any) error
	Comment(ctx context.Context, number int, text string) error
}

// Receiver turns Alertmanager notifications into GitHub issues: one open
// issue per alert group while it fires, closed when the group resolves.
// It keeps no state of its own; the open issues are the state.
type Receiver struct {
	gh            Issues
	label         string
	labelFromKeys []string // alert label names copied onto the issue as "name:value" labels
	assignees     []string // GitHub logins assigned to each new issue, so they are notified
	bearer        func() (string, error)
	log           *slog.Logger
	now           func() time.Time

	// One notification at a time. Volume is a handful per group_interval,
	// and serialising rules out two concurrent notifications for one group
	// each finding no open issue and both creating one.
	mu sync.Mutex

	opened, closed, updated, failed atomic.Int64
	// resolves that matched no open issue, and the reconcile's own counts.
	unmatched, reconciled, reconcileFailed atomic.Int64
	// Unix time of the last reconcile that got an answer; 0 before the first.
	reconciledAt atomic.Int64
	reconciles   bool // whether -alertmanager-url is set, so the metrics exist
}

const maxPayload = 4 << 20

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.bearer != nil {
		want, err := r.bearer()
		if err != nil {
			r.log.Error("reading bearer token", "err", err)
			http.Error(w, "server misconfigured", http.StatusInternalServerError)
			return
		}
		got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxPayload+1))
	if err != nil || len(data) > maxPayload {
		http.Error(w, "payload unreadable or too large", http.StatusBadRequest)
		return
	}
	var m Message
	if err := json.Unmarshal(data, &m); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if m.Version != "4" || m.GroupKey == "" {
		http.Error(w, "not an Alertmanager v4 webhook payload", http.StatusBadRequest)
		return
	}
	if err := r.Handle(req.Context(), &m); err != nil {
		r.failed.Add(1)
		r.log.Error("handling notification", "group", title(&m), "status", m.Status, "err", err)
		// A 5xx makes Alertmanager retry and count the failure in
		// alertmanager_notifications_failed_total, which is the alert
		// for this receiver being broken.
		http.Error(w, "github request failed", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Handle applies one notification.
func (r *Receiver) Handle(ctx context.Context, m *Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	id := groupID(m)
	matches, err := r.find(ctx, id)
	if err != nil {
		return err
	}
	// One line for every notification. Without it, an issue left open cannot be
	// told apart: was the resolve never sent, or sent and matched to nothing?
	r.log.Info("notification", "status", m.Status, "group", title(m), "group_id", id,
		"receiver", m.Receiver, "alerts", len(m.Alerts), "matched_issues", len(matches))
	switch m.Status {
	case "firing":
		b := body(m, id)
		if len(matches) == 0 {
			n, err := r.gh.CreateIssue(ctx, title(m), b, r.labels(m), r.assignees)
			if err != nil {
				return err
			}
			r.opened.Add(1)
			r.log.Info("opened issue", "issue", n, "group", title(m))
			return nil
		}
		// The oldest issue is the group's issue. Any newer one is a duplicate
		// left by an earlier race (see find) and is closed pointing at it.
		keep := matches[0]
		for _, dup := range matches[1:] {
			if err := r.closeDuplicate(ctx, dup, keep, m); err != nil {
				return err
			}
		}
		if keep.Body == b {
			return nil
		}
		if err := r.gh.UpdateIssue(ctx, keep.Number, map[string]any{"body": b}); err != nil {
			return err
		}
		r.updated.Add(1)
		return nil
	case "resolved":
		if len(matches) == 0 {
			// Normal when somebody closed the issue by hand. Otherwise an
			// issue is open that this resolve should have closed.
			r.unmatched.Add(1)
			r.log.Warn("resolved notification matched no open issue", "group", title(m), "group_id", id)
			return nil
		}
		// Every open issue for the group is closed, so a duplicate can never
		// outlive the incident.
		msg := fmt.Sprintf("Resolved: every alert in this group resolved (notified %s).", r.now().UTC().Format(time.RFC3339))
		for _, is := range matches {
			if err := r.closeIssue(ctx, is.Number, msg, map[string]any{"body": body(m, id), "state_reason": "completed"}); err != nil {
				return err
			}
			r.closed.Add(1)
			r.log.Info("closed issue", "issue", is.Number, "group", title(m))
		}
		return nil
	default:
		return fmt.Errorf("unknown status %q", m.Status)
	}
}

// closeIssue says why on the issue, then closes it with fields.
func (r *Receiver) closeIssue(ctx context.Context, number int, comment string, fields map[string]any) error {
	if err := r.gh.Comment(ctx, number, comment); err != nil {
		return err
	}
	fields["state"] = "closed"
	return r.gh.UpdateIssue(ctx, number, fields)
}

func (r *Receiver) closeDuplicate(ctx context.Context, dup, keep Issue, m *Message) error {
	msg := fmt.Sprintf("Duplicate of #%d: a second issue for the same alert group.", keep.Number)
	if err := r.closeIssue(ctx, dup.Number, msg, map[string]any{"state_reason": "not_planned"}); err != nil {
		return err
	}
	r.closed.Add(1)
	r.log.Info("closed duplicate issue", "issue", dup.Number, "keep", keep.Number, "group", title(m))
	return nil
}

// find returns the open issues for group id, oldest first. Normally there is
// one; there can be two if a notification was retried while GitHub was slow.
//
// It lists ALL open issues, not only those carrying r.label: GitHub can apply
// a new issue's labels seconds after the create call returns, and a
// label-filtered listing in that window misses the issue, so the next
// notification opens a second one. Seen in practice: two issues 19 s apart for
// one group, the labels on both landing 3 s after the second was created, and
// the resolve then closed only one of them. The body marker, not the label, is
// the identity.
func (r *Receiver) find(ctx context.Context, id string) ([]Issue, error) {
	open, err := r.gh.OpenIssues(ctx, "")
	if err != nil {
		return nil, err
	}
	// The marker must OPEN the body, as body() writes it. Anywhere else it
	// could be alert text quoting another group's marker, which would
	// redirect this group's updates and closure to that group's issue.
	mk := marker(id) + "\n"
	var out []Issue
	for i := range open {
		if strings.HasPrefix(normalize(open[i].Body), mk) {
			out = append(out, open[i])
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Number < out[b].Number })
	return out, nil
}

func (r *Receiver) labels(m *Message) []string {
	out := []string{r.label}
	for _, k := range r.labelFromKeys {
		if v := m.CommonLabels[k]; v != "" {
			l := k + ":" + v
			if len(l) > 50 { // GitHub's label name limit
				l = l[:50]
			}
			out = append(out, l)
		}
	}
	return out
}

func (r *Receiver) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintln(w, "# HELP alertmanager_github_issues_total Issues changed, by action.")
	fmt.Fprintln(w, "# TYPE alertmanager_github_issues_total counter")
	fmt.Fprintf(w, "alertmanager_github_issues_total{action=\"opened\"} %d\n", r.opened.Load())
	fmt.Fprintf(w, "alertmanager_github_issues_total{action=\"updated\"} %d\n", r.updated.Load())
	fmt.Fprintf(w, "alertmanager_github_issues_total{action=\"closed\"} %d\n", r.closed.Load())
	fmt.Fprintf(w, "alertmanager_github_issues_total{action=\"reconciled\"} %d\n", r.reconciled.Load())
	fmt.Fprintln(w, "# HELP alertmanager_github_issues_resolve_unmatched_total Resolved notifications that matched no open issue.")
	fmt.Fprintln(w, "# TYPE alertmanager_github_issues_resolve_unmatched_total counter")
	fmt.Fprintf(w, "alertmanager_github_issues_resolve_unmatched_total %d\n", r.unmatched.Load())
	fmt.Fprintln(w, "# HELP alertmanager_github_issues_failures_total Notifications that could not be applied.")
	fmt.Fprintln(w, "# TYPE alertmanager_github_issues_failures_total counter")
	fmt.Fprintf(w, "alertmanager_github_issues_failures_total %d\n", r.failed.Load())
	if !r.reconciles {
		return
	}
	fmt.Fprintln(w, "# HELP alertmanager_github_issues_reconcile_failures_total Reconcile rounds that got no usable answer.")
	fmt.Fprintln(w, "# TYPE alertmanager_github_issues_reconcile_failures_total counter")
	fmt.Fprintf(w, "alertmanager_github_issues_reconcile_failures_total %d\n", r.reconcileFailed.Load())
	fmt.Fprintln(w, "# HELP alertmanager_github_issues_reconcile_last_success_timestamp_seconds When the last reconcile round finished, 0 before the first.")
	fmt.Fprintln(w, "# TYPE alertmanager_github_issues_reconcile_last_success_timestamp_seconds gauge")
	fmt.Fprintf(w, "alertmanager_github_issues_reconcile_last_success_timestamp_seconds %d\n", r.reconciledAt.Load())
}
