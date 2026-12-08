package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// fakeStore is an in-memory Store: enough to drive Run without a database.
type fakeStore struct {
	links      map[string]db.JiraIssueLink // jira_key -> link
	mappings   []db.JiraStatusMapping
	polled     int
	recorded   []string
	createLink int
}

func newFakeStore() *fakeStore {
	return &fakeStore{links: map[string]db.JiraIssueLink{}}
}

func (f *fakeStore) GetJiraIssueLinkByKey(_ context.Context, arg db.GetJiraIssueLinkByKeyParams) (db.JiraIssueLink, error) {
	link, ok := f.links[arg.JiraKey]
	if !ok {
		return db.JiraIssueLink{}, pgx.ErrNoRows
	}
	return link, nil
}

func (f *fakeStore) CreateJiraIssueLink(_ context.Context, arg db.CreateJiraIssueLinkParams) (db.JiraIssueLink, error) {
	f.createLink++
	link := db.JiraIssueLink{
		ConnectionID:       arg.ConnectionID,
		IssueID:            arg.IssueID,
		JiraKey:            arg.JiraKey,
		JiraUpdated:        arg.JiraUpdated,
		JiraStatusName:     arg.JiraStatusName,
		JiraStatusCategory: arg.JiraStatusCategory,
	}
	f.links[arg.JiraKey] = link
	return link, nil
}

func (f *fakeStore) UpdateJiraIssueLinkSynced(_ context.Context, arg db.UpdateJiraIssueLinkSyncedParams) error {
	for key, link := range f.links {
		if link.ID == arg.ID || (link.JiraKey != "" && link.JiraKey == key) {
			link.JiraUpdated = arg.JiraUpdated
			link.JiraStatusName = arg.JiraStatusName
			link.JiraStatusCategory = arg.JiraStatusCategory
			f.links[key] = link
			return nil
		}
	}
	return nil
}

func (f *fakeStore) TombstoneJiraIssueLink(_ context.Context, issueID pgtype.UUID) error {
	for key, link := range f.links {
		if link.IssueID == issueID {
			link.IssueID = pgtype.UUID{}
			link.IgnoredAt = pgtype.Timestamptz{Valid: true}
			f.links[key] = link
		}
	}
	return nil
}

func (f *fakeStore) ListJiraStatusMappings(context.Context, pgtype.UUID) ([]db.JiraStatusMapping, error) {
	return f.mappings, nil
}

func (f *fakeStore) ListJiraIssueLinkKeysForConnection(_ context.Context, arg db.ListJiraIssueLinkKeysForConnectionParams) ([]string, error) {
	var out []string
	for key, link := range f.links {
		if key > arg.AfterKey && !link.IgnoredAt.Valid {
			out = append(out, key)
		}
	}
	return out, nil
}

func (f *fakeStore) RecordJiraConnectionPoll(context.Context, pgtype.UUID) error {
	f.polled++
	return nil
}

func (f *fakeStore) RecordJiraConnectionError(_ context.Context, arg db.RecordJiraConnectionErrorParams) error {
	f.recorded = append(f.recorded, arg.LastError.String)
	return nil
}

// fakeIssues records what the sync asked the issue service to do.
type fakeIssues struct {
	created      []CreateIssueInput
	applied      []ApplyFieldsInput
	statuses     []string
	nextIssueID  pgtype.UUID
	applyResult  ApplyFieldsResult
	applyErr     error
	workflowHas  bool
}

func (f *fakeIssues) CreateJiraIssue(_ context.Context, in CreateIssueInput) (pgtype.UUID, db.Issue, error) {
	f.created = append(f.created, in)
	return f.nextIssueID, db.Issue{ID: f.nextIssueID}, nil
}

func (f *fakeIssues) ApplyFields(_ context.Context, in ApplyFieldsInput) (ApplyFieldsResult, error) {
	f.applied = append(f.applied, in)
	return f.applyResult, f.applyErr
}

func (f *fakeIssues) SetStatus(_ context.Context, _ , _ pgtype.UUID, key string) (db.Issue, bool, error) {
	f.statuses = append(f.statuses, key)
	return db.Issue{}, true, nil
}

func (f *fakeIssues) StatusInWorkflow(context.Context, pgtype.UUID, pgtype.UUID, string) (bool, error) {
	return f.workflowHas, nil
}

// jiraServer serves one canned search response.
func jiraServer(t *testing.T, issues []map[string]any, byKey []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jql := r.URL.Query().Get("jql")
		body := issues
		if len(jql) > 6 && jql[:7] == `key IN ` {
			body = byKey
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issues": body, "isLast": true})
	}))
}

