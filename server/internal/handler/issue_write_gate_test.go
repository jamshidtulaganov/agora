package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// insertOwnerIssue creates an issue created by (and visible only to) the
// workspace owner fixture user.
func insertOwnerIssue(t *testing.T, title string) string {
	t.Helper()
	var issueID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO issue (workspace_id, title, status, priority, creator_type, creator_id, position, number)
		VALUES ($1, $2, 'todo', 'none', 'member', $3, 0,
		        (SELECT COALESCE(MAX(number), 0) + 1 FROM issue WHERE workspace_id = $1))
		RETURNING id`, testWorkspaceID, title, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })
	return issueID
}

func issueExists(t *testing.T, issueID string) bool {
	t.Helper()
	var n int
	testPool.QueryRow(context.Background(), `SELECT count(*) FROM issue WHERE id = $1`, issueID).Scan(&n)
	return n == 1
}

// Archive, delete and batch delete apply the same visibility gate as reads:
// a restricted member cannot act on (or read back) an issue they cannot see.
func TestIssueWriteGate_ArchiveAndDeleteRefuseHiddenIssues(t *testing.T) {
	member := createCoAssigneeTestMember(t, "Gate Member", "write-gate-member@agora.test")
	issueID := insertOwnerIssue(t, "Hidden roadmap item")

	w := httptest.NewRecorder()
	testHandler.ArchiveIssue(w, withURLParam(newRequestAs(member, "POST", "/api/issues/"+issueID+"/archive", nil), "id", issueID))
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Hidden roadmap item") {
		t.Fatalf("archive hidden issue: expected 404 without content, got %d: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	testHandler.DeleteIssue(w, withURLParam(newRequestAs(member, "DELETE", "/api/issues/"+issueID, nil), "id", issueID))
	if w.Code != http.StatusNotFound || !issueExists(t, issueID) {
		t.Fatalf("delete hidden issue: expected 404 and issue kept, got %d (exists=%v)", w.Code, issueExists(t, issueID))
	}

	w = httptest.NewRecorder()
	testHandler.BatchDeleteIssues(w, newRequestAs(member, "POST", "/api/issues/batch-delete?workspace_id="+testWorkspaceID,
		map[string]any{"issue_ids": []string{issueID}}))
	if !issueExists(t, issueID) {
		t.Fatalf("batch delete removed a hidden issue (status %d: %s)", w.Code, w.Body.String())
	}

	// Once the member is on the issue, the same calls go through.
	shareIssueWithMember(t, issueID, member)
	w = httptest.NewRecorder()
	testHandler.ArchiveIssue(w, withURLParam(newRequestAs(member, "POST", "/api/issues/"+issueID+"/archive", nil), "id", issueID))
	if w.Code != http.StatusOK {
		t.Fatalf("archive visible issue: expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

// Batch reassignment publishes who the issue was taken from, so subscription
// cleanup and the realtime fanout can find the former assignee.
func TestBatchUpdate_EventCarriesPreviousAssignee(t *testing.T) {
	alice := createCoAssigneeTestMember(t, "Batch Alice", "batch-prev-alice@agora.test")
	bob := createCoAssigneeTestMember(t, "Batch Bob", "batch-prev-bob@agora.test")
	issueID := insertOwnerIssue(t, "batch reassign")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET assignee_type = 'member', assignee_id = $2 WHERE id = $1`, issueID, alice); err != nil {
		t.Fatalf("seed assignee: %v", err)
	}
	updated := recordBusEvents(t, protocol.EventIssueUpdated)

	w := httptest.NewRecorder()
	testHandler.BatchUpdateIssues(w, newRequest("POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
		"issue_ids": []string{issueID},
		"updates":   map[string]any{"assignee_type": "member", "assignee_id": bob},
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("batch update: %d %s", w.Code, w.Body.String())
	}
	found := false
	for _, e := range updated() {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			continue
		}
		resp, ok := payload["issue"].(IssueResponse)
		if !ok || resp.ID != issueID {
			continue
		}
		found = true
		prevType, _ := payload["prev_assignee_type"].(*string)
		prevID, _ := payload["prev_assignee_id"].(*string)
		if prevType == nil || *prevType != "member" || prevID == nil || *prevID != alice {
			t.Fatalf("batch event prev assignee = %v/%v, want member/%s", prevType, prevID, alice)
		}
	}
	if !found {
		t.Fatal("no issue:updated event for the batch-updated issue")
	}
}

// A write whose pre-lock read is stale must not put back values another
// update changed in between: fields the request did not set come from the
// row as locked.
func TestUpdateIssueTx_UnsetFieldsComeFromLockedRow(t *testing.T) {
	alice := createCoAssigneeTestMember(t, "Lock Alice", "lock-row-alice@agora.test")
	bob := createCoAssigneeTestMember(t, "Lock Bob", "lock-row-bob@agora.test")
	issueID := insertOwnerIssue(t, "lock test")
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_type = 'member', assignee_id = $2 WHERE id = $1`, issueID, alice); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stale, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	// A concurrent update reassigns to bob after our read.
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_id = $2 WHERE id = $1`, issueID, bob); err != nil {
		t.Fatalf("concurrent update: %v", err)
	}

	params := db.UpdateIssueParams{
		ID:           stale.ID,
		AssigneeType: stale.AssigneeType,
		AssigneeID:   stale.AssigneeID, // stale: alice
		Priority:     pgtype.Text{String: "high", Valid: true},
	}
	res, _, err := testHandler.updateIssueTx(ctx, stale, params, pgtype.UUID{}, issueWriteFields{}, nil)
	if err != nil {
		t.Fatalf("updateIssueTx: %v", err)
	}
	if uuidToString(res.Issue.AssigneeID) != bob {
		t.Fatalf("stale assignee written back: got %s, want %s", uuidToString(res.Issue.AssigneeID), bob)
	}
	if res.Issue.Priority != "high" {
		t.Fatalf("requested field not applied: priority %s", res.Issue.Priority)
	}
	if uuidToString(res.Prev.AssigneeID) != bob {
		t.Fatalf("Prev should be the locked row (bob), got %s", uuidToString(res.Prev.AssigneeID))
	}
}
