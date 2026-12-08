package jira

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func isUnauthorized(err error) bool { return errors.Is(err, ErrUnauthorized) }

func TestBuildJQLAlwaysMergesWindow(t *testing.T) {
	tests := []struct {
		name string
		jql  string
		want string
	}{
		{
			name: "default jql gets the window and loses its order by",
			jql:  DefaultJQL,
			want: "(assignee = currentUser()) AND updated >= -9m ORDER BY updated ASC",
		},
		{
			name: "empty falls back to the default",
			jql:  "",
			want: "(assignee = currentUser()) AND updated >= -9m ORDER BY updated ASC",
		},
		{
			name: "a user order by is replaced, not duplicated",
			jql:  "project = ABC order by created DESC",
			want: "(project = ABC) AND updated >= -9m ORDER BY updated ASC",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildJQL(tc.jql, 9); got != tc.want {
				t.Fatalf("BuildJQL(%q) = %q, want %q", tc.jql, got, tc.want)
			}
		})
	}
}

func TestWindowMinutesFor(t *testing.T) {
	if got := windowMinutesFor(1); got != 5 {
		t.Fatalf("a 1 minute interval should use the 5 minute floor, got %d", got)
	}
	if got := windowMinutesFor(30); got != 90 {
		t.Fatalf("a 30 minute interval should look back 90 minutes, got %d", got)
	}
}

func TestADFToText(t *testing.T) {
	doc := map[string]any{
		"type": "doc",
		"content": []any{
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{"type": "text", "text": "First line"},
				},
			},
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{"type": "text", "text": "Second "},
					map[string]any{"type": "text", "text": "line"},
				},
			},
		},
	}
	got := adfToText(doc)
	want := "First line\nSecond line"
	if got != want {
		t.Fatalf("adfToText = %q, want %q", got, want)
	}
	// API v2 returns a plain string.
	if got := adfToText("plain"); got != "plain" {
		t.Fatalf("plain string should pass through, got %q", got)
	}
	if got := adfToText(nil); got != "" {
		t.Fatalf("nil should be empty, got %q", got)
	}
}

func TestSearchMergesWindowAndDecodes(t *testing.T) {
	var gotJQL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotJQL = r.URL.Query().Get("jql")
		if r.Header.Get("Authorization") == "" || r.Header.Get("Authorization") == "Basic " {
			t.Errorf("missing basic auth header")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issues": []any{
				map[string]any{
					"key":  "ABC-1",
					"self": "https://example.atlassian.net/rest/api/3/issue/1",
					"fields": map[string]any{
						"summary":     "Fix the price",
						"duedate":     "2026-12-20",
						"updated":     "2026-12-08T09:22:02.402+0700",
						"description": "Text body",
						"status": map[string]any{
							"name":           "Done",
							"statusCategory": map[string]any{"key": "done"},
						},
						"priority":  map[string]any{"name": "High"},
						"issuetype": map[string]any{"name": "Bug"},
						"assignee":  map[string]any{"displayName": "Tuyen"},
					},
				},
			},
			"isLast": true,
		})
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client()}
	creds := Credentials{BaseURL: srv.URL, Email: "me@example.com", APIToken: "token"}
	issues, err := c.Search(t.Context(), creds, DefaultJQL, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotJQL != DefaultJQL {
		t.Fatalf("server saw jql %q, want the passed jql verbatim", gotJQL)
	}
	if len(issues) != 1 {
		t.Fatalf("got %d issues, want 1", len(issues))
	}
	got := issues[0]
	if got.Key != "ABC-1" || got.Summary != "Fix the price" || got.Category != "done" {
		t.Fatalf("decoded issue = %+v", got)
	}
	if got.URL != "https://example.atlassian.net/browse/ABC-1" {
		t.Fatalf("browse URL = %q", got.URL)
	}
	if got.DescPlain != "Text body" {
		t.Fatalf("description = %q", got.DescPlain)
	}
}

func TestSearchUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errorMessages":["bad token"]}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client()}
	_, err := c.Search(t.Context(), Credentials{BaseURL: srv.URL, Email: "me", APIToken: "x"}, DefaultJQL, 10)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !isUnauthorized(err) {
		t.Fatalf("401 should map to ErrUnauthorized, got %v", err)
	}
}

func TestSearchByKeysIgnoresUserJQL(t *testing.T) {
	var gotJQL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotJQL = r.URL.Query().Get("jql")
		_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{}, "isLast": true})
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client()}
	if _, err := c.SearchByKeys(t.Context(), Credentials{BaseURL: srv.URL, Email: "e", APIToken: "t"}, []string{"ABC-1", "ABC-2"}); err != nil {
		t.Fatalf("SearchByKeys: %v", err)
	}
	want := `key IN ("ABC-1","ABC-2") ORDER BY updated ASC`
	if gotJQL != want {
		t.Fatalf("jql = %q, want %q", gotJQL, want)
	}
}

func TestListStatusesDedupes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]any{
			map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}},
			map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}},
			map[string]any{"name": "Resolved", "statusCategory": map[string]any{"key": "done"}},
		})
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client()}
	got, err := c.ListStatuses(t.Context(), Credentials{BaseURL: srv.URL, Email: "e", APIToken: "t"})
	if err != nil {
		t.Fatalf("ListStatuses: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("statuses = %+v, want 2 unique", got)
	}
}

func TestParseDueDate(t *testing.T) {
	if got := parseDueDate("2026-12-20"); !got.Valid || got.Time.Format("2006-01-02") != "2026-12-20" {
		t.Fatalf("valid date not parsed: %+v", got)
	}
	if got := parseDueDate(""); got.Valid {
		t.Fatal("empty due date should be invalid")
	}
	if got := parseDueDate("not-a-date"); got.Valid {
		t.Fatal("malformed due date should be invalid rather than fail the sync")
	}
}

func TestChunk(t *testing.T) {
	keys := make([]string, 120)
	for i := range keys {
		keys[i] = "K"
	}
	batches := chunk(keys, 50, 4)
	if len(batches) != 3 {
		t.Fatalf("got %d batches for 120 keys at size 50, want 3", len(batches))
	}
	if len(batches[0]) != 50 || len(batches[2]) != 20 {
		t.Fatalf("batch sizes = %d,%d", len(batches[0]), len(batches[2]))
	}
	// rounds caps the work even when more keys exist.
	capped := chunk(keys, 10, 2)
	if len(capped) != 2 {
		t.Fatalf("rounds cap not applied, got %d batches", len(capped))
	}
}
