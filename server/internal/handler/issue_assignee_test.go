package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
)

func createCoAssigneeTestMember(t *testing.T, name, email string) string {
	t.Helper()
	ctx := context.Background()
	var userID string
	if err := testPool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ($1, $2) RETURNING id`, name, email).Scan(&userID); err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, userID)
	})
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, userID); err != nil {
		t.Fatalf("add member %s: %v", email, err)
	}
	return userID
}

func coAssignees(t *testing.T, resp IssueResponse) []string {
	t.Helper()
	if resp.AdditionalAssigneeIDs == nil {
		t.Fatalf("additional_assignee_ids missing from response")
	}
	out := append([]string{}, (*resp.AdditionalAssigneeIDs)...)
	sort.Strings(out)
	return out
}

func sortedIDs(ids ...string) []string {
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

func equalIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func updateIssueForTest(t *testing.T, issueID string, body map[string]any) (*httptest.ResponseRecorder, IssueResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	req := withURLParam(newRequest("PUT", "/api/issues/"+issueID, body), "id", issueID)
	testHandler.UpdateIssue(w, req)
	var resp IssueResponse
	if w.Code == http.StatusOK {
		json.NewDecoder(w.Body).Decode(&resp)
	}
	return w, resp
}

func TestIssueAdditionalAssignees(t *testing.T) {
	alice := createCoAssigneeTestMember(t, "Co Alice", "co-assignee-alice@agora.test")
	bob := createCoAssigneeTestMember(t, "Co Bob", "co-assignee-bob@agora.test")

	// Create: primary = test user; the primary and duplicates are dropped from
	// the additional list.
	w := httptest.NewRecorder()
	testHandler.CreateIssue(w, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title":                   "Co-assignee issue",
		"status":                  "todo",
		"assignee_type":           "member",
		"assignee_id":             testUserID,
		"additional_assignee_ids": []string{alice, testUserID, alice},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("CreateIssue: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var created IssueResponse
	json.NewDecoder(w.Body).Decode(&created)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID)
	})
	if got := coAssignees(t, created); !equalIDs(got, []string{alice}) {
		t.Fatalf("create: expected [alice], got %v", got)
	}

	// Detail carries the list.
	w = httptest.NewRecorder()
	testHandler.GetIssue(w, withURLParam(newRequest("GET", "/api/issues/"+created.ID, nil), "id", created.ID))
	var fetched IssueResponse
	json.NewDecoder(w.Body).Decode(&fetched)
	if got := coAssignees(t, fetched); !equalIDs(got, []string{alice}) {
		t.Fatalf("detail: expected [alice], got %v", got)
	}

	// "Assigned to alice" includes the issue even though she isn't primary.
	w = httptest.NewRecorder()
	testHandler.ListIssues(w, newRequest("GET", "/api/issues?workspace_id="+testWorkspaceID+"&assignee_id="+alice, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("ListIssues: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var list struct {
		Issues []IssueResponse `json:"issues"`
	}
	json.NewDecoder(w.Body).Decode(&list)
	found := false
	for _, is := range list.Issues {
		if is.ID == created.ID {
			found = true
			if got := coAssignees(t, is); !equalIDs(got, []string{alice}) {
				t.Fatalf("list: expected [alice], got %v", got)
			}
		}
	}
	if !found {
		t.Fatalf("ListIssues assignee_id=alice: co-assigned issue missing")
	}

	// Non-owner visibility gate admits a co-assignee.
	owned, err := testHandler.Queries.IssueBelongsToUser(context.Background(), db.IssueBelongsToUserParams{
		IssueID:     parseUUID(created.ID),
		WorkspaceID: parseUUID(testWorkspaceID),
		UserID:      parseUUID(alice),
	})
	if err != nil || !owned {
		t.Fatalf("IssueBelongsToUser(alice): expected true, got %v (err %v)", owned, err)
	}

	// Replace the set.
	w, updated := updateIssueForTest(t, created.ID, map[string]any{"additional_assignee_ids": []string{alice, bob}})
	if w.Code != http.StatusOK {
		t.Fatalf("update set: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := coAssignees(t, updated); !equalIDs(got, sortedIDs(alice, bob)) {
		t.Fatalf("update set: expected [alice bob], got %v", got)
	}

	// Unrelated update leaves the set alone and still reports it.
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"priority": "high"})
	if w.Code != http.StatusOK {
		t.Fatalf("priority update: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := coAssignees(t, updated); !equalIDs(got, sortedIDs(alice, bob)) {
		t.Fatalf("priority update: expected [alice bob], got %v", got)
	}

	// Promoting bob to primary drops him from the additional set.
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"assignee_type": "member", "assignee_id": bob})
	if w.Code != http.StatusOK {
		t.Fatalf("promote: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := coAssignees(t, updated); !equalIDs(got, []string{alice}) {
		t.Fatalf("promote: expected [alice], got %v", got)
	}

	// A non-member is rejected and nothing changes.
	w, _ = updateIssueForTest(t, created.ID, map[string]any{"additional_assignee_ids": []string{"00000000-0000-0000-0000-000000000001"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-member: expected 400, got %d: %s", w.Code, w.Body.String())
	}
	w, _ = updateIssueForTest(t, created.ID, map[string]any{"additional_assignee_ids": []string{"not-a-uuid"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad uuid: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// A restricted (non-owner) member cannot add themselves to an issue they
	// cannot see: carol is neither creator nor assignee.
	carol := createCoAssigneeTestMember(t, "Co Carol", "co-assignee-carol@agora.test")
	w = httptest.NewRecorder()
	req := withURLParam(newRequest("PUT", "/api/issues/"+created.ID, map[string]any{
		"additional_assignee_ids": []string{alice, carol},
	}), "id", created.ID)
	req.Header.Set("X-User-ID", carol)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("restricted self-add: expected 404, got %d: %s", w.Code, w.Body.String())
	}

	// Any other update from carol is refused too, and the response does not
	// echo the hidden issue back.
	w = httptest.NewRecorder()
	req = withURLParam(newRequest("PUT", "/api/issues/"+created.ID, map[string]any{"priority": "low"}), "id", created.ID)
	req.Header.Set("X-User-ID", carol)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("restricted field update: expected 404, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "Co-assignee issue") {
		t.Fatalf("restricted field update leaked the issue: %s", w.Body.String())
	}

	// Batch update skips issues carol cannot see — she cannot make herself
	// the primary assignee that way either.
	w = httptest.NewRecorder()
	req = newRequest("POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
		"issue_ids": []string{created.ID},
		"updates":   map[string]any{"assignee_type": "member", "assignee_id": carol},
	})
	req.Header.Set("X-User-ID", carol)
	testHandler.BatchUpdateIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("restricted batch: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var batch struct {
		Updated int `json:"updated"`
	}
	json.NewDecoder(w.Body).Decode(&batch)
	if batch.Updated != 0 {
		t.Fatalf("restricted batch: expected 0 updated, got %d", batch.Updated)
	}
	stored, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(created.ID))
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if uuidToString(stored.AssigneeID) != bob {
		t.Fatalf("restricted batch changed the primary assignee to %s", uuidToString(stored.AssigneeID))
	}

	// A restricted member who is already on the issue (alice) may change it.
	w = httptest.NewRecorder()
	req = withURLParam(newRequest("PUT", "/api/issues/"+created.ID, map[string]any{
		"additional_assignee_ids": []string{alice, carol},
	}), "id", created.ID)
	req.Header.Set("X-User-ID", alice)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("co-assignee edit: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Empty list clears.
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"additional_assignee_ids": []string{}})
	if w.Code != http.StatusOK {
		t.Fatalf("clear: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := coAssignees(t, updated); len(got) != 0 {
		t.Fatalf("clear: expected [], got %v", got)
	}
}

// A member who moves from co-assignee to primary through a path that does not
// touch issue_assignee (batch update, automations) is still on the issue: the
// next reconcile drops the duplicate row without reporting them as removed,
// so they get no "unassigned" notice and keep their subscription.
func TestReconcileAdditionalAssignees_PromotedMemberNotRemoved(t *testing.T) {
	alice := createCoAssigneeTestMember(t, "Rec Alice", "reconcile-alice@agora.test")
	bob := createCoAssigneeTestMember(t, "Rec Bob", "reconcile-bob@agora.test")
	ctx := context.Background()

	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_type, creator_id, assignee_type, assignee_id, position, number)
		VALUES ($1, 'reconcile test', 'todo', 'none', 'member', $2, 'member', $3, 0,
		        (SELECT COALESCE(MAX(number), 0) + 1 FROM issue WHERE workspace_id = $1))
		RETURNING id`, testWorkspaceID, testUserID, bob).Scan(&issueID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })
	for _, uid := range []string{alice, bob} {
		if _, err := testPool.Exec(ctx, `INSERT INTO issue_assignee (issue_id, workspace_id, user_id) VALUES ($1, $2, $3)`,
			issueID, testWorkspaceID, uid); err != nil {
			t.Fatalf("seed issue_assignee: %v", err)
		}
	}
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}

	final, added, removed, err := reconcileAdditionalAssignees(ctx, testHandler.Queries, issue, false, nil)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !equalIDs(final, []string{alice}) {
		t.Fatalf("final: expected [alice], got %v", final)
	}
	if len(added) != 0 || len(removed) != 0 {
		t.Fatalf("expected no added/removed, got added=%v removed=%v", added, removed)
	}
}

// shareIssueWithMember makes a plain (restricted) member able to see an issue
// by adding them as an additional assignee — without changing its creator or
// primary assignee. Tests that exercise a guard behind the visibility gate use
// it so the request reaches that guard instead of the gate's 404.
func shareIssueWithMember(t *testing.T, issueID, userID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`INSERT INTO issue_assignee (issue_id, workspace_id, user_id)
		 SELECT id, workspace_id, $2 FROM issue WHERE id = $1`, issueID, userID); err != nil {
		t.Fatalf("share issue with member: %v", err)
	}
}
