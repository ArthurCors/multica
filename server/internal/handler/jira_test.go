package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var jiraTestSeq atomic.Int64

func withJiraBox(t *testing.T) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte("j"), 32))
	if err != nil {
		t.Fatalf("secretbox.New: %v", err)
	}
	prev := testHandler.JiraSecretBox
	testHandler.JiraSecretBox = box
	t.Cleanup(func() { testHandler.JiraSecretBox = prev })
	return box
}

func jiraHandlerRequest(method, path string, body any) *http.Request {
	req := newRequest(method, path, body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", testWorkspaceID)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// cleanupJira removes any connection this test left behind, so a rerun on the
// shared database starts clean.
func cleanupJira(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		ws := util.MustParseUUID(testWorkspaceID)
		if conn, err := testHandler.Queries.GetJiraConnectionByWorkspace(context.Background(), ws); err == nil {
			_ = testHandler.Queries.DeleteJiraConnection(context.Background(), db.DeleteJiraConnectionParams{
				ID: conn.ID, WorkspaceID: ws,
			})
		}
	})
}

func saveJiraOnce(t *testing.T, body map[string]any) JiraConnectionResponse {
	t.Helper()
	req := jiraHandlerRequest(http.MethodPut, "/api/workspaces/"+testWorkspaceID+"/jira/connection", body)
	w := httptest.NewRecorder()
	testHandler.SaveJiraConnection(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("SaveJiraConnection: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Connection JiraConnectionResponse `json:"connection"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Connection
}

func TestJiraConnectionNeverReturnsTheToken(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}
	withJiraBox(t)
	cleanupJira(t)

	conn := saveJiraOnce(t, map[string]any{
		"base_url":  "https://example.atlassian.net",
		"email":     "me@example.com",
		"api_token": "super-secret-token",
	})
	if !conn.HasToken {
		t.Fatal("has_token should be true once a token is stored")
	}
	if conn.Status != "paused" {
		t.Fatalf("a new connection must be saved paused, got %q", conn.Status)
	}

	req := jiraHandlerRequest(http.MethodGet, "/api/workspaces/"+testWorkspaceID+"/jira/connection", nil)
	w := httptest.NewRecorder()
	testHandler.GetJiraConnection(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GetJiraConnection: %d", w.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("super-secret-token")) {
		t.Fatal("the stored token leaked into the GET response")
	}
}

func TestJiraSaveWithoutTokenKeepsTheStoredOne(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}
	withJiraBox(t)
	cleanupJira(t)

	first := saveJiraOnce(t, map[string]any{
		"base_url":  "https://keep.example.atlassian.net",
		"email":     "me@example.com",
		"api_token": "first-token",
	})
	// Re-save without a token, the way the form does after the field is blanked.
	second := saveJiraOnce(t, map[string]any{
		"base_url": "https://keep.example.atlassian.net",
		"email":    "me2@example.com",
	})
	if !second.HasToken {
		t.Fatal("a blank token must keep the stored one, not clear it")
	}
	if second.ID != first.ID {
		t.Fatalf("re-save created a second connection: %s vs %s", second.ID, first.ID)
	}
	if second.Email != "me2@example.com" {
		t.Fatalf("email not updated: %q", second.Email)
	}
}

func TestJiraSaveRejectsUnknownStatusKey(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}
	withJiraBox(t)
	cleanupJira(t)

	req := jiraHandlerRequest(http.MethodPut, "/api/workspaces/"+testWorkspaceID+"/jira/connection", map[string]any{
		"base_url":  "https://badmap.example.atlassian.net",
		"email":     "me@example.com",
		"api_token": "t",
		"status_map": []map[string]string{
			{"jira_status_name": "Done", "multica_status_key": "no_such_status"},
		},
	})
	w := httptest.NewRecorder()
	testHandler.SaveJiraConnection(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a status key outside the catalog must be rejected, got %d %s", w.Code, w.Body.String())
	}
}

func TestJiraStatusMapRoundTrips(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}
	withJiraBox(t)
	cleanupJira(t)

	conn := saveJiraOnce(t, map[string]any{
		"base_url":  "https://map.example.atlassian.net",
		"email":     "me@example.com",
		"api_token": "t",
		"status_map": []map[string]string{
			{"jira_status_name": "Resolved", "multica_status_key": "in_review"},
			{"jira_status_name": "Closed", "multica_status_key": "done"},
		},
	})
	if len(conn.StatusMap) != 2 {
		t.Fatalf("status map = %+v, want 2 rows", conn.StatusMap)
	}
	// Saving a shorter map replaces the whole map: a removed row stops applying.
	conn = saveJiraOnce(t, map[string]any{
		"base_url": "https://map.example.atlassian.net",
		"email":    "me@example.com",
		"status_map": []map[string]string{
			{"jira_status_name": "Closed", "multica_status_key": "done"},
		},
	})
	if len(conn.StatusMap) != 1 || conn.StatusMap[0].JiraStatusName != "Closed" {
		t.Fatalf("replace-all did not drop the removed row: %+v", conn.StatusMap)
	}
}

