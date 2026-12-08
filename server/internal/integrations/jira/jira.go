// Package jira is the one-way Jira -> Multica integration.
//
// Jira's own webhook and Automation features need Jira System Administrator,
// which a normal account does not have, so this package polls the Jira REST API
// with a personal API token instead. The token carries only the permissions of
// the person who owns it, which is exactly the access a normal user already
// has.
//
// Scope is deliberately narrow: the user's own JQL decides which Jira issues
// are in play, and only those issues reach Multica. One Jira key maps to one
// Multica issue for its lifetime (jira_issue_link), so a changing ticket updates
// the same issue instead of filing a new one per change.
package jira

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ErrUnauthorized is returned when Jira rejects the credentials (HTTP 401/403).
// Callers surface it as a credential problem rather than a transport failure:
// retrying another endpoint cannot fix it, and the connection should stop
// polling rather than hammer the site.
var ErrUnauthorized = errors.New("jira: credentials rejected")

// Credentials is the resolved pair a connection authenticates with. Jira Cloud
// wants HTTP Basic with the account email as the username; an empty email is
// rejected (401), and a `Bearer` token is rejected (403).
type Credentials struct {
	BaseURL  string
	Email    string
	APIToken string
}

func (c Credentials) apiVersion() int {
	if c.Email != "" && c.APIToken != "" {
		return 3
	}
	return 2
}

// Issue is the subset of a Jira issue the sync works with. Jira's payload is
// far larger; decoding only these fields keeps the API stable as other fields
// change shape.
type Issue struct {
	Key       string
	Summary   string
	Status    string
	Category  string // statusCategory.key: new | indeterminate | done
	Updated   string // fields.updated, RFC3339 with the site's offset
	DueDate   string // fields.duedate, yyyy-mm-dd, empty when unset
	Type      string
	Priority  string
	Assignee  string
	URL       string
	DescPlain string // description rendered from ADF to plain text
}

// Client is a minimal Jira Cloud REST client. One instance per request; it is
// cheap and has no internal state beyond an *http.Client it does not own.
type Client struct {
	HTTP *http.Client
}

// NewClient returns a client with a default timeout. Callers that need a
// different transport (tests) construct Client directly.
func NewClient() *Client {
	return &Client{HTTP: &http.Client{Timeout: defaultTimeout}}
}

func basicAuth(c Credentials) string {
	pair := base64.StdEncoding.EncodeToString([]byte(c.Email + ":" + c.APIToken))
	return "Basic " + pair
}

// searchPaths lists the search endpoints to try, current first. Cloud moved the
// search endpoint to /search/jql; the older /search still answers on many sites
// but is being sunset, so trying the current one first keeps a sunset warning
// from becoming a hard failure later.
func searchPaths(version int) []string {
	if version == 3 {
		return []string{"/rest/api/3/search/jql", "/rest/api/3/search"}
	}
	return []string{"/rest/api/2/search"}
}

// BuildJQL appends the sync's relative time window to the user's JQL.
//
// The window is always merged in, never left to the stored value. The stored
// JQL comes from a form and is typically "assignee = currentUser()" with no time
// predicate at all; without this the poll would page through the account's whole
// history every few minutes.
//
// Jira reads a timestamp with no offset in the ACCOUNT's timezone, not UTC, so a
// bare UTC string shifts the window by the account offset. A relative expression
// sidesteps the offset entirely and is what Jira documents for "recently
// changed".
func BuildJQL(userJQL string, windowMinutes int) string {
	base := strings.TrimSpace(userJQL)
	if base == "" {
		base = DefaultJQL
	}
	base = stripOrderBy(base)
	window := fmt.Sprintf("updated >= -%dm", windowMinutes)
	if base == "" {
		return window + " ORDER BY updated ASC"
	}
	return fmt.Sprintf("(%s) AND %s ORDER BY updated ASC", base, window)
}

// DefaultJQL is what the UI pre-fills: the issues assigned to the token's owner.
// currentUser() is the token holder, so this needs no email in the query and
// does not leak one into the stored configuration.
const DefaultJQL = "assignee = currentUser() ORDER BY updated ASC"

// stripOrderBy removes a trailing ORDER BY clause so BuildJQL can supply its
// own. Users copy JQL from Jira's advanced search, which includes one.
func stripOrderBy(jql string) string {
	upper := strings.ToUpper(jql)
	if i := strings.LastIndex(upper, "ORDER BY"); i >= 0 {
		return strings.TrimSpace(jql[:i])
	}
	return jql
}

// windowMinutesFor derives the lookback from the poll cadence. Asking for a
// window wider than the interval means a slow tick or a clock drift cannot drop
// an update; the per-issue watermark removes anything already handled.
func windowMinutesFor(pollIntervalMinutes int) int {
	minutes := pollIntervalMinutes * 3
	if minutes < 5 {
		minutes = 5
	}
	return minutes
}

// Search runs the JQL and returns the matching issues.
func (c *Client) Search(ctx context.Context, creds Credentials, jql string, limit int) ([]Issue, error) {
	return c.pageSearch(ctx, creds, jql, limit)
}

// SearchByKeys fetches issues by key, ignoring the user's JQL.
//
// This is how an already-linked issue keeps being followed: a ticket that is
// reassigned away, or dropped by a narrowed JQL, disappears from the search
// result, and without this the Multica issue would silently stop tracking it —
// including never closing when the ticket is finished.
func (c *Client) SearchByKeys(ctx context.Context, creds Credentials, keys []string) ([]Issue, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = fmt.Sprintf("%q", strings.TrimSpace(k))
	}
	jql := "key IN (" + strings.Join(quoted, ",") + ") ORDER BY updated ASC"
	return c.pageSearch(ctx, creds, jql, len(keys))
}

// Status is one status a site defines, with its fixed category. The category is
// what makes the default Done rule survive a renamed workflow.
type Status struct {
	Name     string `json:"name"`
	Category string `json:"category"`
}

// ListStatuses returns every status the site defines, keyed by name.
//
// The UI needs this to render the status map: it must offer the real status
// names and derive the Done default from statusCategory rather than guess from
// search results.
func (c *Client) ListStatuses(ctx context.Context, creds Credentials) ([]Status, error) {
	var raw []struct {
		Name           string `json:"name"`
		StatusCategory struct {
			Key string `json:"key"`
		} `json:"statusCategory"`
	}
	if err := c.get(ctx, creds, "/rest/api/3/status", &raw); err != nil {
		return nil, err
	}
	out := make([]Status, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, s := range raw {
		if s.Name == "" || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		out = append(out, Status{Name: s.Name, Category: s.StatusCategory.Key})
	}
	return out, nil
}

// connectionCredentials decrypts a stored connection into the pair the client
// needs. The box decrypts api_token_encrypted; the caller supplies it so this
// package never depends on the handler's secretbox wiring.
func connectionCredentials(conn db.JiraConnection, open func(string) (string, error)) (Credentials, error) {
	token, err := open(conn.ApiTokenEncrypted)
	if err != nil {
		return Credentials{}, fmt.Errorf("decrypt jira token: %w", err)
	}
	return Credentials{BaseURL: strings.TrimRight(conn.BaseUrl, "/"), Email: conn.Email, APIToken: token}, nil
}

// uuidText renders a pgtype.UUID for logs and messages.
func uuidText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", u.Bytes[0:4], u.Bytes[4:6], u.Bytes[6:8], u.Bytes[8:10], u.Bytes[10:16])
}
