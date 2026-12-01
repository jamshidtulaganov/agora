DROP TRIGGER IF EXISTS trg_issue_custom_status_guard ON issue;
DROP FUNCTION IF EXISTS issue_custom_status_guard();
ALTER TABLE issue DROP COLUMN IF EXISTS custom_status_id;
DROP TABLE IF EXISTS project_status;
