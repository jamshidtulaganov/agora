-- name: ListIssueAssigneesForIssues :many
-- Additional member assignees for a page of issues, bulk-loaded so list and
-- detail responses can attach them without an N+1.
SELECT issue_id, user_id
FROM issue_assignee
WHERE issue_id = ANY(sqlc.arg('issue_ids')::uuid[])
ORDER BY created_at ASC, user_id ASC;

-- name: AddIssueAssignee :exec
INSERT INTO issue_assignee (issue_id, workspace_id, user_id)
VALUES ($1, $2, $3)
ON CONFLICT (issue_id, user_id) DO NOTHING;

-- name: RemoveIssueAssignee :exec
DELETE FROM issue_assignee
WHERE issue_id = $1 AND user_id = $2;
