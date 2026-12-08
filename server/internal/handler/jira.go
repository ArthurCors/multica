package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/jira"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// JiraStatusMappingResponse is one row of the editable Jira -> Multica status map.
type JiraStatusMappingResponse struct {
	JiraStatusName   string `json:"jira_status_name"`
	MulticaStatusKey string `json:"multica_status_key"`
}

// JiraConnectionResponse is the JSON shape for a stored Jira connection. The API
// token is never included; has_token is the only hint the UI gets, so a form can
// say "saved" without ever receiving the secret.
type JiraConnectionResponse struct {
	ID                   string                      `json:"id"`
	BaseURL              string                      `json:"base_url"`
	Email                string                      `json:"email"`
	HasToken             bool                        `json:"has_token"`
	JQL                  string                      `json:"jql"`
	ProjectID            string                      `json:"project_id,omitempty"`
	AssigneeType         string                      `json:"assignee_type,omitempty"`
	AssigneeID           string                      `json:"assignee_id,omitempty"`
	NotifyWebhookURL     string                      `json:"notify_webhook_url,omitempty"`
	NotifyAgentID        string                      `json:"notify_agent_id,omitempty"`
	InitialLookbackHours int32                       `json:"initial_lookback_hours"`
	PollIntervalMinutes  int32                       `json:"poll_interval_minutes"`
	Status               string                      `json:"status"`
	LastError            string                      `json:"last_error,omitempty"`
	LastPolledAt         string                      `json:"last_polled_at,omitempty"`
	StatusMap            []JiraStatusMappingResponse `json:"status_map"`
}

func (h *Handler) isJiraConfigured() bool { return h.JiraSecretBox != nil }

func (h *Handler) sealJiraSecret(plaintext string) (string, error) {
	sealed, err := h.JiraSecretBox.Seal([]byte(plaintext))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func (h *Handler) openJiraSecret(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	ciphertext, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	plaintext, err := h.JiraSecretBox.Open(ciphertext)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func (h *Handler) jiraConnectionToResponse(ctx context.Context, conn db.JiraConnection) JiraConnectionResponse {
	rows, err := h.Queries.ListJiraStatusMappings(ctx, conn.ID)
	if err != nil {
		slog.Warn("jira: load status map failed", "connection_id", uuidToString(conn.ID), "error", err)
	}
	mappings := make([]JiraStatusMappingResponse, 0, len(rows))
	for _, r := range rows {
		mappings = append(mappings, JiraStatusMappingResponse{
			JiraStatusName:   r.JiraStatusName,
			MulticaStatusKey: r.MulticaStatusKey,
		})
	}
	return JiraConnectionResponse{
		ID:                   uuidToString(conn.ID),
		BaseURL:              conn.BaseUrl,
		Email:                conn.Email,
		HasToken:             conn.ApiTokenEncrypted != "",
		JQL:                  conn.Jql,
		ProjectID:            optionalUUID(conn.ProjectID),
		AssigneeType:         optionalText(conn.AssigneeType),
		AssigneeID:           optionalUUID(conn.AssigneeID),
		NotifyWebhookURL:     optionalText(conn.NotifyWebhookUrl),
		NotifyAgentID:        optionalUUID(conn.NotifyAgentID),
		InitialLookbackHours: conn.InitialLookbackHours,
		PollIntervalMinutes:  conn.PollIntervalMinutes,
		Status:               conn.Status,
		LastError:            optionalText(conn.LastError),
		LastPolledAt:         optionalTimestamp(conn.LastPolledAt),
		StatusMap:            mappings,
	}
}

// GetJiraConnection (GET /workspaces/{id}/jira/connection).
func (h *Handler) GetJiraConnection(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if !h.isJiraConfigured() {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":   false,
			"configured":  false,
			"connection":  nil,
		})
		return
	}
	member, _ := middleware.MemberFromContext(r.Context())
	canManage := roleAllowed(member.Role, "owner", "admin")

	conn, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusOK, map[string]any{
				"available":  true,
				"configured": true,
				"can_manage": canManage,
				"connection": nil,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load connection")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available":  true,
		"configured": true,
		"can_manage": canManage,
		"connection": h.jiraConnectionToResponse(r.Context(), conn),
	})
}

