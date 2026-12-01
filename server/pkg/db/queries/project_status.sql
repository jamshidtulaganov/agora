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

-- name: SetProjectOptionalStatusVisible :one
-- Shows or hides one optional built-in (blocked / cancelled) in
-- settings.visible_optional_statuses as a single atomic UPDATE: the new list
-- is computed from the row being updated, so two admins toggling different
-- statuses at once both land (no read-modify-write in the handler).
UPDATE project SET
    settings = jsonb_set(
        COALESCE(settings, '{}'::jsonb),
        '{visible_optional_statuses}',
        (
            SELECT COALESCE(jsonb_agg(s ORDER BY s), '[]'::jsonb)
            FROM (
                SELECT DISTINCT s FROM (
                    SELECT jsonb_array_elements_text(
                        CASE WHEN jsonb_typeof(settings->'visible_optional_statuses') = 'array'
                             THEN settings->'visible_optional_statuses'
                             ELSE '[]'::jsonb END
                    ) AS s
                    UNION ALL
                    SELECT sqlc.arg('status')::text WHERE sqlc.arg('visible')::bool
                ) all_s
                WHERE s <> sqlc.arg('status')::text OR sqlc.arg('visible')::bool
            ) kept
        ),
        true
    ),
    updated_at = now()
WHERE id = sqlc.arg('id') AND workspace_id = sqlc.arg('workspace_id')
RETURNING *;
