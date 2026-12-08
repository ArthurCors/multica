package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	// keyBatchSize bounds one key IN (...) query. A workspace with many links
	// must not make a single tick issue an unbounded JQL.
	keyBatchSize = 50
	// keyBatchRounds bounds how many batches one tick refetches, so a workspace
	// with thousands of links catches up over several ticks instead of stalling.
	keyBatchRounds = 4
	// notifyTimeout bounds the optional webhook POST so a hung receiver cannot
	// stall the whole tick.
	notifyTimeout = 15 * time.Second
)

// Issues is the subset of IssueService the sync needs. Defined here so the
// package depends on behaviour, not on the concrete service type, and tests can
// supply a fake.
type Issues interface {
	// CreateFilesIssue creates an issue from a Jira ticket. The implementation
	// stamps origin_type='jira', skips the duplicate guard, and does not trigger
	// an assigned-agent run (the notify webhook is the single trigger).
	CreateJiraIssue(ctx context.Context, in CreateIssueInput) (pgtype.UUID, db.Issue, error)
	// ApplyFields overwrites title/description/due date on an existing issue and
	// reports what happened. ContentChanged is title or description changing,
	// which is the only thing that costs an agent run; AnyChanged additionally
	// covers a due-date-only edit, which is still a sync that did work.
	ApplyFields(ctx context.Context, in ApplyFieldsInput) (ApplyFieldsResult, error)
	// SetStatus moves an issue to a Multica status key. Returns whether the
	// status actually changed.
	SetStatus(ctx context.Context, workspaceID, issueID pgtype.UUID, statusKey string) (db.Issue, bool, error)
	// StatusInWorkflow reports whether the key is allowed by the issue's
	// workflow, so a mapped key outside it can be reported instead of forced.
	StatusInWorkflow(ctx context.Context, workspaceID, issueID pgtype.UUID, statusKey string) (bool, error)
}

// CreateIssueInput is what the sync asks for when a Jira key is first seen.
type CreateIssueInput struct {
	WorkspaceID pgtype.UUID
	ProjectID   pgtype.UUID
	ConnectionID pgtype.UUID
	Title       string
	Description string
	DueDate     pgtype.Date
	Status      string
	// Assignee is applied without triggering an assigned-agent run, so the
	// notify webhook is the only thing that starts work.
	AssigneeType pgtype.Text
	AssigneeID   pgtype.UUID
	CreatorID    pgtype.UUID
}

// ApplyFieldsInput is a title/description/due-date overwrite.
type ApplyFieldsInput struct {
	WorkspaceID pgtype.UUID
	IssueID     pgtype.UUID
	Title       string
	Description string
	DueDate     pgtype.Date
}

// ApplyFieldsResult reports what an overwrite actually changed.
type ApplyFieldsResult struct {
	Issue db.Issue
	// ContentChanged is the title or description moving — the trigger for the
	// notify webhook, because that is what an agent must re-read.
	ContentChanged bool
	// AnyChanged also covers a due-date-only edit.
	AnyChanged bool
}

// Store is the persistence the sync needs. Declared here so a test can drive the
// sync without a database; *db.Queries satisfies it as-is.
type Store interface {
	GetJiraIssueLinkByKey(ctx context.Context, arg db.GetJiraIssueLinkByKeyParams) (db.JiraIssueLink, error)
	CreateJiraIssueLink(ctx context.Context, arg db.CreateJiraIssueLinkParams) (db.JiraIssueLink, error)
	UpdateJiraIssueLinkSynced(ctx context.Context, arg db.UpdateJiraIssueLinkSyncedParams) error
	TombstoneJiraIssueLink(ctx context.Context, issueID pgtype.UUID) error
	ListJiraStatusMappings(ctx context.Context, connectionID pgtype.UUID) ([]db.JiraStatusMapping, error)
	ListJiraIssueLinkKeysForConnection(ctx context.Context, arg db.ListJiraIssueLinkKeysForConnectionParams) ([]string, error)
	RecordJiraConnectionPoll(ctx context.Context, id pgtype.UUID) error
	RecordJiraConnectionError(ctx context.Context, arg db.RecordJiraConnectionErrorParams) error
}

// Syncer runs one pass over one connection. It owns no goroutines; the
// scheduler calls Run per connection per tick.
type Syncer struct {
	Queries Store

	// OpenToken decrypts api_token_encrypted. Supplied by the caller so this
	// package does not depend on the handler's secretbox wiring.
	OpenToken func(string) (string, error)

	// Client is overridable for tests. Nil means NewClient().
	Client *Client

	Issues Issues

	// Notify posts the change webhook. Nil means no notification. It receives
	// the issue id and the Jira display payload.
	Notify func(ctx context.Context, webhookURL string, payload NotifyPayload) error

	// Now is overridable for tests.
	Now func() time.Time
}