type jiraConnectionRequest struct {
	BaseURL              string                       `json:"base_url"`
	Email                string                       `json:"email"`
	APIToken             string                       `json:"api_token"`
	JQL                  string                       `json:"jql"`
	ProjectID            string                       `json:"project_id"`
	AssigneeType         string                       `json:"assignee_type"`
	AssigneeID           string                       `json:"assignee_id"`
	NotifyWebhookURL     string                       `json:"notify_webhook_url"`
	NotifyAgentID        string                       `json:"notify_agent_id"`
	InitialLookbackHours int32                        `json:"initial_lookback_hours"`
	PollIntervalMinutes  int32                        `json:"poll_interval_minutes"`
	StatusMap            []JiraStatusMappingResponse  `json:"status_map"`
}

// SaveJiraConnection (PUT /workspaces/{id}/jira/connection).
//
// The connection starts paused on first save: saving it must not file one
// Multica issue per matching Jira ticket before the user has seen the JQL
// match anything. Enabling is a separate call.
func (h *Handler) SaveJiraConnection(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if !h.isJiraConfigured() {
		writeFeatureDisabled(w, "jira_not_configured", "jira integration not configured (MULTICA_JIRA_SECRET_KEY unset)")
		return
	}
	var req jiraConnectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		writeError(w, http.StatusBadRequest, "base_url must be an absolute http(s) URL")
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		writeError(w, http.StatusBadRequest, "email is required")
		return
	}
	jql := strings.TrimSpace(req.JQL)
	if jql == "" {
		jql = jira.DefaultJQL
	}

	// A blank token on update keeps the stored one, so the form can be saved
	// without re-typing a secret it never received back.
	var tokenEnc string
	existing, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	hasExisting := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to load connection")
		return
	}
	if strings.TrimSpace(req.APIToken) != "" {
		tokenEnc, err = h.sealJiraSecret(strings.TrimSpace(req.APIToken))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encrypt token")
			return
		}
	} else if hasExisting {
		tokenEnc = existing.ApiTokenEncrypted
	} else {
		writeError(w, http.StatusBadRequest, "api_token is required")
		return
	}

	var projectID, assigneeID, notifyAgentID pgtype.UUID
	if s := strings.TrimSpace(req.ProjectID); s != "" {
		uuid, ok := parseUUIDOrBadRequest(w, s, "project_id")
		if !ok {
			return
		}
		projectID = uuid
	}
	if s := strings.TrimSpace(req.AssigneeID); s != "" {
		uuid, ok := parseUUIDOrBadRequest(w, s, "assignee_id")
		if !ok {
			return
		}
		assigneeID = uuid
	}
	if s := strings.TrimSpace(req.NotifyAgentID); s != "" {
		uuid, ok := parseUUIDOrBadRequest(w, s, "notify_agent_id")
		if !ok {
			return
		}
		notifyAgentID = uuid
	}

	var assigneeType pgtype.Text
	if t := strings.TrimSpace(req.AssigneeType); t != "" {
		if t != "member" && t != "agent" {
			writeError(w, http.StatusBadRequest, "assignee_type must be member or agent")
			return
		}
		if !assigneeID.Valid {
			writeError(w, http.StatusBadRequest, "assignee_id is required when assignee_type is set")
			return
		}
		assigneeType = pgtype.Text{String: t, Valid: true}
	}

	lookback := req.InitialLookbackHours
	if lookback <= 0 {
		lookback = 24
	}
	poll := req.PollIntervalMinutes
	if poll <= 0 {
		poll = 3
	}

	var createdBy pgtype.UUID
	if member, ok := middleware.MemberFromContext(r.Context()); ok {
		createdBy = member.UserID
	}

	conn, err := h.Queries.UpsertJiraConnection(r.Context(), db.UpsertJiraConnectionParams{
		WorkspaceID:          wsUUID,
		BaseUrl:              baseURL,
		Email:                email,
		ApiTokenEncrypted:    tokenEnc,
		Jql:                  jql,
		ProjectID:            projectID,
		AssigneeType:         assigneeType,
		AssigneeID:           assigneeID,
		NotifyWebhookUrl:     pgtype.Text{String: strings.TrimSpace(req.NotifyWebhookURL), Valid: strings.TrimSpace(req.NotifyWebhookURL) != ""},
		NotifyAgentID:        notifyAgentID,
		InitialLookbackHours: lookback,
		PollIntervalMinutes:  poll,
		CreatedByID:          createdBy,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save connection")
		return
	}

	if req.StatusMap != nil {
		if err := h.replaceStatusMap(r.Context(), wsUUID, conn.ID, req.StatusMap); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"connection": h.jiraConnectionToResponse(r.Context(), conn),
	})
}

