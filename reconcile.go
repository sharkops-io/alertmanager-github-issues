package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// A resolved notification can be lost for good. Alertmanager drops it when the
// alert was inhibited at the moment it resolved, and it has nothing to send
// when it restarts between the alert ending and the group's next flush. The
// issue then stays open forever, because nothing will ever mention its group
// again. Reconciling asks Alertmanager which groups it still holds and closes
// the issues of those it has stopped listing.

// Alertmanager reads the groups an Alertmanager holds.
type Alertmanager struct {
	url    string
	client *http.Client
}

// alertGroup is the subset of a v2 API alert group this program reads. The API
// does not return the group key, so a group is known by receiver and labels.
type alertGroup struct {
	Labels   map[string]string `json:"labels"`
	Receiver struct {
		Name string `json:"name"`
	} `json:"receiver"`
}

const maxGroupsBody = 64 << 20

// Groups lists every group with an alert that has not ended, for every
// receiver. Silenced, inhibited and muted alerts are included: they still
// fire, they just do not notify.
func (a *Alertmanager) Groups(ctx context.Context) ([]alertGroup, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url+"/api/v2/alerts/groups", nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("alertmanager answered %s", resp.Status)
	}
	var out []alertGroup
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGroupsBody)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding alert groups: %w", err)
	}
	return out, nil
}

// errNoAlerts is an Alertmanager that holds no alert at all. One that has just
// started, or that Prometheus cannot reach, looks exactly like that while
// everything is still firing, so it is never taken as "all clear".
var errNoAlerts = errors.New("alertmanager holds no alerts at all, which is not taken as all clear")

// labelsInBody finds the labels marker on the body's second line, right after
// the group marker. Like the group marker, it counts nowhere else: further
// down it could be alert text.
var labelsInBody = regexp.MustCompile(`^<!-- alertmanager-group: [0-9a-f]{20} -->\n<!-- alertmanager-labels: ([0-9a-f]{20}) -->\n`)

// reconciler holds what Reconcile needs between rounds.
type reconciler struct {
	am *Alertmanager
	// after is how long a group must be missing before its issue is closed.
	after time.Duration
	// missing is when each open issue's group was first found missing, in
	// rounds that all succeeded since. It is lost on a restart, which only delays a close by another `after`.
	missing map[int]time.Time
}

// Reconcile closes the open issues whose group Alertmanager has not listed for
// at least rec.after.
//
// It holds the same lock as Handle for the whole round, so a notification
// cannot reopen or update an issue between the question and the close.
func (r *Receiver) Reconcile(ctx context.Context, rec *reconciler) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A round that could not compare starts every grace over: the group may
	// have fired again while nobody looked.
	missing := rec.missing
	rec.missing = nil

	groups, err := rec.am.Groups(ctx)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return errNoAlerts
	}
	listed := make(map[string]bool, len(groups))
	for _, g := range groups {
		listed[labelsID(g.Receiver.Name, g.Labels)] = true
	}
	open, err := r.gh.OpenIssues(ctx, "")
	if err != nil {
		return err
	}

	now := r.now()
	still := map[int]time.Time{}
	for _, is := range open {
		m := labelsInBody.FindStringSubmatch(normalize(is.Body))
		if m == nil || listed[m[1]] {
			continue
		}
		since, seen := missing[is.Number]
		if !seen {
			since = now
		}
		still[is.Number] = since
	}
	// Issues closed or listed again since the last round are forgotten here.
	rec.missing = still

	for _, is := range open {
		since, ok := still[is.Number]
		if !ok || now.Sub(since) < rec.after {
			continue
		}
		msg := fmt.Sprintf("Closed by reconcile: Alertmanager has not listed this alert group since %s, and never sent a resolved notification that closed this issue.",
			since.UTC().Format(time.RFC3339))
		if err := r.closeIssue(ctx, is.Number, msg, map[string]any{"state_reason": "completed"}); err != nil {
			return err
		}
		delete(rec.missing, is.Number)
		r.reconciled.Add(1)
		r.log.Warn("closed issue without a resolved notification", "issue", is.Number, "title", is.Title, "missing_since", since.UTC())
	}
	return nil
}

// runReconcile reconciles every interval until ctx ends.
func (r *Receiver) runReconcile(ctx context.Context, rec *reconciler, interval, timeout time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		round, cancel := context.WithTimeout(ctx, timeout)
		err := r.Reconcile(round, rec)
		cancel()
		if err != nil {
			r.reconcileFailed.Add(1)
			r.log.Error("reconciling with alertmanager", "err", err)
			continue
		}
		r.reconciledAt.Store(r.now().Unix())
	}
}

// normalize undoes the line endings GitHub's web editor writes, which would
// hide the markers of an issue somebody edited there.
func normalize(body string) string { return strings.ReplaceAll(body, "\r\n", "\n") }
