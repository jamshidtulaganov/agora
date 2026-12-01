package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jamshidtulaganov/agora/server/internal/middleware"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
)

func insertInboxItem(t *testing.T, recipient, issueID, title string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO inbox_item (workspace_id, recipient_type, recipient_id, type, severity, issue_id, title)
		VALUES ($1, 'member', $2, 'comment_mention', 'info', $3, $4)`,
		testWorkspaceID, recipient, issueID, title); err != nil {
		t.Fatalf("insert inbox item: %v", err)
	}
}

// Inbox items about an issue the member can no longer see (e.g. they were
// taken off it) are hidden from the list and the unread count; items about
// issues they still see stay.
func TestInbox_HidesItemsForIssuesTheMemberCannotSee(t *testing.T) {
	member := createCoAssigneeTestMember(t, "Inbox Member", "inbox-visibility-member@agora.test")
	hidden := insertOwnerIssue(t, "Hidden plan")
	visible := insertOwnerIssue(t, "Shared plan")
	shareIssueWithMember(t, visible, member)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM inbox_item WHERE recipient_id = $1`, member)
	})
	insertInboxItem(t, member, hidden, "Hidden plan")
	insertInboxItem(t, member, visible, "Shared plan")

	asMember := func(path string) *http.Request {
		req := newRequestAs(member, "GET", path+"?workspace_id="+testWorkspaceID, nil)
		row, err := testHandler.Queries.GetMemberByUserAndWorkspace(context.Background(), db.GetMemberByUserAndWorkspaceParams{
			UserID: parseUUID(member), WorkspaceID: parseUUID(testWorkspaceID),
		})
		if err != nil {
			t.Fatalf("member row: %v", err)
		}
		return req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, row))
	}

	w := httptest.NewRecorder()
	testHandler.ListInbox(w, asMember("/api/inbox"))
	if w.Code != http.StatusOK {
		t.Fatalf("list inbox: %d %s", w.Code, w.Body.String())
	}
	var items []InboxItemResponse
	json.NewDecoder(w.Body).Decode(&items)
	if len(items) != 1 || items[0].Title != "Shared plan" {
		t.Fatalf("inbox = %+v, want only the shared issue's item", items)
	}

	w = httptest.NewRecorder()
	testHandler.CountUnreadInbox(w, asMember("/api/inbox/unread-count"))
	var count struct {
		Count int64 `json:"count"`
	}
	json.NewDecoder(w.Body).Decode(&count)
	if count.Count != 1 {
		t.Fatalf("unread count = %d, want 1", count.Count)
	}
}