// replaceStatusMap validates and swaps the whole map in one transaction, so a
// removed row stops applying atomically with the rows that replace it.
func (h *Handler) replaceStatusMap(ctx context.Context, workspaceID, connectionID pgtype.UUID, rows []JiraStatusMappingResponse) error {
	// Every target key must exist in this workspace's catalog. A key from
	// another tenant, or a typo, is a save-time error rather than a status the
	// sync silently skips later.
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.JiraStatusName)
		key := strings.TrimSpace(row.MulticaStatusKey)
		if name == "" || key == "" {
			return errors.New("each status mapping needs a Jira status name and a Multica status")
		}
		if seen[name] {
			return errors.New("duplicate Jira status name in the map: " + name)
		}
		seen[name] = true
		if _, err := issuestatus.Resolve(ctx, h.Queries, workspaceID, key); err != nil {
			return errors.New("unknown Multica status key: " + key)
		}
	}

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return errors.New("failed to save status map")
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.DeleteJiraStatusMappings(ctx, connectionID); err != nil {
		return errors.New("failed to clear status map")
	}
	for _, row := range rows {
		if err := qtx.InsertJiraStatusMapping(ctx, db.InsertJiraStatusMappingParams{
			ConnectionID:     connectionID,
			JiraStatusName:   strings.TrimSpace(row.JiraStatusName),
			MulticaStatusKey: strings.TrimSpace(row.MulticaStatusKey),
		}); err != nil {
			return errors.New("failed to save status map")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("failed to save status map")
	}
	return nil
}

// DeleteJiraConnection (DELETE /workspaces/{id}/jira/connection).
func (h *Handler) DeleteJiraConnection(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	conn, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load connection")
		return
	}
	if err := h.Queries.DeleteJiraConnection(r.Context(), db.DeleteJiraConnectionParams{
		ID:          conn.ID,
		WorkspaceID: wsUUID,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to remove connection")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SetJiraConnectionStatus (POST /workspaces/{id}/jira/connection/status) flips
// between active and paused. Enabling is what starts polling.
func (h *Handler) SetJiraConnectionStatus(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	status := strings.TrimSpace(req.Status)
	if status != "active" && status != "paused" {
		writeError(w, http.StatusBadRequest, "status must be active or paused")
		return
	}
	conn, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "no jira connection")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load connection")
		return
	}
	updated, err := h.Queries.SetJiraConnectionStatus(r.Context(), db.SetJiraConnectionStatusParams{
		ID:          conn.ID,
		WorkspaceID: wsUUID,
		Status:      status,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update connection")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connection": h.jiraConnectionToResponse(r.Context(), updated),
	})
}

// TestJiraConnection (POST /workspaces/{id}/jira/connection/test) runs the
// configured JQL once and reports how many issues it matches, so a wrong token
// or a broken query is visible while the user is still in the form.
func (h *Handler) TestJiraConnection(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if !h.isJiraConfigured() {
		writeFeatureDisabled(w, "jira_not_configured", "jira integration not configured (MULTICA_JIRA_SECRET_KEY unset)")
		return
	}
	conn, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "save the connection before testing it")
		return
	}
	creds, err := h.jiraCredentials(conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to decrypt the stored token")
		return
	}
	window := 60
	if conn.InitialLookbackHours > 0 {
		window = int(conn.InitialLookbackHours) * 60
	}
	jql := jira.BuildJQL(conn.Jql, window)
	issues, err := jira.NewClient().Search(r.Context(), creds, jql, 50)
	if err != nil {
		if errors.Is(err, jira.ErrUnauthorized) {
			writeError(w, http.StatusBadRequest, "Jira rejected the credentials: check the email and API token")
			return
		}
		slog.Warn("jira: test failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusBadGateway, "could not run the JQL against Jira: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"matched": len(issues),
		"jql":     jql,
		"sample":  sampleKeys(issues),
	})
}

