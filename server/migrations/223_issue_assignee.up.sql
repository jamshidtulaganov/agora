-- Additional (co-)assignees on an issue. The primary assignee stays on
-- issue.assignee_type/assignee_id — it is what drives agent/squad dispatch,
-- board grouping and every legacy client. This table only adds extra human
-- members who share the task, so a person can be "on" an issue without
-- displacing the agent (or the other member) that owns it.
CREATE TABLE issue_assignee (
    issue_id     UUID NOT NULL REFERENCES issue(id) ON DELETE CASCADE,
    workspace_id UUID NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
    user_id      UUID NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, user_id)
);

-- "Issues assigned to me" and the non-owner visibility gate look issues up by
-- the member, scoped to a workspace.
CREATE INDEX idx_issue_assignee_user ON issue_assignee(workspace_id, user_id);
