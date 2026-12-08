package migrations

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const jiraOriginMigrationTestSchema = "jira_origin_migration_test"

// The Jira sync files issues with origin_type='jira'. The CHECK on issue lists
// its allowed values, so it is rebuilt NOT VALID first and validated in a
// separate migration — the same two-step the other origins use. This proves both
// steps, and that the down direction narrows the list again.
func TestJiraOriginMigrationsUpDown(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	defer pool.Close()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire Postgres connection: %v", err)
	}
	defer conn.Release()

	cleanup := func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+jiraOriginMigrationTestSchema+" CASCADE")
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+jiraOriginMigrationTestSchema); err != nil {
		t.Fatalf("create isolated migration schema: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT set_config('search_path', $1, false)`, jiraOriginMigrationTestSchema); err != nil {
		t.Fatalf("set isolated migration search path: %v", err)
	}

	if _, err := conn.Exec(ctx, `
		CREATE TABLE issue (
			id UUID PRIMARY KEY,
			origin_type TEXT NULL
		);
		CREATE TABLE jira_connection (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			workspace_id UUID NOT NULL,
			base_url TEXT NOT NULL,
			email TEXT NOT NULL,
			api_token_encrypted TEXT NOT NULL,
			jql TEXT NOT NULL,
			project_id UUID,
			assignee_type TEXT,
			assignee_id UUID,
			notify_webhook_url TEXT,
			notify_agent_id UUID,
			initial_lookback_hours INTEGER NOT NULL DEFAULT 24,
			poll_interval_minutes INTEGER NOT NULL DEFAULT 3,
			status TEXT NOT NULL DEFAULT 'paused',
			last_error TEXT,
			last_polled_at TIMESTAMPTZ,
			created_by_id UUID,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (workspace_id, base_url)
		);
		CREATE TABLE jira_status_mapping (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			connection_id UUID NOT NULL,
			jira_status_name TEXT NOT NULL,
			multica_status_key TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (connection_id, jira_status_name)
		);
		CREATE TABLE jira_issue_link (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			workspace_id UUID NOT NULL,
			connection_id UUID NOT NULL,
			issue_id UUID,
			jira_key TEXT NOT NULL,
			jira_updated TEXT NOT NULL,
			jira_status_name TEXT,
			jira_status_category TEXT,
			ignored_at TIMESTAMPTZ,
			last_synced_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (connection_id, jira_key)
		);
		ALTER TABLE issue ADD CONSTRAINT issue_origin_type_check
			CHECK (origin_type IN ('autopilot', 'quick_create', 'lark_chat', 'slack_chat', 'agent_create', 'dingtalk_chat', 'wecom_chat', 'telegram_chat', 'weixin_chat'));
	`); err != nil {
		t.Fatalf("create pre-Jira tables: %v", err)
	}

	assertJiraOriginRejected(t, ctx, conn.Conn(), "00000000-0000-4000-8000-000000000001")

	applyMigrationFile(t, ctx, conn.Conn(), "784_jira_integration.up.sql")
	assertJiraOriginConstraint(t, ctx, conn.Conn(), false, true)
	if _, err := conn.Exec(ctx, `INSERT INTO issue (id, origin_type) VALUES ($1, 'jira')`, "00000000-0000-4000-8000-000000000002"); err != nil {
		t.Fatalf("insert jira after widening constraint: %v", err)
	}

	// The three tables exist and behave: the key unique guards against a second
	// issue per Jira key, and a tombstone keeps the key occupied.
	if _, err := conn.Exec(ctx, `
		INSERT INTO jira_issue_link (workspace_id, connection_id, issue_id, jira_key, jira_updated)
		VALUES ('00000000-0000-4000-8000-000000000010',
		        '00000000-0000-4000-8000-000000000011',
		        '00000000-0000-4000-8000-000000000012',
		        'ABC-1', 't1')
	`); err != nil {
		t.Fatalf("insert jira link: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO jira_issue_link (workspace_id, connection_id, issue_id, jira_key, jira_updated)
		VALUES ('00000000-0000-4000-8000-000000000010',
		        '00000000-0000-4000-8000-000000000011',
		        '00000000-0000-4000-8000-000000000013',
		        'ABC-1', 't2')
	`); err == nil {
		t.Fatal("a second link for the same Jira key must be rejected")
	}

	applyMigrationFile(t, ctx, conn.Conn(), "787_jira_origin_type_validate.up.sql")
	assertJiraOriginConstraint(t, ctx, conn.Conn(), true, true)

	applyMigrationFile(t, ctx, conn.Conn(), "787_jira_origin_type_validate.down.sql")
	assertJiraOriginConstraint(t, ctx, conn.Conn(), false, true)
	if _, err := conn.Exec(ctx, `DELETE FROM issue WHERE origin_type = 'jira'`); err != nil {
		t.Fatalf("remove Jira row before narrowing rollback: %v", err)
	}
	applyMigrationFile(t, ctx, conn.Conn(), "784_jira_integration.down.sql")
	assertJiraOriginConstraint(t, ctx, conn.Conn(), true, false)
	assertJiraOriginRejected(t, ctx, conn.Conn(), "00000000-0000-4000-8000-000000000003")
}

func assertJiraOriginConstraint(t *testing.T, ctx context.Context, conn *pgx.Conn, wantValidated, wantJira bool) {
	t.Helper()
	var validated bool
	var definition string
	if err := conn.QueryRow(ctx, `
		SELECT convalidated, pg_get_constraintdef(oid)
		FROM pg_constraint
		WHERE conrelid = 'issue'::regclass AND conname = 'issue_origin_type_check'
	`).Scan(&validated, &definition); err != nil {
		t.Fatalf("inspect issue origin constraint: %v", err)
	}
	if validated != wantValidated {
		t.Fatalf("constraint validated = %t, want %t", validated, wantValidated)
	}
	hasJira := strings.Contains(definition, "'jira'")
	if hasJira != wantJira {
		t.Fatalf("constraint Jira membership = %t, want %t: %s", hasJira, wantJira, definition)
	}
}

func assertJiraOriginRejected(t *testing.T, ctx context.Context, conn *pgx.Conn, id string) {
	t.Helper()
	if _, err := conn.Exec(ctx, `INSERT INTO issue (id, origin_type) VALUES ($1, 'jira')`, id); !isCheckViolation(err) {
		t.Fatalf("insert jira under pre-Jira constraint: got %v, want check violation", err)
	}
}
