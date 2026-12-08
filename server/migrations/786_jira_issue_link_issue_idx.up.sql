-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction
-- or share a multi-command migration file.
--
-- One Multica issue belongs to at most one Jira key. Partial, because tombstones
-- (a deleted issue's link) all carry issue_id IS NULL and must not collide.
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_jira_issue_link_issue
    ON jira_issue_link (issue_id)
    WHERE issue_id IS NOT NULL;