func jiraIssue(key, status, category, updated string) map[string]any {
	return map[string]any{
		"key":  key,
		"self": "https://example.atlassian.net/rest/api/3/issue/" + key,
		"fields": map[string]any{
			"summary": "Summary of " + key,
			"updated": updated,
			"status": map[string]any{
				"name":           status,
				"statusCategory": map[string]any{"key": category},
			},
		},
	}
}

func testConn(baseURL string) db.JiraConnection {
	return db.JiraConnection{
		ID:                   pgtype.UUID{Bytes: [16]byte{1}, Valid: true},
		WorkspaceID:          pgtype.UUID{Bytes: [16]byte{2}, Valid: true},
		BaseUrl:              baseURL,
		Email:                "me@example.com",
		ApiTokenEncrypted:    "sealed",
		Jql:                  DefaultJQL,
		InitialLookbackHours: 24,
		PollIntervalMinutes:  3,
		Status:               "active",
	}
}

func newSyncer(store Store, issues Issues, client *Client) *Syncer {
	return &Syncer{
		Queries:   store,
		OpenToken: func(string) (string, error) { return "token", nil },
		Client:    client,
		Issues:    issues,
		Notify:    func(context.Context, string, NotifyPayload) error { return nil },
	}
}

func TestRunCreatesIssueForNewKey(t *testing.T) {
	srv := jiraServer(t, []map[string]any{jiraIssue("ABC-1", "In Progress", "indeterminate", "2026-12-08T09:00:00.000+0700")}, nil)
	defer srv.Close()

	store := newFakeStore()
	issues := &fakeIssues{nextIssueID: pgtype.UUID{Bytes: [16]byte{9}, Valid: true}}
	res, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Created != 1 || len(issues.created) != 1 {
		t.Fatalf("created = %d, inputs = %d, want 1 and 1", res.Created, len(issues.created))
	}
	if store.createLink != 1 {
		t.Fatalf("link rows created = %d, want 1", store.createLink)
	}
	if got := store.links["ABC-1"].JiraUpdated; got != "2026-12-08T09:00:00.000+0700" {
		t.Fatalf("stored watermark = %q", got)
	}
	// A fresh issue starts in todo when the mapped status is empty.
	if issues.created[0].Status != "todo" {
		t.Fatalf("initial status = %q, want todo for an unmapped status", issues.created[0].Status)
	}
}

func TestRunDoesNotCreateSecondIssueForSameKey(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "In Progress", "indeterminate", "2026-12-08T09:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{}
	res, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.created) != 0 {
		t.Fatalf("second run created %d issues, want 0", len(issues.created))
	}
	if res.Unchanged != 1 {
		t.Fatalf("unchanged = %d, want 1", res.Unchanged)
	}
}

func TestRunNotifiesOnlyOnContentChange(t *testing.T) {
	// Same watermark as the stored link means nothing to do, so no notify.
	payload := []map[string]any{jiraIssue("ABC-1", "Done", "done", "2026-12-08T09:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	notified := 0
	syncer := newSyncer(store, &fakeIssues{}, &Client{HTTP: srv.Client()})
	syncer.Notify = func(context.Context, string, NotifyPayload) error { notified++; return nil }
	conn := testConn(srv.URL)
	conn.NotifyWebhookUrl = pgtype.Text{String: "http://example.test/hook", Valid: true}

	if _, err := syncer.Run(t.Context(), conn); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if notified != 0 {
		t.Fatalf("notified %d times for an unchanged issue, want 0", notified)
	}
}

func TestRunNotifiesWhenContentChanged(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "In Progress", "indeterminate", "2026-12-08T10:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{applyResult: ApplyFieldsResult{ContentChanged: true, AnyChanged: true}}
	notified := 0
	syncer := newSyncer(store, issues, &Client{HTTP: srv.Client()})
	syncer.Notify = func(context.Context, string, NotifyPayload) error { notified++; return nil }
	conn := testConn(srv.URL)
	conn.NotifyWebhookUrl = pgtype.Text{String: "http://example.test/hook", Valid: true}

	if _, err := syncer.Run(t.Context(), conn); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if notified != 1 {
		t.Fatalf("notified %d times for a content change, want 1", notified)
	}
	if store.links["ABC-1"].JiraUpdated != "2026-12-08T10:00:00.000+0700" {
		t.Fatalf("watermark not advanced: %q", store.links["ABC-1"].JiraUpdated)
	}
}

func TestRunClosesWhenStatusMapsToDone(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "Closed", "done", "2026-12-08T10:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{workflowHas: true}
	if _, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.statuses) != 1 || issues.statuses[0] != "done" {
		t.Fatalf("status writes = %v, want [done]", issues.statuses)
	}
}

func TestRunResolvedMapsToInReview(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "Resolved", "done", "2026-12-08T10:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{workflowHas: true}
	if _, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.statuses) != 1 || issues.statuses[0] != "in_review" {
		t.Fatalf("status writes = %v, want [in_review]", issues.statuses)
	}
}

