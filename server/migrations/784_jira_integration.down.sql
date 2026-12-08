DROP TABLE IF EXISTS jira_issue_link;
DROP TABLE IF EXISTS jira_status_mapping;
DROP TABLE IF EXISTS jira_connection;

-- Restore the validated pre-Jira constraint. This intentionally fails closed
-- while jira rows remain, because a rollback must not leave a trusted constraint
-- that existing rows violate.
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
        'weixin_chat'
    )) NOT VALID;
ALTER TABLE issue VALIDATE CONSTRAINT issue_origin_type_check;