// ListJiraStatuses (GET /workspaces/{id}/jira/connection/statuses) returns the
// site's real statuses with their categories, plus the default map built from
// them. The UI needs this to render the map with real names and to seed Done
// from Jira's own category rather than from guessed names.
func (h *Handler) ListJiraStatuses(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if !h.isJiraConfigured() {
		writeFeatureDisabled(w, "jira_not_configured", "jira integration not configured (MULTICA_JIRA_SECRET_KEY unset)")
		return
	}
	conn, err := h.Queries.GetJiraConnectionByWorkspace(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "save the connection before loading its statuses")
		return
	}
	creds, err := h.jiraCredentials(conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to decrypt the stored token")
		return
	}
	statuses, err := jira.NewClient().ListStatuses(r.Context(), creds)
	if err != nil {
		if errors.Is(err, jira.ErrUnauthorized) {
			writeError(w, http.StatusBadRequest, "Jira rejected the credentials: check the email and API token")
			return
		}
		writeError(w, http.StatusBadGateway, "could not load statuses from Jira: "+err.Error())
		return
	}
	defaults := jira.DefaultMappings(statuses)
	respStatuses := make([]map[string]string, 0, len(statuses))
	for _, s := range statuses {
		respStatuses = append(respStatuses, map[string]string{"name": s.Name, "category": s.Category})
	}
	respDefaults := make([]JiraStatusMappingResponse, 0, len(defaults))
	for _, m := range defaults {
		respDefaults = append(respDefaults, JiraStatusMappingResponse{
			JiraStatusName:   m.JiraStatusName,
			MulticaStatusKey: m.MulticaStatusKey,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"statuses": respStatuses,
		"defaults": respDefaults,
	})
}

// ValidateJiraWebhook (POST /workspaces/{id}/jira/connection/validate-webhook)
// resolves a pasted webhook URL and reports which autopilot it belongs to and,
// critically, its execution_mode. A create_issue autopilot files a new issue
// per delivery, which is exactly what the Jira integration must not do, so the
// UI can warn before the user saves a setting that looks right and behaves wrong.
func (h *Handler) ValidateJiraWebhook(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	token := webhookTokenFromURL(req.URL)
	if token == "" {
		writeError(w, http.StatusBadRequest, "the URL does not look like an autopilot webhook (.../api/webhooks/autopilots/awt_...)")
		return
	}
	trigger, err := h.Queries.GetWebhookTriggerByToken(r.Context(), pgtype.Text{String: token, Valid: true})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "no autopilot webhook matches that URL")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve webhook")
		return
	}
	ap, err := h.Queries.GetAutopilotInWorkspace(r.Context(), db.GetAutopilotInWorkspaceParams{
		ID:          trigger.AutopilotID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "that webhook belongs to another workspace")
		return
	}
	// A run_only autopilot can attach the run to an existing issue; create_issue
	// always files a new one.
	usable := ap.ExecutionMode == "run_only"
	writeJSON(w, http.StatusOK, map[string]any{
		"autopilot_id":   uuidToString(ap.ID),
		"autopilot_name": ap.Title,
		"execution_mode": ap.ExecutionMode,
		"usable":         usable,
		"assignee_type":  ap.AssigneeType,
		"assignee_id":    optionalUUID(ap.AssigneeID),
	})
}

// OpenJiraSecret decrypts a stored Jira API token. Exported so cmd/server can
// hand it to the scheduler's syncer without exposing the secretbox itself.
func (h *Handler) OpenJiraSecret(enc string) (string, error) {
	if h.JiraSecretBox == nil {
		return "", errors.New("jira integration is not configured")
	}
	return h.openJiraSecret(enc)
}

// jiraCredentials decrypts the stored connection into a client credential pair.
func (h *Handler) jiraCredentials(conn db.JiraConnection) (jira.Credentials, error) {
	token, err := h.openJiraSecret(conn.ApiTokenEncrypted)
	if err != nil {
		return jira.Credentials{}, err
	}
	return jira.Credentials{
		BaseURL:  strings.TrimRight(conn.BaseUrl, "/"),
		Email:    conn.Email,
		APIToken: token,
	}, nil
}

// webhookTokenFromURL extracts the awt_ token from a pasted webhook URL.
func webhookTokenFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, p := range parts {
		if p == "autopilots" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func sampleKeys(issues []jira.Issue) []string {
	out := make([]string, 0, len(issues))
	for i, issue := range issues {
		if i >= 10 {
			break
		}
		out = append(out, issue.Key)
	}
	return out
}

func optionalText(t pgtype.Text) string {
	if !t.Valid {
		return ""
	}
	return t.String
}

func optionalUUID(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuidToString(u)
}

func optionalTimestamp(t pgtype.Timestamptz) string {
	if !t.Valid {
		return ""
	}
	return util.TimestampToString(t)
}
