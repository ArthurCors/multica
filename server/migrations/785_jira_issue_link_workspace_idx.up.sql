-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction
-- or share a multi-command migration file.
--
-- Workspace-scoped sweep on delete (DeleteWorkspace) and the tombstone lookup.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_jira_issue_link_workspace
    ON jira_issue_link (workspace_id);