func TestRunSkipsStatusOutsideWorkflow(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "Closed", "done", "2026-12-08T10:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{Bytes: [16]byte{7}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{workflowHas: false}
	if _, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.statuses) != 0 {
		t.Fatalf("forced a status outside the workflow: %v", issues.statuses)
	}
	if len(store.recorded) == 0 {
		t.Fatal("expected the connection to record the workflow mismatch")
	}
}

func TestRunFollowsLinkedKeyDroppedFromJQL(t *testing.T) {
	// The JQL returns nothing, but the ticket is linked, so the by-key search
	// must still find it and close it.
	byKey := []map[string]any{jiraIssue("ABC-9", "Done", "done", "2026-12-08T11:00:00.000+0700")}
	srv := jiraServer(t, nil, byKey)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-9"] = db.JiraIssueLink{
		JiraKey:     "ABC-9",
		IssueID:     pgtype.UUID{Bytes: [16]byte{8}, Valid: true},
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
	}
	issues := &fakeIssues{workflowHas: true}
	if _, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.statuses) != 1 || issues.statuses[0] != "done" {
		t.Fatalf("a reassigned ticket was not followed: statuses=%v", issues.statuses)
	}
}

func TestRunDoesNotResurrectTombstone(t *testing.T) {
	payload := []map[string]any{jiraIssue("ABC-1", "In Progress", "indeterminate", "2026-12-08T12:00:00.000+0700")}
	srv := jiraServer(t, payload, payload)
	defer srv.Close()

	store := newFakeStore()
	store.links["ABC-1"] = db.JiraIssueLink{
		JiraKey:     "ABC-1",
		IssueID:     pgtype.UUID{}, // tombstone
		JiraUpdated: "2026-12-08T09:00:00.000+0700",
		IgnoredAt:   pgtype.Timestamptz{Valid: true},
	}
	issues := &fakeIssues{}
	res, err := newSyncer(store, issues, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(issues.created) != 0 {
		t.Fatal("an ignored key must not be re-created")
	}
	if res.Ignored == 0 {
		t.Fatal("expected the ignored key to be counted")
	}
}

func TestRunStopsOnUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	store := newFakeStore()
	_, err := newSyncer(store, &fakeIssues{}, &Client{HTTP: srv.Client()}).Run(t.Context(), testConn(srv.URL))
	if err == nil || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if store.polled != 0 {
		t.Fatal("a failed poll must not advance the poll watermark")
	}
}

func TestRunIgnoresPausedConnection(t *testing.T) {
	store := newFakeStore()
	conn := testConn("http://127.0.0.1:1")
	conn.Status = "paused"
	res, err := newSyncer(store, &fakeIssues{}, nil).Run(t.Context(), conn)
	if err != nil {
		t.Fatalf("paused connection should be a no-op, got %v", err)
	}
	if res != (Result{}) {
		t.Fatalf("paused connection did work: %+v", res)
	}
}

func TestNotifyPayloadHasIssueIDInsideEventPayload(t *testing.T) {
	// The receiver keeps only event + eventPayload, so issue_id must live inside
	// the latter or it is dropped before the run is persisted.
	var got NotifyPayload
	syncer := &Syncer{Notify: func(_ context.Context, _ string, p NotifyPayload) error {
		got = p
		return nil
	}}
	conn := testConn("http://x")
	conn.NotifyWebhookUrl = pgtype.Text{String: "http://hook", Valid: true}
	if ok := syncer.notify(t.Context(), conn, Issue{Key: "ABC-1", Summary: "s", Status: "Done", Updated: "u"}, pgtype.UUID{Bytes: [16]byte{5}, Valid: true}); !ok {
		t.Fatal("notify returned false")
	}
	if got.EventPayload.IssueIDText == "" {
		t.Fatal("issue_id missing from eventPayload")
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := envelope["issue_id"]; ok {
		t.Fatal("issue_id must not sit at the top level; it is dropped there")
	}
	inner, ok := envelope["eventPayload"].(map[string]any)
	if !ok {
		t.Fatal("eventPayload missing")
	}
	if inner["issue_id"] == "" {
		t.Fatal("eventPayload.issue_id missing")
	}
}