// NotifyPayload is POSTed to the configured autopilot webhook when an issue's
// content changes. issue_id lives inside eventPayload, not at the top level:
// normalizeWebhookPayload keeps only `event` and `eventPayload` when both are
// present, so a top-level issue_id would be dropped before the run is persisted.
type NotifyPayload struct {
	Event        string       `json:"event"`
	EventPayload NotifyEvent  `json:"eventPayload"`
}

// NotifyEvent is the inner payload shape the autopilot reads.
type NotifyEvent struct {
	IssueID pgtype.UUID `json:"-"`
	IssueIDText string  `json:"issue_id"`
	Issue   NotifyIssue  `json:"issue"`
	Display NotifyDisplay `json:"display"`
}

type NotifyIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary string `json:"summary"`
		Status  struct {
			Name string `json:"name"`
		} `json:"status"`
	} `json:"fields"`
}

type NotifyDisplay struct {
	Key     string `json:"key"`
	Summary string `json:"summary"`
	Status  string `json:"status"`
	Updated string `json:"updated"`
	URL     string `json:"url"`
}

// Result summarizes one tick, for logs and the scheduler's audit row.
type Result struct {
	Created   int
	Updated   int
	Unchanged int
	Ignored   int
	Notified  int
	Errors    int
}

// Run executes one sync pass for a connection.
//
// The order matters: search, refetch already-linked keys, process, then record
// the watermark. Only a fully processed issue advances its watermark, so a
// failure retries on the next tick instead of silently dropping the update.
func (s *Syncer) Run(ctx context.Context, conn db.JiraConnection) (Result, error) {
	var res Result
	if conn.Status != "active" {
		return res, nil
	}
	creds, err := connectionCredentials(conn, s.OpenToken)
	if err != nil {
		return res, err
	}
	client := s.Client
	if client == nil {
		client = NewClient()
	}
	mappings, err := s.mappings(ctx, conn.ID)
	if err != nil {
		return res, fmt.Errorf("load status map: %w", err)
	}

	seen := make(map[string]bool)
	process := func(issue Issue) {
		if seen[issue.Key] {
			return
		}
		seen[issue.Key] = true
		created, updated, notified, ignored, err := s.apply(ctx, conn, mappings, issue)
		switch {
		case err != nil:
			res.Errors++
			slog.Warn("jira sync: failed to apply issue",
				"connection_id", uuidText(conn.ID), "jira_key", issue.Key, "error", err)
		case ignored:
			res.Ignored++
		case created:
			res.Created++
		case updated:
			res.Updated++
		default:
			res.Unchanged++
		}
		if notified {
			res.Notified++
		}
	}

	// 1. The user's JQL, with the sync's own time window merged in.
	window := windowMinutesFor(int(conn.PollIntervalMinutes))
	jql := BuildJQL(conn.Jql, window)
	found, err := client.Search(ctx, creds, jql, int(conn.PollIntervalMinutes)*10)
	if err != nil {
		return res, err
	}
	for _, issue := range found {
		process(issue)
	}

	// 2. Issues already linked, regardless of the JQL. A ticket reassigned away
	// or dropped by a narrowed JQL would otherwise stop being followed — and
	// never close the Multica issue when it finishes.
	keys, err := s.linkedKeys(ctx, conn.ID)
	if err != nil {
		return res, fmt.Errorf("load linked keys: %w", err)
	}
	for _, batch := range chunk(keys, keyBatchSize, keyBatchRounds) {
		linked, err := client.SearchByKeys(ctx, creds, batch)
		if err != nil {
			return res, err
		}
		for _, issue := range linked {
			process(issue)
		}
	}

	if err := s.Queries.RecordJiraConnectionPoll(ctx, conn.ID); err != nil {
		slog.Warn("jira sync: record poll failed", "connection_id", uuidText(conn.ID), "error", err)
	}
	return res, nil
}

