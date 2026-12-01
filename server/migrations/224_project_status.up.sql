-- Per-project custom statuses. Each one sits on top of a built-in status
-- (base_status), and the issue's `status` column always holds that base. So
-- every behavior that keys off status — agent dispatch, the QA/review
-- pipeline, knowledge capture, automations, Bitrix sync — keeps working
-- unchanged. A custom status only refines how the issue is labeled and which
-- board column it sits in.
CREATE TABLE project_status (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
    project_id   UUID NOT NULL REFERENCES project(id) ON DELETE CASCADE,
    name         TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 40),
    base_status  TEXT NOT NULL
        CHECK (base_status IN ('backlog', 'todo', 'in_progress', 'in_review', 'done', 'blocked', 'cancelled')),
    position     DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX uq_project_status_name ON project_status(project_id, lower(btrim(name)));
CREATE INDEX idx_project_status_project ON project_status(project_id, position);

-- Deleting a custom status drops issues back to its base status, which their
-- `status` column already holds.
ALTER TABLE issue ADD COLUMN custom_status_id UUID REFERENCES project_status(id) ON DELETE SET NULL;
CREATE INDEX idx_issue_custom_status ON issue(custom_status_id) WHERE custom_status_id IS NOT NULL;

-- Keep custom_status_id consistent no matter which code path writes the issue
-- (dozens of them set status directly: agents, QA gates, Bitrix, automations).
-- A custom status is dropped when the issue's status no longer equals its
-- base, or when the issue leaves the status's project. Setting a custom status
-- together with its base status in the same UPDATE keeps it.
CREATE FUNCTION issue_custom_status_guard() RETURNS trigger AS $$
DECLARE
    cs_base    TEXT;
    cs_project UUID;
BEGIN
    IF NEW.custom_status_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT base_status, project_id INTO cs_base, cs_project
      FROM project_status WHERE id = NEW.custom_status_id;
    IF cs_base IS NULL
       OR cs_base <> NEW.status
       OR NEW.project_id IS DISTINCT FROM cs_project THEN
        NEW.custom_status_id := NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_issue_custom_status_guard
    BEFORE INSERT OR UPDATE OF status, project_id, custom_status_id ON issue
    FOR EACH ROW EXECUTE FUNCTION issue_custom_status_guard();
