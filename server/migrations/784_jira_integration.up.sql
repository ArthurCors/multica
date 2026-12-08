-- One-way Jira -> Multica integration.
--
-- Jira's own webhook and Automation features need Jira System Administrator,
-- which a normal account does not have, so this integration polls the Jira REST
-- API with a personal API token instead. The token carries only the permissions
-- of the person who owns it, which is exactly the access a normal user already
-- has.
--
-- Per the project migration rules these tables carry NO foreign keys and NO
-- cascades; relationships and dependent cleanup are resolved in application
-- code (DeleteJiraConnection and DeleteIssue each sweep the rows below).
-- Inline UNIQUE constraints stay because they back the ON CONFLICT upsert
-- targets in jira.sql. Secondary indexes live in follow-up single-statement
-- CREATE INDEX CONCURRENTLY migrations.
--
-- api_token_encrypted holds base64-encoded secretbox ciphertext, never
-- plaintext. The box is wired from MULTICA_JIRA_SECRET_KEY in
-- cmd/server/router.go, the same shape MULTICA_VCS_SECRET_KEY uses.
CREATE TABLE IF NOT EXISTS jira_connection (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            UUID NOT NULL,
    base_url                TEXT NOT NULL,
    email                   TEXT NOT NULL,
    api_token_encrypted     TEXT NOT NULL,

    -- The JQL the user configured. The sync always ANDs its own relative
    -- time window onto this, so the stored value does not need a placeholder
    -- and cannot scan the account's whole history by accident.
    jql                     TEXT NOT NULL,

    project_id              UUID,
    assignee_type           TEXT CHECK (assignee_type IN ('member', 'agent')),
    assignee_id             UUID,

    -- Where to POST when an issue's title or description changes, so an
    -- agent re-evaluates the work. Empty means "do not notify".
    notify_webhook_url      TEXT,

    -- Checked against the resolved autopilot's assignee at save time; never
    -- read by the webhook receiver, which resolves by token alone.
    notify_agent_id         UUID,

    -- First poll after enabling looks back this far instead of scanning
    -- everything the JQL matches.
    initial_lookback_hours  INTEGER NOT NULL DEFAULT 24
        CHECK (initial_lookback_hours BETWEEN 1 AND 720),
    poll_interval_minutes   INTEGER NOT NULL DEFAULT 3
        CHECK (poll_interval_minutes BETWEEN 1 AND 1440),

    -- A fresh connection starts paused: saving it must not file one Multica
    -- issue per matching Jira ticket without the user asking for it.
    status                  TEXT NOT NULL DEFAULT 'paused'
        CHECK (status IN ('active', 'paused', 'error')),
    last_error              TEXT,
    last_polled_at          TIMESTAMPTZ,

    created_by_id           UUID,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- One connection per Jira site per workspace.
    UNIQUE (workspace_id, base_url)
);

-- Editable status map for one connection: a Jira status name to a Multica
-- status key. No row means "this Jira status does not touch Multica".
--
-- The name is matched exactly. The Done default is seeded from the API's
-- statusCategory, not from matching names, so a renamed workflow keeps
-- closing issues.
CREATE TABLE IF NOT EXISTS jira_status_mapping (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    connection_id       UUID NOT NULL,
    jira_status_name    TEXT NOT NULL CHECK (char_length(jira_status_name) BETWEEN 1 AND 255),
    multica_status_key  TEXT NOT NULL CHECK (char_length(multica_status_key) BETWEEN 1 AND 64),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (connection_id, jira_status_name)
);

-- The bridge between one Jira key and one Multica issue.
--
-- UNIQUE (connection_id, jira_key) is what makes "never file a second issue
-- for the same Jira key" true: the first sync to see a key inserts the link,
-- and every later sync updates the issue it points at.
--
-- issue_id is nullable on purpose. Deleting the Multica issue must not let the
-- next poll re-create it, so the delete path clears issue_id and stamps
-- ignored_at, leaving the row as a tombstone that keeps occupying its key.
CREATE TABLE IF NOT EXISTS jira_issue_link (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id         UUID NOT NULL,
    connection_id        UUID NOT NULL,
    issue_id             UUID,
    jira_key             TEXT NOT NULL CHECK (char_length(jira_key) BETWEEN 1 AND 64),

    -- fields.updated of the Jira issue at the last successful sync. Compared
    -- per key so a slow tick or a clock drift cannot drop an update, and so
    -- the time window only has to be a superset.
    jira_updated         TEXT NOT NULL,
    jira_status_name     TEXT,
    jira_status_category TEXT CHECK (jira_status_category IN ('new', 'indeterminate', 'done')),
    ignored_at           TIMESTAMPTZ,
    last_synced_at       TIMESTAMPTZ,

    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (connection_id, jira_key)
);

-- Issue origin for issues filed by the sync. The CHECK on issue.origin_type
-- lists its allowed values, so it is rebuilt with the new value (NOT VALID,
-- then validated in a follow-up migration) — the same pattern migrations
-- 259/260, 366/367, and 667/668 use for the other origins.
ALTER TABLE issue DROP CONSTRAINT IF EXISTS issue_origin_type_check;
ALTER TABLE issue ADD CONSTRAINT issue_origin_type_check
    CHECK (origin_type IN (
        'autopilot',
        'quick_create',
        'lark_chat',
        'slack_chat',
        'agent_create',
        'dingtalk_chat',
        'wecom_chat',
        'telegram_chat',
        'weixin_chat',
        'jira'
    )) NOT VALID;
