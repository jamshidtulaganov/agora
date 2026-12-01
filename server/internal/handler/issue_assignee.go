package handler

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
)

// Additional assignees: extra workspace members who share an issue with its
// primary assignee (issue.assignee_type/assignee_id). The primary stays the
// single owner that drives agent/squad dispatch and board grouping; these rows
// only widen "who is on this task" for people — filters, the non-owner
// visibility gate, notifications and the UI.

// maxAdditionalAssignees caps one issue's co-assignee set. A task shared by
// more people than this is a team, not an assignment.
const maxAdditionalAssignees = 20

// additionalAssigneesByIssue bulk-loads co-assignee user ids keyed by issue id
// string. Mirrors labelsByIssue: on error it returns an empty map so the list
// still renders (the field is then simply absent for those rows).
func (h *Handler) additionalAssigneesByIssue(ctx context.Context, issueIDs []pgtype.UUID) map[string][]string {
	out := map[string][]string{}
	if len(issueIDs) == 0 {
		return out
	}
	rows, err := h.Queries.ListIssueAssigneesForIssues(ctx, issueIDs)
	if err != nil {
		slog.Warn("ListIssueAssigneesForIssues failed", "error", err)
		return out
	}
	for _, r := range rows {
		key := uuidToString(r.IssueID)
		out[key] = append(out[key], uuidToString(r.UserID))
	}
	return out
}

// attachAdditionalAssignees sets resp.AdditionalAssigneeIDs from a preloaded
// map, always non-nil so the client treats it as the authoritative list.
// The primary member is filtered out: writers other than UpdateIssue (batch
// update, automations, Lark) can make a co-assignee the primary without
// touching issue_assignee, and a person must never be listed twice.
func attachAdditionalAssignees(resp *IssueResponse, byIssue map[string][]string) {
	ids := make([]string, 0, len(byIssue[resp.ID]))
	for _, id := range byIssue[resp.ID] {
		if resp.AssigneeType != nil && *resp.AssigneeType == "member" &&
			resp.AssigneeID != nil && *resp.AssigneeID == id {
			continue
		}
		ids = append(ids, id)
	}
	resp.AdditionalAssigneeIDs = &ids
}

// parseAdditionalAssignees validates a requested co-assignee list: every id
// must be a UUID of a member of the workspace. Duplicates and the primary
// member assignee (already on the issue) are dropped. Writes a 400 and
// returns ok=false on invalid input.
func (h *Handler) parseAdditionalAssignees(
	w http.ResponseWriter,
	ctx context.Context,
	wsUUID pgtype.UUID,
	raw []string,
	primaryType pgtype.Text,
	primaryID pgtype.UUID,
) ([]pgtype.UUID, bool) {
	if len(raw) > maxAdditionalAssignees {
		writeError(w, http.StatusBadRequest, "too many additional_assignee_ids")
		return nil, false
	}
	seen := map[[16]byte]bool{}
	if primaryType.Valid && primaryType.String == "member" && primaryID.Valid {
		seen[primaryID.Bytes] = true
	}
	out := make([]pgtype.UUID, 0, len(raw))
	for _, s := range raw {
		id, ok := parseUUIDOrBadRequest(w, s, "additional_assignee_ids")
		if !ok {
			return nil, false
		}
		if seen[id.Bytes] {
			continue
		}
		seen[id.Bytes] = true
		if _, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
			UserID:      id,
			WorkspaceID: wsUUID,
		}); err != nil {
			writeError(w, http.StatusBadRequest, "additional_assignee_ids contains a user who is not a member of this workspace")
			return nil, false
		}
		out = append(out, id)
	}
	return out, true
}

// syncAdditionalAssignees makes the issue's co-assignee set equal `desired`
// and returns the user ids that were added and removed (in that order), plus
// the resulting list in stable order.
func (h *Handler) syncAdditionalAssignees(
	ctx context.Context,
	issue db.Issue,
	desired []pgtype.UUID,
) (added, removed, final []string, err error) {
	rows, err := h.Queries.ListIssueAssigneesForIssues(ctx, []pgtype.UUID{issue.ID})
	if err != nil {
		return nil, nil, nil, err
	}
	current := map[[16]byte]bool{}
	for _, r := range rows {
		current[r.UserID.Bytes] = true
	}
	want := map[[16]byte]bool{}
	for _, id := range desired {
		want[id.Bytes] = true
	}
	for _, r := range rows {
		if want[r.UserID.Bytes] {
			final = append(final, uuidToString(r.UserID))
			continue
		}
		if err := h.Queries.RemoveIssueAssignee(ctx, db.RemoveIssueAssigneeParams{
			IssueID: issue.ID,
			UserID:  r.UserID,
		}); err != nil {
			return nil, nil, nil, err
		}
		removed = append(removed, uuidToString(r.UserID))
	}
	for _, id := range desired {
		if current[id.Bytes] {
			continue
		}
		if err := h.Queries.AddIssueAssignee(ctx, db.AddIssueAssigneeParams{
			IssueID:     issue.ID,
			WorkspaceID: issue.WorkspaceID,
			UserID:      id,
		}); err != nil {
			return nil, nil, nil, err
		}
		added = append(added, uuidToString(id))
		final = append(final, uuidToString(id))
	}
	if final == nil {
		final = []string{}
	}
	return added, removed, final, nil
}

// applyAdditionalAssigneesOnUpdate reconciles the co-assignee set after an
// issue row update and stamps the authoritative list onto resp.
//
//   - touched: the request carried additional_assignee_ids → replace the set
//     with desired (already validated against the resulting primary).
//   - not touched: keep the set, except a member who just became the primary
//     assignee is dropped from it (never both primary and additional).
//
// Returns the added/removed user ids for the issue:updated event. Writes a 500
// and returns ok=false when persisting fails.
func (h *Handler) applyAdditionalAssigneesOnUpdate(
	w http.ResponseWriter,
	r *http.Request,
	issue db.Issue,
	resp *IssueResponse,
	touched bool,
	desired []pgtype.UUID,
) (added, removed []string, ok bool) {
	ctx := r.Context()
	if !touched {
		rows, err := h.Queries.ListIssueAssigneesForIssues(ctx, []pgtype.UUID{issue.ID})
		if err != nil {
			slog.Warn("ListIssueAssigneesForIssues failed", "error", err, "issue_id", uuidToString(issue.ID))
			return nil, nil, true // field stays absent; cache keeps its value
		}
		primaryMember := issue.AssigneeType.Valid && issue.AssigneeType.String == "member" && issue.AssigneeID.Valid
		desired = make([]pgtype.UUID, 0, len(rows))
		dropped := false
		for _, row := range rows {
			if primaryMember && row.UserID.Bytes == issue.AssigneeID.Bytes {
				dropped = true
				continue
			}
			desired = append(desired, row.UserID)
		}
		if !dropped {
			ids := make([]string, len(desired))
			for i, id := range desired {
				ids[i] = uuidToString(id)
			}
			resp.AdditionalAssigneeIDs = &ids
			return nil, nil, true
		}
	}
	added, removed, final, err := h.syncAdditionalAssignees(ctx, issue, desired)
	if err != nil {
		slog.Warn("sync additional assignees failed", "error", err, "issue_id", uuidToString(issue.ID))
		writeError(w, http.StatusInternalServerError, "failed to update assignees")
		return nil, nil, false
	}
	resp.AdditionalAssigneeIDs = &final
	return added, removed, true
}
