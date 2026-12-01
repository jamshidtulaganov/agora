package main

import (
	"context"
	"testing"

	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

func addTestMember(t *testing.T, email string) string {
	t.Helper()
	userID := createTestUser(t, email)
	t.Cleanup(func() { cleanupTestUser(t, email) })
	if _, err := testPool.Exec(context.Background(),
		`INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`,
		testWorkspaceID, userID); err != nil {
		t.Fatalf("add member: %v", err)
	}
	return userID
}

// A co-assignee taken off an issue they can no longer see must stop getting
// its notifications; one who still owns the issue (here: its creator) keeps
// the subscription.
func TestSubscriberCoAssigneeRemoved_DropsHiddenSubscription(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	registerSubscriberListeners(bus, queries)

	removedID := addTestMember(t, "coassignee-removed@agora.dev")
	creatorID := addTestMember(t, "coassignee-creator@agora.dev")

	issueID := createTestIssue(t, testWorkspaceID, creatorID)
	t.Cleanup(func() { cleanupTestIssue(t, issueID) })

	issue := handler.IssueResponse{
		ID:          issueID,
		WorkspaceID: testWorkspaceID,
		Title:       "co-assignee test",
		Status:      "todo",
		Priority:    "medium",
		CreatorType: "member",
		CreatorID:   creatorID,
	}
	publish := func(added, removed []string) {
		bus.Publish(events.Event{
			Type:        protocol.EventIssueUpdated,
			WorkspaceID: testWorkspaceID,
			ActorType:   "member",
			ActorID:     testUserID,
			Payload: map[string]any{
				"issue":             issue,
				"assignees_added":   added,
				"assignees_removed": removed,
			},
		})
	}

	// Both join as co-assignees and get subscribed.
	for _, uid := range []string{removedID, creatorID} {
		if _, err := testPool.Exec(context.Background(),
			`INSERT INTO issue_assignee (issue_id, workspace_id, user_id) VALUES ($1, $2, $3)`,
			issueID, testWorkspaceID, uid); err != nil {
			t.Fatalf("seed issue_assignee: %v", err)
		}
	}
	publish([]string{removedID, creatorID}, nil)
	if !isSubscribed(t, queries, issueID, "member", removedID) || !isSubscribed(t, queries, issueID, "member", creatorID) {
		t.Fatal("expected added co-assignees to be subscribed")
	}

	// Both are removed (the handler deletes the rows before publishing).
	if _, err := testPool.Exec(context.Background(), `DELETE FROM issue_assignee WHERE issue_id = $1`, issueID); err != nil {
		t.Fatalf("clear issue_assignee: %v", err)
	}
	publish(nil, []string{removedID, creatorID})

	if isSubscribed(t, queries, issueID, "member", removedID) {
		t.Fatal("removed co-assignee who can no longer see the issue is still subscribed")
	}
	if !isSubscribed(t, queries, issueID, "member", creatorID) {
		t.Fatal("removed co-assignee who still owns the issue (creator) lost the subscription")
	}
}
