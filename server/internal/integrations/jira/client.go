package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultTimeout = 30 * time.Second
	maxBodyBytes   = 8 << 20
	// searchPageSize bounds one page. Jira caps maxResults itself; asking for a
	// large page only to be truncated is wasted work, so keep it modest and page.
	searchPageSize = 100
	// searchPageLimit bounds how many pages one sync drains, so a pathological
	// JQL cannot keep a tick running indefinitely.
	searchPageLimit = 10
)

// jiraIssuePayload mirrors the slice of Jira's issue JSON we decode.
type jiraIssuePayload struct {
	Key    string `json:"key"`
	Self   string `json:"self"`
	Fields struct {
		Summary     string `json:"summary"`
		Description any    `json:"description"`
		DueDate     string `json:"duedate"`
		Updated     string `json:"updated"`
		Status      struct {
			Name           string `json:"name"`
			StatusCategory struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
		Priority *struct {
			Name string `json:"name"`
		} `json:"priority"`
		IssueType *struct {
			Name string `json:"name"`
		} `json:"issuetype"`
		Assignee *struct {
			DisplayName string `json:"displayName"`
		} `json:"assignee"`
	} `json:"fields"`
}

type searchResponse struct {
	Issues []jiraIssuePayload `json:"issues"`
	// Cloud's newer endpoint returns nextPageToken; the older one isOffset.
	NextPageToken string `json:"nextPageToken"`
	IsLast        bool   `json:"isLast"`
	StartAt       int    `json:"startAt"`
	MaxResults    int    `json:"maxResults"`
	Total         int    `json:"total"`
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// do performs one authenticated request and decodes a JSON body into out.
func (c *Client) do(ctx context.Context, creds Credentials, path string, query url.Values, out any) error {
	base := strings.TrimRight(creds.BaseURL, "/")
	if base == "" {
		return errors.New("jira: connection has no base URL")
	}
	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("jira: build request: %w", err)
	}
	req.Header.Set("Authorization", basicAuth(creds))
	req.Header.Set("Accept", "application/json")

	res, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("jira: request failed: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		// Drain a bounded prefix so the message can explain the refusal without
		// reading an unbounded body.
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return fmt.Errorf("%w: HTTP %d %s", ErrUnauthorized, res.StatusCode, strings.TrimSpace(string(detail)))
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return fmt.Errorf("jira: HTTP %d from %s: %s", res.StatusCode, path, strings.TrimSpace(string(detail)))
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, maxBodyBytes))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("jira: decode %s: %w", path, err)
	}
	return nil
}

func (c *Client) get(ctx context.Context, creds Credentials, path string, out any) error {
	return c.do(ctx, creds, path, nil, out)
}

// pageSearch drains the search endpoint, following whichever paging scheme the
// site answers with.
func (c *Client) pageSearch(ctx context.Context, creds Credentials, jql string, limit int) ([]Issue, error) {
	if limit <= 0 {
		limit = searchPageSize
	}
	pageSize := limit
	if pageSize > searchPageSize {
		pageSize = searchPageSize
	}

	var out []Issue
	seen := make(map[string]bool, limit)
	nextToken := ""
	startAt := 0

	for page := 0; page < searchPageLimit; page++ {
		var body searchResponse
		var err error
		ok := false
		for _, path := range searchPaths(creds.apiVersion()) {
			body = searchResponse{}
			q := url.Values{}
			q.Set("jql", jql)
			q.Set("maxResults", fmt.Sprintf("%d", pageSize))
			q.Set("fields", "summary,status,assignee,updated,duedate,priority,issuetype,description")
			if nextToken != "" {
				q.Set("nextPageToken", nextToken)
			} else if startAt > 0 {
				q.Set("startAt", fmt.Sprintf("%d", startAt))
			}
			err = c.do(ctx, creds, path, q, &body)
			if err == nil {
				ok = true
				break
			}
			// A credential problem is final: another endpoint cannot help.
			if errors.Is(err, ErrUnauthorized) {
				return nil, err
			}
		}
		if !ok {
			return nil, err
		}

		for _, raw := range body.Issues {
			issue := summarize(raw)
			if issue.Key == "" || seen[issue.Key] {
				continue
			}
			seen[issue.Key] = true
			out = append(out, issue)
			if len(out) >= limit {
				return out, nil
			}
		}

		switch {
		case body.NextPageToken != "":
			nextToken = body.NextPageToken
		case body.IsLast:
			return out, nil
		case len(body.Issues) == 0:
			return out, nil
		case body.StartAt+len(body.Issues) < body.Total:
			startAt = body.StartAt + len(body.Issues)
		default:
			// Neither paging signal advanced: stop rather than loop on the same
			// page. An endpoint that returns no token and no total is a single
			// page.
			return out, nil
		}
	}
	return out, nil
}

// summarize maps Jira's payload onto the narrow Issue the sync works with.
func summarize(raw jiraIssuePayload) Issue {
	f := raw.Fields
	issue := Issue{
		Key:       raw.Key,
		Summary:   f.Summary,
		Status:    f.Status.Name,
		Category:  f.Status.StatusCategory.Key,
		Updated:   f.Updated,
		DueDate:   f.DueDate,
		DescPlain: adfToText(f.Description),
	}
	if f.Priority != nil {
		issue.Priority = f.Priority.Name
	}
	if f.IssueType != nil {
		issue.Type = f.IssueType.Name
	}
	if f.Assignee != nil {
		issue.Assignee = f.Assignee.DisplayName
	}
	// `self` is the REST URL; the browse URL is the site root plus /browse/KEY.
	if i := strings.Index(raw.Self, "/rest/"); i >= 0 {
		issue.URL = raw.Self[:i] + "/browse/" + raw.Key
	}
	return issue
}

// adfToText renders Jira Cloud's Atlassian Document Format into plain text.
//
// Jira Cloud v3 returns descriptions as an ADF JSON tree, not a string. The
// sync stores plain text on the Multica issue, so the tree is flattened here:
// text nodes concatenate, block nodes separate by a newline. Unknown nodes fall
// through to their content rather than being dropped, so a node type Jira adds
// later degrades to its text instead of vanishing.
func adfToText(doc any) string {
	if doc == nil {
		return ""
	}
	if s, ok := doc.(string); ok {
		// API v2 returns a plain string.
		return s
	}
	var b strings.Builder
	writeADF(&b, doc)
	return strings.TrimSpace(b.String())
}

func writeADF(b *strings.Builder, node any) {
	obj, ok := node.(map[string]any)
	if !ok {
		if arr, ok := node.([]any); ok {
			for _, child := range arr {
				writeADF(b, child)
			}
		}
		return
	}
	switch obj["type"] {
	case "text":
		if text, ok := obj["text"].(string); ok {
			b.WriteString(text)
		}
	case "hardBreak":
		b.WriteString("\n")
	case "paragraph", "heading", "blockquote", "listItem", "codeBlock":
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
	}
	if content, ok := obj["content"]; ok {
		writeADF(b, content)
	}
	switch obj["type"] {
	case "paragraph", "heading", "codeBlock":
		b.WriteString("\n")
	}
}
