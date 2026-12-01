package main

import (
	"encoding/json"
	"testing"

	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	"github.com/jamshidtulaganov/agora/server/internal/realtime"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

const audienceTestIssue = "11111111-1111-4111-8111-111111111111"

func frameOf(t *testing.T, eventType string, payload any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": eventType, "payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRouteOf_ExtractsIssueID(t *testing.T) {
	cases := []struct {
		name      string
		eventType string
		payload   any
		want      string
		routed    bool
	}{
		{"issue response", protocol.EventIssueUpdated, map[string]any{"issue": handler.IssueResponse{ID: audienceTestIssue}}, audienceTestIssue, true},
		{"top-level issue_id", protocol.EventIssueLabelsChanged, map[string]any{"issue_id": audienceTestIssue}, audienceTestIssue, true},
		{"nested comment", protocol.EventCommentCreated, map[string]any{"comment": map[string]any{"id": "c", "issue_id": audienceTestIssue, "content": "secret"}}, audienceTestIssue, true},
		{"no issue", protocol.EventTaskMessage, map[string]any{"hello": "world"}, "", false},
		{"non-uuid issue id", protocol.EventCommentCreated, map[string]any{"issue_id": "MUL-1"}, "", false},
		{"issue:deleted stays workspace-wide", protocol.EventIssueDeleted, map[string]any{"issue_id": audienceTestIssue}, "", false},
		{"agent events stay workspace-wide", protocol.EventAgentStatus, map[string]any{"issue_id": audienceTestIssue}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := routeOf(tc.eventType, frameOf(t, tc.eventType, tc.payload))
			if ok != tc.routed || r.issueID != tc.want {
				t.Fatalf("routeOf = (%q, %v), want (%q, %v)", r.issueID, ok, tc.want, tc.routed)
			}
		})
	}
}

func TestRouteOf_LostAccessOnUpdate(t *testing.T) {
	member := "member"
	prev := "22222222-2222-4222-8222-222222222222"
	r, ok := routeOf(protocol.EventIssueUpdated, frameOf(t, protocol.EventIssueUpdated, map[string]any{
		"issue":              handler.IssueResponse{ID: audienceTestIssue},
		"assignees_removed":  []string{"33333333-3333-4333-8333-333333333333"},
		"prev_assignee_type": &member,
		"prev_assignee_id":   &prev,
	}))
	if !ok || len(r.lostAccess) != 2 {
		t.Fatalf("expected 2 lost-access candidates, got %+v (ok=%v)", r.lostAccess, ok)
	}
}

// memberScopeCalls returns the user ids that received a member-scoped frame,
// keyed by user id → event type.
func memberScopeCalls(fb *fakeBroadcaster) map[string][]string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := map[string][]string{}
	for _, c := range fb.scopeCalls {
		if c.scopeType != realtime.ScopeMember {
			continue
		}
		var msg struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(c.msg, &msg)
		uid := c.scopeID[len(testWorkspaceID)+1:]
		out[uid] = append(out[uid], msg.Type)
	}
	return out
}

// Issue-scoped events reach owners and members who can see the issue, never
// the rest of the workspace — the WebSocket half of the visibility gate.
func TestFanout_IssueEventsRespectVisibility(t *testing.T) {
	queries := db.New(testPool)
	insider := addTestMember(t, "audience-insider@agora.dev")
	outsider := addTestMember(t, "audience-outsider@agora.dev")

	issueID := createTestIssue(t, testWorkspaceID, insider) // insider created it
	t.Cleanup(func() { cleanupTestIssue(t, issueID) })

	publish := func(fb *fakeBroadcaster, e events.Event) {
		bus := events.New()
		registerListeners(bus, fb, newIssueAudience(queries))
		bus.Publish(e)
	}

	cases := []struct {
		name    string
		event   events.Event
		evicted bool // outsider should get an issue:deleted frame
	}{
		{"issue:updated", events.Event{
			Type: protocol.EventIssueUpdated, WorkspaceID: testWorkspaceID, ActorType: "member", ActorID: testUserID,
			Payload: map[string]any{"issue": handler.IssueResponse{ID: issueID, WorkspaceID: testWorkspaceID, Title: "hidden title"}},
		}, false},
		{"comment:created", events.Event{
			Type: protocol.EventCommentCreated, WorkspaceID: testWorkspaceID, ActorType: "member", ActorID: testUserID,
			Payload: map[string]any{"comment": map[string]any{"id": "c1", "issue_id": issueID, "content": "hidden body"}},
		}, false},
		{"issue:updated removing the outsider", events.Event{
			Type: protocol.EventIssueUpdated, WorkspaceID: testWorkspaceID, ActorType: "member", ActorID: testUserID,
			Payload: map[string]any{
				"issue":             handler.IssueResponse{ID: issueID, WorkspaceID: testWorkspaceID},
				"assignees_removed": []string{outsider},
			},
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBroadcaster{}
			publish(fb, tc.event)

			if len(fb.workspaceCalls) != 0 {
				t.Fatalf("issue event was broadcast to the whole workspace")
			}
			got := memberScopeCalls(fb)
			if len(got[testUserID]) != 1 || got[testUserID][0] != tc.event.Type {
				t.Fatalf("owner: expected one %s frame, got %v", tc.event.Type, got[testUserID])
			}
			if len(got[insider]) != 1 || got[insider][0] != tc.event.Type {
				t.Fatalf("issue creator: expected one %s frame, got %v", tc.event.Type, got[insider])
			}
			if tc.evicted {
				if len(got[outsider]) != 1 || got[outsider][0] != protocol.EventIssueDeleted {
					t.Fatalf("removed member: expected only an issue:deleted frame, got %v", got[outsider])
				}
			} else if len(got[outsider]) != 0 {
				t.Fatalf("member who cannot see the issue received %v", got[outsider])
			}
		})
	}

	// Events without an issue keep the workspace broadcast.
	fb := &fakeBroadcaster{}
	publish(fb, events.Event{Type: protocol.EventTaskMessage, WorkspaceID: testWorkspaceID, Payload: map[string]any{"hello": "world"}})
	if len(fb.workspaceCalls) != 1 {
		t.Fatalf("non-issue event: expected workspace broadcast, got %d", len(fb.workspaceCalls))
	}
}
