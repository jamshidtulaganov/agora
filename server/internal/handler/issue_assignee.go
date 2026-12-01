package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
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
// using q (the caller's transaction) and returns the user ids that were added
// and removed, plus the resulting list in stable order.
func syncAdditionalAssignees(
	ctx context.Context,
	q *db.Queries,
	issue db.Issue,
	desired []pgtype.UUID,
) (added, removed, final []string, err error) {
	rows, err := q.ListIssueAssigneesForIssues(ctx, []pgtype.UUID{issue.ID})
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
		if err := q.RemoveIssueAssignee(ctx, db.RemoveIssueAssigneeParams{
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
		if err := q.AddIssueAssignee(ctx, db.AddIssueAssigneeParams{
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

// reconcileAdditionalAssignees brings the co-assignee set in line with an
// issue row that was just updated through q (same transaction).
//
//   - touched: the request carried additional_assignee_ids → replace the set
//     with desired (already validated against the resulting primary).
//   - not touched: keep the set, except a member who just became the primary
//     assignee is dropped from it (never both primary and additional).
//
// Returns the authoritative list for the response plus the user ids that
// gained or lost access as co-assignees, for the issue:updated event. A member
// who moved from co-assignee to primary is still on the issue, so they are not
// reported as removed (no "unassigned" notice, no unsubscribe).
func reconcileAdditionalAssignees(
	ctx context.Context,
	q *db.Queries,
	issue db.Issue,
	touched bool,
	desired []pgtype.UUID,
) (final, added, removed []string, err error) {
	primaryMember := issue.AssigneeType.Valid && issue.AssigneeType.String == "member" && issue.AssigneeID.Valid
	if touched && primaryMember {
		// The desired list was validated against the primary the request saw;
		// under the lock the primary may be someone else. Never store the
		// primary as an additional assignee too.
		kept := make([]pgtype.UUID, 0, len(desired))
		for _, id := range desired {
			if id.Bytes != issue.AssigneeID.Bytes {
				kept = append(kept, id)
			}
		}
		desired = kept
	}
	if !touched {
		rows, err := q.ListIssueAssigneesForIssues(ctx, []pgtype.UUID{issue.ID})
		if err != nil {
			return nil, nil, nil, err
		}
		desired = make([]pgtype.UUID, 0, len(rows))
		for _, row := range rows {
			if primaryMember && row.UserID.Bytes == issue.AssigneeID.Bytes {
				continue
			}
			desired = append(desired, row.UserID)
		}
		if len(desired) == len(rows) {
			final = make([]string, len(desired))
			for i, id := range desired {
				final[i] = uuidToString(id)
			}
			return final, nil, nil, nil
		}
	}
	added, removed, final, err = syncAdditionalAssignees(ctx, q, issue, desired)
	if err != nil {
		return nil, nil, nil, err
	}
	if primaryMember {
		primary := uuidToString(issue.AssigneeID)
		kept := removed[:0]
		for _, id := range removed {
			if id != primary {
				kept = append(kept, id)
			}
		}
		removed = kept
	}
	return final, added, removed, nil
}

// errIssueNotVisible marks an update refused by the visibility re-check
// taken under the row lock.
var errIssueNotVisible = errors.New("issue not visible to requester")

// issueWriteFields says which nullable issue columns the request set. The
// rest are taken from the row as it is under the lock, so a concurrent update
// that landed between the handler's first read and the lock is preserved
// instead of being overwritten with the stale pre-lock value.
type issueWriteFields struct {
	AssigneeType, AssigneeID, StartDate, DueDate, ParentIssueID, ProjectID bool
	// Additional: the request carried additional_assignee_ids (replace the
	// co-assignee set with the desired list).
	Additional bool
	// CustomStatus: the request set custom_status_id (value or null).
	CustomStatus bool
}

// issueTxResult is what updateIssueTx committed.
type issueTxResult struct {
	Prev    db.Issue // the row as locked, before this write
	Issue   db.Issue // the row after this write
	Final   []string // authoritative co-assignee list
	Added   []string // co-assignees added
	Removed []string // co-assignees who lost the issue
}

// updateIssueTx writes the issue row and reconciles its co-assignee set in one
// transaction, under a row lock, re-checking the requester's visibility once
// the lock is held. Fields the request did not set are refreshed from the
// locked row. On error it returns an HTTP status hint (404 when the issue
// vanished or is no longer visible, 500 otherwise).
func (h *Handler) updateIssueTx(
	ctx context.Context,
	prev db.Issue,
	params db.UpdateIssueParams,
	restrict pgtype.UUID,
	set issueWriteFields,
	desiredAdditional []pgtype.UUID,
) (res issueTxResult, status int, err error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return res, http.StatusInternalServerError, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	locked, err := qtx.LockIssueForUpdate(ctx, db.LockIssueForUpdateParams{ID: prev.ID, WorkspaceID: prev.WorkspaceID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return res, http.StatusNotFound, err
		}
		return res, http.StatusInternalServerError, err
	}
	if restrict.Valid {
		owned, err := qtx.IssueBelongsToUser(ctx, db.IssueBelongsToUserParams{
			IssueID:     prev.ID,
			WorkspaceID: prev.WorkspaceID,
			UserID:      restrict,
		})
		if err != nil {
			return res, http.StatusInternalServerError, err
		}
		if !owned {
			return res, http.StatusNotFound, errIssueNotVisible
		}
	}

	if !set.AssigneeType {
		params.AssigneeType = locked.AssigneeType
	}
	if !set.AssigneeID {
		params.AssigneeID = locked.AssigneeID
	}
	if !set.StartDate {
		params.StartDate = locked.StartDate
	}
	if !set.DueDate {
		params.DueDate = locked.DueDate
	}
	if !set.ParentIssueID {
		params.ParentIssueID = locked.ParentIssueID
	}
	if !set.ProjectID {
		params.ProjectID = locked.ProjectID
	}
	if !set.CustomStatus {
		// Kept from the locked row; the issue_custom_status_guard trigger
		// drops it if this write moves the status off its base or the issue
		// out of its project.
		params.CustomStatusID = locked.CustomStatusID
	}

	issue, err := qtx.UpdateIssue(ctx, params)
	if err != nil {
		return res, http.StatusInternalServerError, err
	}
	final, added, removed, err := reconcileAdditionalAssignees(ctx, qtx, issue, set.Additional, desiredAdditional)
	if err != nil {
		return res, http.StatusInternalServerError, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, http.StatusInternalServerError, err
	}
	return issueTxResult{Prev: locked, Issue: issue, Final: final, Added: added, Removed: removed}, 0, nil
}
