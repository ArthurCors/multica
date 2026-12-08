-- Re-adding the CHECK NOT VALID is the rollback of a validation: 784 will drop
-- and rebuild the constraint if it is rolled back further.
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
