-- name: ListProjectStatuses :many
SELECT * FROM project_status
WHERE project_id = $1
ORDER BY position ASC, created_at ASC;

-- name: GetProjectStatusInWorkspace :one
SELECT * FROM project_status
WHERE id = $1 AND workspace_id = $2;

-- name: CreateProjectStatus :one
INSERT INTO project_status (workspace_id, project_id, name, base_status, position)
VALUES ($1, $2, $3, $4,
        COALESCE((SELECT MAX(position) FROM project_status WHERE project_id = $2), 0) + 1)
RETURNING *;

-- name: UpdateProjectStatus :one
UPDATE project_status SET
    name = COALESCE(sqlc.narg('name'), name),
    position = COALESCE(sqlc.narg('position'), position),
    updated_at = now()
WHERE id = sqlc.arg('id') AND workspace_id = sqlc.arg('workspace_id')
RETURNING *;

-- name: DeleteProjectStatus :exec
DELETE FROM project_status
WHERE id = $1 AND workspace_id = $2;

-- name: SetIssueCustomStatus :one
-- Used inside the create transaction. The issue's status must already equal
-- the custom status's base; the guard trigger nulls it otherwise.
UPDATE issue SET custom_status_id = $2
WHERE id = $1
RETURNING *;
