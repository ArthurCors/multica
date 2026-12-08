-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction
-- or share a multi-command migration file.
DROP INDEX CONCURRENTLY IF EXISTS idx_jira_issue_link_workspace;
