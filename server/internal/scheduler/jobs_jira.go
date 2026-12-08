package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/jira"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// JobNameJiraSync is the canonical name used in audit rows.
const JobNameJiraSync = "jira_sync"

// jiraPollCadence is the tick interval. Each connection has its own
// poll_interval_minutes; the tick runs more often than the smallest allowed
// interval and lets the per-connection comparison decide whether it is due, so
// one slow connection does not delay the others.
const jiraPollCadence = time.Minute

// JiraSyncJob polls Jira for every active connection and applies changes.
//
// Scoped per connection, so two server instances never sync the same connection
// at once: the scheduler's lease on (job, jira_connection, <id>) is the lock.
func JiraSyncJob(queries *db.Queries, sync ConnectionSyncer) JobSpec {
	return JobSpec{
		Name:              JobNameJiraSync,
		Cadence:           jiraPollCadence,
		CatchUpMode:       CatchUpLatestOnly,
		CatchUpWindow:     time.Hour,
		RunTimeout:        5 * time.Minute,
		StaleTimeout:      10 * time.Minute,
		HeartbeatInterval: 30 * time.Second,
		AllowStaleReentry: true,
		MaxAttempts:       2,
		RetryBackoff:      []time.Duration{time.Minute},
		MaxPlansPerTick:   5,

		Scopes: func(ctx context.Context, _ time.Time) ([]Scope, error) {
			rows, err := queries.ListActiveJiraConnections(ctx)
			if err != nil {
				return nil, err
			}
			scopes := make([]Scope, 0, len(rows))
			for _, row := range rows {
				scopes = append(scopes, Scope{Kind: "jira_connection", ID: util.UUIDToString(row.ID)})
			}
			return scopes, nil
		},
		Handler: func(ctx context.Context, in HandlerInput) (HandlerResult, error) {
			connID, err := util.ParseUUID(in.Scope.ID)
			if err != nil {
				return HandlerResult{}, nil
			}
			conn, err := queries.GetJiraConnectionByID(ctx, connID)
			if err != nil {
				// A connection deleted between the scope read and this tick is a
				// no-op, not a failure.
				return HandlerResult{}, nil
			}
			if conn.Status != "active" {
				return HandlerResult{}, nil
			}
			res, err := sync.SyncConnection(ctx, conn)
			if err != nil {
				if recordErr := queries.RecordJiraConnectionError(ctx, db.RecordJiraConnectionErrorParams{
					ID:        conn.ID,
					LastError: pgtype.Text{String: err.Error(), Valid: true},
				}); recordErr != nil {
					slog.Warn("jira sync: record error failed", "connection_id", in.Scope.ID, "error", recordErr)
				}
				return HandlerResult{}, fmt.Errorf("sync connection %s: %w", in.Scope.ID, err)
			}
			return HandlerResult{
				RowsAffected: int64(res.Created + res.Updated),
				Result: map[string]any{
					"created":   res.Created,
					"updated":   res.Updated,
					"unchanged": res.Unchanged,
					"ignored":   res.Ignored,
					"notified":  res.Notified,
					"errors":    res.Errors,
				},
			}, nil
		},
	}
}

// ConnectionSyncer runs one connection's pass. Declared here so the scheduler
// package does not depend on the concrete syncer.
type ConnectionSyncer interface {
	SyncConnection(ctx context.Context, conn db.JiraConnection) (jira.Result, error)
}
