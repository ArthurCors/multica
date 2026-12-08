-- =====================
-- Jira connection (one-way Jira -> Multica)
-- =====================

-- name: GetJiraConnectionByWorkspace :one
SELECT * FROM jira_connection
WHERE workspace_id = $1
ORDER BY created_at ASC
LIMIT 1;

-- name: GetJiraConnectionByID :one
SELECT * FROM jira_connection
WHERE id = $1;

-- name: ListActiveJiraConnections :many
-- The scheduler's scope provider: every connection that should be polled.
SELECT * FROM jira_connection
WHERE status = 'active'
ORDER BY id ASC;

-- name: UpsertJiraConnection :one
-- Reconnecting the same site updates in place rather than creating a second
-- row: UNIQUE (workspace_id, base_url) makes that the same connection.
-- A blank api_token_encrypted keeps the stored token (the caller passes the
-- existing ciphertext when the request omitted a new token).
INSERT INTO jira_connection (
    workspace_id, base_url, email, api_token_encrypted, jql,
    project_id, assignee_type, assignee_id,
    notify_webhook_url, notify_agent_id,
    initial_lookback_hours, poll_interval_minutes,
    created_by_id
) VALUES (
    $1, $2, $3, $4, $5,
    sqlc.narg('project_id'), sqlc.narg('assignee_type'), sqlc.narg('assignee_id'),
    sqlc.narg('notify_webhook_url'), sqlc.narg('notify_agent_id'),
    sqlc.arg('initial_lookback_hours'), sqlc.arg('poll_interval_minutes'),
    sqlc.narg('created_by_id')
)
ON CONFLICT (workspace_id, base_url) DO UPDATE SET
    email                  = EXCLUDED.email,
    api_token_encrypted    = EXCLUDED.api_token_encrypted,
    jql                    = EXCLUDED.jql,
    project_id             = EXCLUDED.project_id,
    assignee_type          = EXCLUDED.assignee_type,
    assignee_id            = EXCLUDED.assignee_id,
    notify_webhook_url     = EXCLUDED.notify_webhook_url,
    notify_agent_id        = EXCLUDED.notify_agent_id,
    initial_lookback_hours = EXCLUDED.initial_lookback_hours,
    poll_interval_minutes  = EXCLUDED.poll_interval_minutes,
    updated_at             = now()
RETURNING *;

-- name: SetJiraConnectionStatus :one
UPDATE jira_connection
SET status = sqlc.arg('status'),
    updated_at = now()
WHERE id = $1 AND workspace_id = $2
RETURNING *;

-- name: RecordJiraConnectionPoll :exec
-- The success path: clear the error if there was one and move the watermark.
UPDATE jira_connection
SET last_polled_at = now(),
    last_error = NULL,
    updated_at = now()
WHERE id = $1;

-- name: RecordJiraConnectionError :exec
-- A failed tick records the message without changing status, so a transient
-- blip does not stop polling. Callers that give up (auth failure) set status
-- separately with SetJiraConnectionStatus.
UPDATE jira_connection
SET last_error = $2,
    updated_at = now()
WHERE id = $1;

-- name: DeleteJiraConnection :exec
-- No FKs: sweep the connection's map and links in the same statement so they
-- commit or roll back with it. The target CTE scopes every delete to a
-- connection that really belongs to the workspace, so a wrong workspace_id is
-- a no-op rather than deleting another tenant's rows.
WITH target AS (
    SELECT jira_connection.id
    FROM jira_connection
    WHERE jira_connection.id = $1 AND jira_connection.workspace_id = $2
),
cleared_mappings AS (
    DELETE FROM jira_status_mapping
    WHERE connection_id IN (SELECT target.id FROM target)
),
cleared_links AS (
    DELETE FROM jira_issue_link
    WHERE connection_id IN (SELECT target.id FROM target)
)
DELETE FROM jira_connection
WHERE jira_connection.id = $1 AND jira_connection.workspace_id = $2;