// apply handles one Jira issue: create the linked Multica issue or update it.
// Returns (created, updated, notified, ignored, err).
func (s *Syncer) apply(
	ctx context.Context,
	conn db.JiraConnection,
	mappings []Mapping,
	issue Issue,
) (created, updated, notified, ignored bool, err error) {
	link, linkErr := s.Queries.GetJiraIssueLinkByKey(ctx, db.GetJiraIssueLinkByKeyParams{
		ConnectionID: conn.ID,
		JiraKey:      issue.Key,
	})
	hasLink := linkErr == nil
	if linkErr != nil && !errors.Is(linkErr, pgx.ErrNoRows) {
		return false, false, false, false, fmt.Errorf("load link: %w", linkErr)
	}
	if hasLink && link.IgnoredAt.Valid {
		// A tombstone: the user deleted the Multica issue (or unmapped it).
		// Never re-create it.
		return false, false, false, true, nil
	}

	targetStatus := ResolveStatus(mappings, issue.Status, issue.Category)

	if !hasLink {
		issueID, row, err := s.Issues.CreateJiraIssue(ctx, CreateIssueInput{
			WorkspaceID:  conn.WorkspaceID,
			ProjectID:    conn.ProjectID,
			ConnectionID: conn.ID,
			Title:        titleFor(issue),
			Description:  descriptionFor(issue),
			DueDate:      parseDueDate(issue.DueDate),
			Status:       initialStatus(targetStatus),
			AssigneeType: conn.AssigneeType,
			AssigneeID:   conn.AssigneeID,
			CreatorID:    conn.CreatedByID,
		})
		if err != nil {
			return false, false, false, false, fmt.Errorf("create issue: %w", err)
		}
		if _, err := s.Queries.CreateJiraIssueLink(ctx, db.CreateJiraIssueLinkParams{
			WorkspaceID:        conn.WorkspaceID,
			ConnectionID:       conn.ID,
			IssueID:            issueID,
			JiraKey:            issue.Key,
			JiraUpdated:        issue.Updated,
			JiraStatusName:     pgtype.Text{String: issue.Status, Valid: issue.Status != ""},
			JiraStatusCategory: pgtype.Text{String: issue.Category, Valid: issue.Category != ""},
		}); err != nil {
			return false, false, false, false, fmt.Errorf("create link: %w", err)
		}
		_ = row
		// A fresh issue counts as a change: a ticket that already sits in an
		// unmapped status would otherwise never get an agent to evaluate it.
		notified = s.notify(ctx, conn, issue, issueID)
		return true, false, notified, false, nil
	}

	// Already linked. Skip the work when Jira has not moved.
	if link.JiraUpdated == issue.Updated {
		return false, false, false, false, nil
	}
	if !link.IssueID.Valid {
		// Tombstoned without ignored_at cannot happen; treat as ignored.
		return false, false, false, true, nil
	}
	issueID := link.IssueID

	applyResult, err := s.Issues.ApplyFields(ctx, ApplyFieldsInput{
		WorkspaceID: conn.WorkspaceID,
		IssueID:     issueID,
		Title:       titleFor(issue),
		Description: descriptionFor(issue),
		DueDate:     parseDueDate(issue.DueDate),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The issue was deleted between the link read and the write. Tombstone
			// so it is not re-created.
			if err := s.Queries.TombstoneJiraIssueLink(ctx, issueID); err != nil {
				slog.Warn("jira sync: tombstone failed", "issue_id", uuidText(issueID), "error", err)
			}
			return false, false, false, true, nil
		}
		return false, false, false, false, fmt.Errorf("apply fields: %w", err)
	}
	changed := applyResult.AnyChanged
	contentChanged := applyResult.ContentChanged

	if targetStatus != "" {
		allowed, err := s.Issues.StatusInWorkflow(ctx, conn.WorkspaceID, issueID, targetStatus)
		if err != nil {
			return false, false, false, false, fmt.Errorf("check workflow status: %w", err)
		}
		if !allowed {
			// The mapped status left the project's workflow after the map was
			// saved. Keep the issue where it is and say so, rather than forcing a
			// status the workflow rejects.
			msg := fmt.Sprintf("Jira status %q maps to %q, which is not in this issue's workflow", issue.Status, targetStatus)
			if err := s.Queries.RecordJiraConnectionError(ctx, db.RecordJiraConnectionErrorParams{
				ID: conn.ID, LastError: pgtype.Text{String: msg, Valid: true},
			}); err != nil {
				slog.Warn("jira sync: record error failed", "connection_id", uuidText(conn.ID), "error", err)
			}
		} else if _, statusChanged, err := s.Issues.SetStatus(ctx, conn.WorkspaceID, issueID, targetStatus); err != nil {
			return false, changed, false, false, fmt.Errorf("set status: %w", err)
		} else if statusChanged {
			changed = true
		}
	}

	// Notify only when the content an agent reads really changed. A status-only
	// move or a due-date edit must not spend an agent run.
	if contentChanged {
		notified = s.notify(ctx, conn, issue, issueID)
	}

	if err := s.Queries.UpdateJiraIssueLinkSynced(ctx, db.UpdateJiraIssueLinkSyncedParams{
		ID:                 link.ID,
		JiraUpdated:        issue.Updated,
		JiraStatusName:     pgtype.Text{String: issue.Status, Valid: issue.Status != ""},
		JiraStatusCategory: pgtype.Text{String: issue.Category, Valid: issue.Category != ""},
	}); err != nil {
		return false, changed, notified, false, fmt.Errorf("advance watermark: %w", err)
	}
	return false, changed, notified, false, nil
}

