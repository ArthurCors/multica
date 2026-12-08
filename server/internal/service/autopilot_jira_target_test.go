package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A run_only webhook may name the issue an existing ticket maps to, so the run
// works that issue instead of a fresh one. These cover the three outcomes that
// decide whether work starts at all: a visible issue, an invisible one, and no
// issue id (the ordinary case, which must behave exactly as before).

var jiraTargetSeq atomic.Int64

type jiraTargetFixture struct {
	*testutil.Fixture
	q   *db.Queries
	svc *AutopilotService
}

func newJiraTargetFixture(t *testing.T) jiraTargetFixture {
	t.Helper()
	fx := testutil.New(newResolveOriginatorPool(t), "", "")
	ownerID := fx.User(t, "jira target owner", fmt.Sprintf("jira-target-owner-%d@multica.test", jiraTargetSeq.Add(1)))
	workspaceID := fx.Workspace(t, "jira target ws", fmt.Sprintf("jira-target-ws-%d", jiraTargetSeq.Add(1)))
	fx.Member(t, workspaceID, ownerID, "owner")
	fx.WorkspaceID = workspaceID
	fx.UserID = ownerID

	q := db.New(fx.Pool)
	return jiraTargetFixture{Fixture: fx, q: q}
}

func (f jiraTargetFixture) runOnlyAutopilot(t *testing.T) db.Autopilot {
	t.Helper()
	n := jiraTargetSeq.Add(1)
	runtimeID := f.Runtime(t, fmt.Sprintf("jira-target-rt-%d", n))
	agentID := f.Agent(t, fmt.Sprintf("jira-target-agent-%d", n), runtimeID, testutil.Cols{"owner_id": f.UserID})
	autopilotID := f.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    f.WorkspaceID,
		"title":           fmt.Sprintf("jira-target-ap-%d", n),
		"assignee_type":   "agent",
		"assignee_id":     agentID,
		"status":          "active",
		"execution_mode":  "run_only",
		"created_by_type": "member",
		"created_by_id":   f.UserID,
	})
	ap, err := f.q.GetAutopilot(context.Background(), util.MustParseUUID(autopilotID))
	if err != nil {
		t.Fatalf("load autopilot: %v", err)
	}
	return ap
}

func webhookRun(issueID string) db.AutopilotRun {
	payload := map[string]any{
		"event": "jira:issue_updated",
		"eventPayload": map[string]any{
			"issue_id": issueID,
		},
	}
	raw, _ := json.Marshal(payload)
	return db.AutopilotRun{Source: "webhook", TriggerPayload: raw}
}

func TestRunOnlyTargetIssueUsesWebhookIssueInSameWorkspace(t *testing.T) {
	f := newJiraTargetFixture(t)
	ap := f.runOnlyAutopilot(t)

	issueID := f.Issue(t, "from jira")

	svc := &AutopilotService{Queries: f.q}
	got, err := svc.runOnlyTargetIssue(context.Background(), ap, webhookRun(issueID))
	if err != nil {
		t.Fatalf("runOnlyTargetIssue: %v", err)
	}
	if !got.Valid || util.UUIDToString(got) != issueID {
		t.Fatalf("target issue = %v, want %s", got, issueID)
	}
}

func TestRunOnlyTargetIssueNoIssueIDKeepsPreviousBehaviour(t *testing.T) {
	f := newJiraTargetFixture(t)
	ap := f.runOnlyAutopilot(t)

	svc := &AutopilotService{Queries: f.q}
	// No issue_id in the payload is the ordinary case.
	got, err := svc.runOnlyTargetIssue(context.Background(), ap, db.AutopilotRun{
		Source:         "webhook",
		TriggerPayload: []byte(`{"event":"x","eventPayload":{"key":"ABC-1"}}`),
	})
	if err != nil {
		t.Fatalf("runOnlyTargetIssue: %v", err)
	}
	if got.Valid {
		t.Fatalf("expected no target issue, got %v", got)
	}
}

func TestRunOnlyTargetIssueSkipsForeignOrMissingIssue(t *testing.T) {
	f := newJiraTargetFixture(t)
	ap := f.runOnlyAutopilot(t)
	svc := &AutopilotService{Queries: f.q}

	// A well-formed id that belongs to no issue in this workspace.
	missing := "11111111-1111-1111-1111-111111111111"
	_, err := svc.runOnlyTargetIssue(context.Background(), ap, webhookRun(missing))
	if err == nil {
		t.Fatal("expected a skip for an issue this autopilot cannot see")
	}
	var skipped *errDispatchSkipped
	if !errors.As(err, &skipped) {
		t.Fatalf("a foreign issue must be a skip, not a failure: %v", err)
	}

	// A malformed id is also a skip.
	_, err = svc.runOnlyTargetIssue(context.Background(), ap, webhookRun("not-a-uuid"))
	if err == nil {
		t.Fatal("expected a skip for a malformed issue id")
	}
	if !errors.As(err, &skipped) {
		t.Fatalf("a malformed id must be a skip, not a failure: %v", err)
	}
}

func TestDispatchRunOnlyAttachesTaskToWebhookIssue(t *testing.T) {
	f := newJiraTargetFixture(t)
	ap := f.runOnlyAutopilot(t)

	issueID := f.Issue(t, "jira linked issue")

	svc := &AutopilotService{
		Queries:   f.q,
		TxStarter: f.Pool,
		Bus:       events.New(),
		TaskSvc:   &TaskService{Queries: f.q, TxStarter: f.Pool, Bus: events.New()},
	}
	run := webhookRun(issueID)
	run.AutopilotID = ap.ID
	run.TriggerID = pgtype.UUID{}
	run.Status = "running"
	run.Source = "webhook"

	// dispatchRunOnly needs a persisted run row for the task's autopilot_run_id.
	// 'running' is the in-flight status the scheduler writes; the CHECK on the
	// table does not accept a made-up one.
	runID := f.Insert(t, "autopilot_run", testutil.Cols{
		"autopilot_id": ap.ID,
		"source":       "webhook",
		"status":       "running",
		"trigger_payload": json.RawMessage(
			fmt.Sprintf(`{"event":"jira:issue_updated","eventPayload":{"issue_id":%q}}`, issueID),
		),
	})
	run.ID = util.MustParseUUID(runID)

	if err := svc.dispatchRunOnly(context.Background(), ap, &run, pgtype.UUID{}); err != nil {
		t.Fatalf("dispatchRunOnly: %v", err)
	}

	task, err := f.q.GetAutopilotTaskByRun(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if !task.IssueID.Valid {
		t.Fatal("task was not attached to the webhook's issue")
	}
	if util.UUIDToString(task.IssueID) != issueID {
		t.Fatalf("task issue = %s, want %s", util.UUIDToString(task.IssueID), issueID)
	}
}