-- name: SweepJiraForWorkspace :exec
-- Workspace teardown. Scoped by workspace_id, which every row carries.
WITH cleared_links AS (
    DELETE FROM jira_issue_link WHERE jira_issue_link.workspace_id = sqlc.arg('workspace_id')::uuid
),
cleared_mappings AS (
    DELETE FROM jira_status_mapping
    WHERE jira_status_mapping.connection_id IN (
        SELECT jira_connection.id FROM jira_connection
        WHERE jira_connection.workspace_id = sqlc.arg('workspace_id')::uuid
    )
)
DELETE FROM jira_connection
WHERE jira_connection.workspace_id = sqlc.arg('workspace_id')::uuid;

-- =====================
-- Status map
-- =====================

-- name: ListJiraStatusMappings :many
SELECT * FROM jira_status_mapping
WHERE connection_id = $1
ORDER BY jira_status_name ASC;

-- name: DeleteJiraStatusMappings :exec
-- Replace-the-whole-map semantics: the caller deletes then inserts, inside one
-- transaction, so a removed row stops applying atomically.
DELETE FROM jira_status_mapping WHERE connection_id = $1;

-- name: InsertJiraStatusMapping :exec
INSERT INTO jira_status_mapping (
    connection_id, jira_status_name, multica_status_key
) VALUES (
    $1, $2, $3
);

-- =====================
-- Issue links
-- =====================

-- name: GetJiraIssueLinkByKey :one
SELECT * FROM jira_issue_link
WHERE connection_id = $1 AND jira_key = $2;

-- name: ListJiraIssueLinks :many
-- Used by the sync to fetch the issues it already tracks: a ticket reassigned
-- away, or dropped by a narrowed JQL, must still be followed to its final
-- status. ordered so paging over keys is stable.
SELECT * FROM jira_issue_link
WHERE connection_id = $1 AND ignored_at IS NULL
ORDER BY jira_key ASC;

-- name: ListJiraIssueLinkKeysForConnection :many
-- One page of the keys this connection already tracks, so the sync can refetch
-- them by key (a ticket reassigned away no longer matches the JQL). Keyset
-- paging on jira_key so repeated pages are stable.
SELECT jira_key FROM jira_issue_link
WHERE connection_id = $1
  AND ignored_at IS NULL
  AND jira_key > sqlc.arg('after_key')::text
ORDER BY jira_key ASC
LIMIT sqlc.arg('page_size')::int;

-- name: CreateJiraIssueLink :one
INSERT INTO jira_issue_link (
    workspace_id, connection_id, issue_id, jira_key,
    jira_updated, jira_status_name, jira_status_category, last_synced_at
) VALUES (
    $1, $2, $3, $4, $5, sqlc.narg('jira_status_name'), sqlc.narg('jira_status_category'), now()
)
ON CONFLICT (connection_id, jira_key) DO NOTHING
RETURNING *;

-- name: UpdateJiraIssueLinkSynced :exec
UPDATE jira_issue_link
SET jira_updated         = sqlc.arg('jira_updated'),
    jira_status_name     = sqlc.narg('jira_status_name'),
    jira_status_category = sqlc.narg('jira_status_category'),
    last_synced_at       = now(),
    updated_at           = now()
WHERE id = $1;

-- name: TombstoneJiraIssueLink :exec
-- Deleting a Multica issue must not let the next poll re-create it. Clear the
-- pointer and stamp ignored_at, keeping the key occupied.
UPDATE jira_issue_link
SET issue_id = NULL,
    ignored_at = now(),
    updated_at = now()
WHERE issue_id = $1 AND issue_id IS NOT NULL;

-- name: SetJiraIssueLinkIgnored :exec
UPDATE jira_issue_link
SET ignored_at = sqlc.narg('ignored_at'),
    updated_at = now()
WHERE id = $1 AND workspace_id = $2;
