package service

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/jira"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// JiraSyncService is what the scheduler calls for one connection. It owns the
// syncer's wiring — the token decryptor, the HTTP client, the notify POST, and
// the issue adapter — so the scheduler package depends only on the interface.
type JiraSyncService struct {
	Queries *db.Queries
	Issues  *IssueService
	// OpenToken decrypts the stored Jira API token. Supplied by cmd/server from
	// the Jira secretbox.
	OpenToken func(string) (string, error)
	// Client is overridable for tests. Nil means a default client.
	Client *jira.Client
	// Now is overridable for tests.
	Now func() time.Time
}

// SyncConnection runs one pass for a connection, unless the connection's own
// poll interval has not elapsed.
//
// The scheduler ticks every minute, but each connection chooses its cadence. A
// connection that is not due is skipped without touching Jira, so a workspace
// polling every 30 minutes is not charged 30 requests an hour.
func (s *JiraSyncService) SyncConnection(ctx context.Context, conn db.JiraConnection) (jira.Result, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if !jiraPollDue(conn, now()) {
		return jira.Result{}, nil
	}
	syncer := &jira.Syncer{
		Queries:   s.Queries,
		OpenToken: s.OpenToken,
		Client:    s.Client,
		Issues:    JiraSyncIssues{Service: s.Issues},
		Notify:    s.notify,
		Now:       now,
	}
	return syncer.Run(ctx, conn)
}

// jiraPollDue reports whether the connection's interval has elapsed since its
// last successful poll. A connection that has never been polled is due
// immediately.
func jiraPollDue(conn db.JiraConnection, now time.Time) bool {
	if !conn.LastPolledAt.Valid {
		return true
	}
	interval := time.Duration(conn.PollIntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = 3 * time.Minute
	}
	// A stale last_polled_at in the future (clock skew) is treated as due so the
	// sync cannot wedge itself.
	return !conn.LastPolledAt.Time.Add(interval).After(now)
}

// notify POSTs the change payload to the connection's webhook. Notifying is
// best-effort: a webhook failure is logged and the watermark still advances,
// because the Jira change itself was already applied and retrying the whole
// sync would re-notify every other issue.
func (s *JiraSyncService) notify(ctx context.Context, webhookURL string, payload jira.NotifyPayload) error {
	post := jira.PostNotify(&http.Client{Timeout: 15 * time.Second})
	if err := post(ctx, webhookURL, payload); err != nil {
		// The URL carries the autopilot's bearer token, so it is not logged.
		slog.Warn("jira sync: notify failed", "jira_key", payload.EventPayload.Display.Key, "error", err)
		return err
	}
	return nil
}