// makeJiraWebhookAutopilot inserts an autopilot of the given execution mode with
// one generic webhook trigger, and returns the token.
func makeJiraWebhookAutopilot(t *testing.T, mode string) (string, string) {
	t.Helper()
	n := strconv.FormatInt(jiraTestSeq.Add(1), 10)
	runtimeID := dbfx.Runtime(t, "jira-wh-rt-"+n)
	agentID := dbfx.Agent(t, "jira-wh-agent-"+n, runtimeID)
	apID := dbfx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    testWorkspaceID,
		"title":           "jira wh " + n,
		"assignee_type":   "agent",
		"assignee_id":     agentID,
		"status":          "active",
		"execution_mode":  mode,
		"created_by_type": "member",
		"created_by_id":   testUserID,
	})
	token := "awt_jira_" + n
	dbfx.Insert(t, "autopilot_trigger", testutil.Cols{
		"autopilot_id":  apID,
		"kind":          "webhook",
		"enabled":       true,
		"webhook_token": token,
		"provider":      "generic",
	})
	return apID, token
}

func TestJiraValidateWebhookReportsExecutionMode(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}

	runOnlyID, runOnlyToken := makeJiraWebhookAutopilot(t, "run_only")
	_, createToken := makeJiraWebhookAutopilot(t, "create_issue")

	check := func(token string) (ValidateJiraWebhookJSON, int) {
		req := jiraHandlerRequest(http.MethodPost, "/api/workspaces/"+testWorkspaceID+"/jira/connection/validate-webhook", map[string]string{
			"url": "https://multica.test/api/webhooks/autopilots/" + token,
		})
		w := httptest.NewRecorder()
		testHandler.ValidateJiraWebhook(w, req)
		var out ValidateJiraWebhookJSON
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return out, w.Code
	}

	ok, code := check(runOnlyToken)
	if code != http.StatusOK {
		t.Fatalf("run_only webhook: %d", code)
	}
	if !ok.Usable || ok.ExecutionMode != "run_only" {
		t.Fatalf("run_only webhook should be usable: %+v", ok)
	}
	if ok.AutopilotID != runOnlyID {
		t.Fatalf("autopilot id = %s, want %s", ok.AutopilotID, runOnlyID)
	}

	// The trap: a create_issue autopilot files a new issue per delivery, so it
	// must be reported as unusable rather than accepted.
	bad, code := check(createToken)
	if code != http.StatusOK {
		t.Fatalf("create_issue webhook should still resolve: %d", code)
	}
	if bad.Usable || bad.ExecutionMode != "create_issue" {
		t.Fatalf("create_issue webhook must be flagged unusable: %+v", bad)
	}
}

// ValidateJiraWebhookJSON mirrors the response fields the UI reads.
type ValidateJiraWebhookJSON struct {
	AutopilotID   string `json:"autopilot_id"`
	AutopilotName string `json:"autopilot_name"`
	ExecutionMode string `json:"execution_mode"`
	Usable        bool   `json:"usable"`
}

func TestJiraRejectsWebhookFromAnotherWorkspace(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}

	n := strconv.FormatInt(jiraTestSeq.Add(1), 10)
	otherWS := dbfx.Workspace(t, "jira other ws", "jira-other-ws-"+n)
	otherUser := dbfx.User(t, "jira other", "jira-other-"+n+"@multica.test")
	dbfx.Member(t, otherWS, otherUser, "owner")
	runtimeID := dbfx.Runtime(t, "jira-other-rt-"+n, testutil.Cols{"owner_id": otherUser})
	agentID := dbfx.Agent(t, "jira-other-agent-"+n, runtimeID, testutil.Cols{"owner_id": otherUser})
	apID := dbfx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    otherWS,
		"title":           "other ws ap " + n,
		"assignee_type":   "agent",
		"assignee_id":     agentID,
		"status":          "active",
		"execution_mode":  "run_only",
		"created_by_type": "member",
		"created_by_id":   otherUser,
	})
	token := "awt_other_" + n
	dbfx.Insert(t, "autopilot_trigger", testutil.Cols{
		"autopilot_id":  apID,
		"kind":          "webhook",
		"enabled":       true,
		"webhook_token": token,
		"provider":      "generic",
	})

	req := jiraHandlerRequest(http.MethodPost, "/api/workspaces/"+testWorkspaceID+"/jira/connection/validate-webhook", map[string]string{
		"url": "https://multica.test/api/webhooks/autopilots/" + token,
	})
	w := httptest.NewRecorder()
	testHandler.ValidateJiraWebhook(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a webhook owned by another workspace must be refused, got %d %s", w.Code, w.Body.String())
	}
}

func TestJiraUnavailableWithoutSecretBox(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test database not configured")
	}
	prev := testHandler.JiraSecretBox
	testHandler.JiraSecretBox = nil
	t.Cleanup(func() { testHandler.JiraSecretBox = prev })

	req := jiraHandlerRequest(http.MethodGet, "/api/workspaces/"+testWorkspaceID+"/jira/connection", nil)
	w := httptest.NewRecorder()
	testHandler.GetJiraConnection(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GetJiraConnection: %d", w.Code)
	}
	var out struct {
		Available bool `json:"available"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Available {
		t.Fatal("available must be false when MULTICA_JIRA_SECRET_KEY is unset")
	}
	_ = pgtype.Text{}
}
