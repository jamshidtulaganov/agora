package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	"github.com/jamshidtulaganov/agora/server/internal/realtime"
	"github.com/jamshidtulaganov/agora/server/internal/util"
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

func TestRouteOf_TaskOnlyPayload(t *testing.T) {
	taskID := "44444444-4444-4444-8444-444444444444"
	r, ok := routeOf(protocol.EventTaskMessage, frameOf(t, protocol.EventTaskMessage, map[string]any{"task_id": taskID, "content": "agent output"}))
	if !ok || r.issueID != "" || r.taskID != taskID {
		t.Fatalf("routeOf = %+v (ok=%v), want task-only route", r, ok)
	}
}

// task:* frames often carry only a task id. They must follow the task's issue
// visibility, and fail closed (owners only) when the task cannot be resolved.
func TestFanout_TaskEventsFollowIssueVisibility(t *testing.T) {
	queries := db.New(testPool)
	insider := addTestMember(t, "audience-task-insider@agora.dev")
	outsider := addTestMember(t, "audience-task-outsider@agora.dev")
	issueID := createTestIssue(t, testWorkspaceID, insider)
	t.Cleanup(func() { cleanupTestIssue(t, issueID) })

	agentID := util.UUIDToString(pickFixtureAgent(t))
	var runtimeID, taskID string
	if err := testPool.QueryRow(context.Background(), `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatalf("agent runtime: %v", err)
	}
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority)
		VALUES ($1, $2, $3, 'running', 0) RETURNING id::text`, agentID, runtimeID, issueID).Scan(&taskID); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, taskID)
	})

	send := func(task string, viaHint bool) *fakeBroadcaster {
		fb := &fakeBroadcaster{}
		bus := events.New()
		registerListeners(bus, fb, newIssueAudience(queries))
		e := events.Event{Type: protocol.EventTaskMessage, WorkspaceID: testWorkspaceID, Payload: map[string]any{"task_id": task, "content": "agent output"}}
		if viaHint {
			e.TaskID = task
			e.Payload = map[string]any{"content": "agent output"}
		}
		bus.Publish(e)
		return fb
	}

	for _, viaHint := range []bool{false, true} {
		fb := send(taskID, viaHint)
		got := memberScopeCalls(fb)
		if len(fb.workspaceCalls) != 0 || len(got[insider]) != 1 || len(got[testUserID]) != 1 || len(got[outsider]) != 0 {
			t.Fatalf("viaHint=%v: task event routing wrong: workspace=%d members=%v", viaHint, len(fb.workspaceCalls), got)
		}
	}

	// Unknown task: owners only, never the workspace.
	fb := send("55555555-5555-4555-8555-555555555555", false)
	got := memberScopeCalls(fb)
	if len(fb.workspaceCalls) != 0 || len(got[insider]) != 0 || len(got[outsider]) != 0 || len(got[testUserID]) != 1 {
		t.Fatalf("unresolvable task: expected owners only, got workspace=%d members=%v", len(fb.workspaceCalls), got)
	}
}

// A lookup that started before a visibility change must not write its stale
// result back into the cache.
func TestIssueAudience_ForgetBeatsInFlightResolve(t *testing.T) {
	a := newIssueAudience(db.New(testPool))
	issueID := createTestIssue(t, testWorkspaceID, testUserID)
	t.Cleanup(func() { cleanupTestIssue(t, issueID) })

	// Simulate: resolve starts under gen 0, forget happens, then resolve stores.
	a.mu.Lock()
	a.gen[testWorkspaceID] = 0
	a.mu.Unlock()
	realNow := a.now
	a.now = func() time.Time {
		a.forget(testWorkspaceID) // bump gen while the resolve is in flight
		return realNow()
	}
	a.resolve(context.Background(), testWorkspaceID, issueID, true)
	a.mu.Lock()
	_, cached := a.cache[testWorkspaceID+"/"+issueID]
	a.mu.Unlock()
	if cached {
		t.Fatal("stale audience was cached after a concurrent forget")
	}
}

// Removing a member closes their open sockets (after the member:removed frame
// itself goes out), and issue events never take the workspace-room shortcut.
func TestRegisterListeners_MemberRemovedRevokesSockets(t *testing.T) {
	fb := &fakeBroadcaster{}
	bus := events.New()
	registerListeners(bus, fb, newIssueAudience(db.New(testPool)))
	removed := "66666666-6666-4666-8666-666666666666"
	bus.Publish(events.Event{
		Type: protocol.EventMemberRemoved, WorkspaceID: testWorkspaceID,
		Payload: map[string]any{"user_id": removed, "workspace_id": testWorkspaceID},
	})
	if len(fb.workspaceCalls) != 1 {
		t.Fatalf("member:removed should still reach the workspace, got %d broadcasts", len(fb.workspaceCalls))
	}
	revoked := false
	for _, c := range fb.scopeCalls {
		if c.scopeType == realtime.ScopeMember && c.scopeID == realtime.MemberScopeID(testWorkspaceID, removed) &&
			string(c.msg) == string(realtime.MemberRevokedFrame()) {
			revoked = true
		}
	}
	if !revoked {
		t.Fatalf("no revoke frame sent to the removed member's scope: %+v", fb.scopeCalls)
	}
}
