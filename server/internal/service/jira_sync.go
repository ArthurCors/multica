package service

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/integrations/jira"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// JiraSyncIssues adapts IssueService to the behaviour the Jira sync needs.
//
// It lives here, not in the jira package, so the integration depends on an
// interface it declares while the concrete issue-creation pipeline (duplicate
// guard, issue counter, workflow limits, event bus) stays owned by the service
// that already implements it for every other creator.
type JiraSyncIssues struct {
	Service *IssueService
}

// CreateJiraIssue files a new Multica issue for a Jira ticket.
//
// Three deliberate differences from a manual create:
//   - AllowDuplicate is true: the Jira key is the identity, so a Jira ticket
//     whose summary happens to match an existing issue must still get its own.
//   - The issue is created with no assignee, so the create-time assign path
//     cannot enqueue an agent run; the assignee is applied right after, without
//     a run, and the notify webhook is the single trigger.
//   - origin_type is 'jira' with the connection id as origin_id.
func (a JiraSyncIssues) CreateJiraIssue(ctx context.Context, in jira.CreateIssueInput) (pgtype.UUID, db.Issue, error) {
	creatorType := "member"
	creatorID := in.CreatorID
	if !creatorID.Valid {
		// A connection always records who made it (the handler stamps the
		// member), so this only happens for a row written outside the API. Fail
		// with a message the connection's last_error shows, rather than filing an
		// issue attributed to nobody.
		return pgtype.UUID{}, db.Issue{}, errors.New("jira connection has no creator to attribute the issue to")
	}

	res, err := a.Service.Create(ctx, IssueCreateParams{
		WorkspaceID:  in.WorkspaceID,
		Title:        in.Title,
		Description:  pgtype.Text{String: in.Description, Valid: in.Description != ""},
		Status:       in.Status,
		Priority:     "none",
		CreatorType:  creatorType,
		CreatorID:    creatorID,
		ProjectID:    in.ProjectID,
		DueDate:      in.DueDate,
		OriginType:   pgtype.Text{String: "jira", Valid: true},
		OriginID:     in.ConnectionID,
		AllowDuplicate: true,
	}, IssueCreateOpts{
		Platform:   "jira",
		AnalyticsAgentID: "",
	})
	if err != nil {
		return pgtype.UUID{}, db.Issue{}, err
	}

	issue := res.Issue
	if in.AssigneeType.Valid && in.AssigneeID.Valid {
		// Applied after create, without the run-enqueue path on purpose.
		if err := a.Service.Queries.SetIssueAssigneeWithoutRun(ctx, db.SetIssueAssigneeWithoutRunParams{
			ID:           issue.ID,
			WorkspaceID:  issue.WorkspaceID,
			AssigneeType: in.AssigneeType,
			AssigneeID:   in.AssigneeID,
		}); err != nil {
			slog.Warn("jira sync: set assignee failed",
				"issue_id", util.UUIDToString(issue.ID), "error", err)
		} else if current, err := a.Service.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
			ID: issue.ID, WorkspaceID: issue.WorkspaceID,
		}); err == nil {
			issue = current
		}
	}
	return issue.ID, issue, nil
}

// ApplyFields overwrites the fields Jira owns and reports what changed.
//
// The comparison happens against the row read inside this call rather than
// against anything the sync cached, so a human edit between ticks is what the
// change decision is made on.
func (a JiraSyncIssues) ApplyFields(ctx context.Context, in jira.ApplyFieldsInput) (jira.ApplyFieldsResult, error) {
	before, err := a.Service.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID: in.IssueID, WorkspaceID: in.WorkspaceID,
	})
	if err != nil {
		return jira.ApplyFieldsResult{}, err
	}
	after, err := a.Service.Queries.ApplyJiraIssueFields(ctx, db.ApplyJiraIssueFieldsParams{
		ID:          in.IssueID,
		WorkspaceID: in.WorkspaceID,
		Title:       in.Title,
		Description: in.Description,
		DueDate:     in.DueDate,
	})
	if err != nil {
		return jira.ApplyFieldsResult{}, err
	}

	contentChanged := before.Title != after.Title || before.Description.String != after.Description.String
	anyChanged := contentChanged || before.DueDate.Time != after.DueDate.Time || before.DueDate.Valid != after.DueDate.Valid

	if anyChanged {
		// Broadcast so an open board reflects the sync, the same way the other
		// background writers do.
		a.broadcast(ctx, after, before.Status)
	}
	return jira.ApplyFieldsResult{Issue: after, ContentChanged: contentChanged, AnyChanged: anyChanged}, nil
}

// SetStatus moves the issue to a status key, reusing the shared status write so
// position re-ranking and the realtime broadcast are identical to a human move.
func (a JiraSyncIssues) SetStatus(ctx context.Context, workspaceID, issueID pgtype.UUID, statusKey string) (db.Issue, bool, error) {
	before, err := a.Service.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID: issueID, WorkspaceID: workspaceID,
	})
	if err != nil {
		return db.Issue{}, false, err
	}
	if before.Status == statusKey {
		return before, false, nil
	}
	after, err := a.Service.Queries.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{
		ID:          issueID,
		WorkspaceID: workspaceID,
		Status:      statusKey,
	})
	if err != nil {
		return db.Issue{}, false, err
	}
	a.broadcast(ctx, after, before.Status)
	return after, true, nil
}

// StatusInWorkflow reports whether the issue's workflow allows statusKey, so a
// mapped status that has left the workflow is reported instead of forced.
func (a JiraSyncIssues) StatusInWorkflow(ctx context.Context, workspaceID, issueID pgtype.UUID, statusKey string) (bool, error) {
	issue, err := a.Service.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID: issueID, WorkspaceID: workspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		return false, err
	}
	def, err := a.workflowFor(ctx, issue)
	if err != nil {
		return false, err
	}
	if def == nil || !def.Limits() {
		return true, nil
	}
	return def.Has(statusKey), nil
}

func (a JiraSyncIssues) workflowFor(ctx context.Context, issue db.Issue) (*issueworkflow.Definition, error) {
	if !issue.ProjectID.Valid {
		return issueworkflow.OutsideProject(ctx, a.Service.Queries, issue.WorkspaceID)
	}
	def, _, err := issueworkflow.ForProject(ctx, a.Service.Queries, issue.WorkspaceID, issue.ProjectID)
	return def, err
}

// broadcast publishes issue:updated so open clients refresh.
func (a JiraSyncIssues) broadcast(ctx context.Context, issue db.Issue, prevStatus string) {
	svc := a.Service
	if svc.Bus == nil {
		return
	}
	prefix := ""
	if ws, err := svc.Queries.GetWorkspace(ctx, issue.WorkspaceID); err == nil {
		prefix = ws.IssuePrefix
	}
	svc.Bus.Publish(events.Event{
		Type:        protocol.EventIssueUpdated,
		WorkspaceID: util.UUIDToString(issue.WorkspaceID),
		ActorType:   "system",
		ActorID:     "",
		Payload: map[string]any{
			"issue":          IssueToMapResolved(ctx, svc.Queries, issue, prefix),
			"status_changed": prevStatus != issue.Status,
			"prev_status":    prevStatus,
		},
	})
}
