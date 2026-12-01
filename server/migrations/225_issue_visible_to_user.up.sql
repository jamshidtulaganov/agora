-- The non-owner visibility rule as one SQL function, so queries that need it
-- (the IssueBelongsToUser gate, inbox listing) share a single definition
-- instead of hand-copied predicates.
--
-- An issue is visible to a user when the user — on the issue or any ancestor
-- (subtasks inherit) — created it, is its member assignee or an additional
-- assignee, owns its agent assignee, or belongs to / leads (directly or via an
-- owned agent) its squad assignee. Workspace OWNERS see everything; that
-- check stays with the caller (issueVisibilityRestriction), which passes no
-- user at all for owners.
--
-- The ancestor walk is capped at 16 levels: a recursive CTE over cyclic rows
-- would not terminate, and a visibility gate is the wrong place to find out.
CREATE FUNCTION issue_visible_to_user(p_issue_id UUID, p_workspace_id UUID, p_user_id UUID)
RETURNS boolean
LANGUAGE sql STABLE AS $$
WITH RECURSIVE chain AS (
  SELECT i.id, i.parent_issue_id, i.creator_type, i.creator_id,
         i.assignee_type, i.assignee_id, 0 AS depth
    FROM issue i
   WHERE i.id = p_issue_id AND i.workspace_id = p_workspace_id
  UNION ALL
  SELECT p.id, p.parent_issue_id, p.creator_type, p.creator_id,
         p.assignee_type, p.assignee_id, c.depth + 1
    FROM issue p
    JOIN chain c ON p.id = c.parent_issue_id
   WHERE p.workspace_id = p_workspace_id AND c.depth < 16
)
SELECT EXISTS (
  SELECT 1 FROM chain i
  WHERE (
      (i.creator_type = 'member' AND i.creator_id = p_user_id)
      OR (i.assignee_type = 'member' AND i.assignee_id = p_user_id)
      OR EXISTS (SELECT 1 FROM issue_assignee ia WHERE ia.issue_id = i.id AND ia.user_id = p_user_id)
      OR (i.assignee_type = 'agent' AND i.assignee_id IN (
            SELECT a.id FROM agent a WHERE a.workspace_id = p_workspace_id AND a.owner_id = p_user_id))
      OR (i.assignee_type = 'squad' AND i.assignee_id IN (
            SELECT sm.squad_id FROM squad_member sm JOIN squad s ON s.id = sm.squad_id
             WHERE s.workspace_id = p_workspace_id AND sm.member_type = 'member' AND sm.member_id = p_user_id
            UNION SELECT s.id FROM squad s JOIN agent a ON a.id = s.leader_id
             WHERE s.workspace_id = p_workspace_id AND a.owner_id = p_user_id
            UNION SELECT sm.squad_id FROM squad_member sm JOIN squad s ON s.id = sm.squad_id
              JOIN agent a ON a.id = sm.member_id
             WHERE s.workspace_id = p_workspace_id AND sm.member_type = 'agent' AND a.owner_id = p_user_id))
  )
)
$$;