func (s *Syncer) mappings(ctx context.Context, connectionID pgtype.UUID) ([]Mapping, error) {
	rows, err := s.Queries.ListJiraStatusMappings(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	out := make([]Mapping, 0, len(rows))
	for _, r := range rows {
		out = append(out, Mapping{JiraStatusName: r.JiraStatusName, MulticaStatusKey: r.MulticaStatusKey})
	}
	return out, nil
}

// linkedKeys pages the keys this connection tracks, up to keyBatchRounds pages.
func (s *Syncer) linkedKeys(ctx context.Context, connectionID pgtype.UUID) ([]string, error) {
	var all []string
	after := ""
	for round := 0; round < keyBatchRounds; round++ {
		page, err := s.Queries.ListJiraIssueLinkKeysForConnection(ctx, db.ListJiraIssueLinkKeysForConnectionParams{
			ConnectionID: connectionID,
			AfterKey:     after,
			PageSize:     keyBatchSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < keyBatchSize {
			break
		}
		after = page[len(page)-1]
	}
	return all, nil
}

func (s *Syncer) notify(ctx context.Context, conn db.JiraConnection, issue Issue, issueID pgtype.UUID) bool {
	if s.Notify == nil || !conn.NotifyWebhookUrl.Valid || strings.TrimSpace(conn.NotifyWebhookUrl.String) == "" {
		return false
	}
	payload := NotifyPayload{Event: "jira:issue_updated"}
	payload.EventPayload.IssueIDText = uuidText(issueID)
	payload.EventPayload.Issue.Key = issue.Key
	payload.EventPayload.Issue.Fields.Summary = issue.Summary
	payload.EventPayload.Issue.Fields.Status.Name = issue.Status
	payload.EventPayload.Display = NotifyDisplay{
		Key:     issue.Key,
		Summary: issue.Summary,
		Status:  issue.Status,
		Updated: issue.Updated,
		URL:     issue.URL,
	}
	if err := s.Notify(ctx, conn.NotifyWebhookUrl.String, payload); err != nil {
		slog.Warn("jira sync: notify webhook failed",
			"connection_id", uuidText(conn.ID), "jira_key", issue.Key, "error", err)
		return false
	}
	return true
}

// titleFor prefers the Jira summary. Jira requires a summary, so this is only
// empty for a malformed payload; the key keeps the issue identifiable.
func titleFor(issue Issue) string {
	if strings.TrimSpace(issue.Summary) != "" {
		return issue.Summary
	}
	return issue.Key
}

// descriptionFor builds the issue body: the Jira link and the rendered
// description. The key is included so a reader can find the ticket even if the
// URL is missing.
func descriptionFor(issue Issue) string {
	var b strings.Builder
	b.WriteString("Jira: ")
	b.WriteString(issue.Key)
	if issue.URL != "" {
		b.WriteString(" — ")
		b.WriteString(issue.URL)
	}
	b.WriteString("\n")
	if issue.DescPlain != "" {
		b.WriteString("\n")
		b.WriteString(issue.DescPlain)
	}
	return b.String()
}

// initialStatus is what a newly created issue starts in. A mapped closing
// status is respected so an already-finished ticket is filed finished, but
// otherwise the issue starts in todo, where it is actionable.
func initialStatus(mapped string) string {
	if mapped != "" {
		return mapped
	}
	return "todo"
}

// parseDueDate converts Jira's yyyy-mm-dd into a date. An absent or malformed
// value is "no due date" rather than a failure: the rest of the ticket still
// syncs.
func parseDueDate(s string) pgtype.Date {
	s = strings.TrimSpace(s)
	if s == "" {
		return pgtype.Date{}
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return pgtype.Date{}
	}
	return pgtype.Date{Time: t, Valid: true}
}

// chunk splits keys into batches, keeping at most rounds batches.
func chunk(keys []string, size, rounds int) [][]string {
	if len(keys) == 0 {
		return nil
	}
	var out [][]string
	for i := 0; i < len(keys) && len(out) < rounds; i += size {
		end := i + size
		if end > len(keys) {
			end = len(keys)
		}
		out = append(out, keys[i:end])
	}
	return out
}

// PostNotify is the default Notify implementation: a POST with an idempotency
// key derived from the Jira key and updated timestamp, so a retry of the same
// change does not start a second run.
func PostNotify(httpClient *http.Client) func(context.Context, string, NotifyPayload) error {
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: notifyTimeout}
	}
	return func(ctx context.Context, webhookURL string, payload NotifyPayload) error {
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		key := payload.EventPayload.Display.Key + ":" + payload.EventPayload.Display.Updated
		req.Header.Set("Idempotency-Key", key)

		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			detail, _ := io.ReadAll(io.LimitReader(res.Body, 200))
			return fmt.Errorf("notify webhook HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(detail)))
		}
		io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return nil
	}
}
