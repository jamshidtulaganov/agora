package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jamshidtulaganov/agora/server/internal/util"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// issueAudience decides who may receive an issue-scoped realtime event.
//
// The non-owner visibility gate (handler.issueVisibilityRestriction /
// IssueBelongsToUser) hides issues from members who are not workspace owners
// unless they own the issue. REST enforces it; the WebSocket used to fan every
// event out to the whole workspace, which leaked hidden issues' titles,
// descriptions, comments and activity. Events that carry an issue id are now
// delivered member by member (realtime.ScopeMember) to the people who can see
// that issue.
//
// Resolving the audience costs one member list plus one ownership check per
// non-owner, so results are cached briefly per issue. Events that can change
// visibility (issue created/updated, member changes) bypass or clear the cache.
type issueAudience struct {
	queries *db.Queries
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]audienceEntry // key: workspaceID + "/" + issueID
	// gen is bumped per workspace by forget. A resolve only stores its result
	// if the generation it started under is still current, so a lookup that
	// raced a visibility change cannot write a stale audience back.
	gen map[string]uint64
	// taskIssue maps an agent task to its issue (immutable once created).
	taskIssue map[string]string
}

type audienceEntry struct {
	// all: every member of the workspace can see the issue — use the plain
	// workspace broadcast.
	all     bool
	members []string // user ids who can see the issue (when !all)
	expires time.Time
}

func newIssueAudience(queries *db.Queries) *issueAudience {
	return &issueAudience{
		queries:   queries,
		ttl:       5 * time.Second,
		now:       time.Now,
		cache:     map[string]audienceEntry{},
		gen:       map[string]uint64{},
		taskIssue: map[string]string{},
	}
}

// invalidatesAudiences reports whether an event can change who may see some
// issue in the workspace, so every cached audience there must be dropped.
// Visibility is inherited from ancestors and depends on agent owners and
// squad membership, so one issue's update can change another issue's
// audience.
func invalidatesAudiences(eventType string) bool {
	switch {
	case eventType == protocol.EventIssueCreated,
		eventType == protocol.EventIssueUpdated,
		eventType == protocol.EventIssueDeleted,
		strings.HasPrefix(eventType, "member:"),
		strings.HasPrefix(eventType, "agent:"),
		strings.HasPrefix(eventType, "squad:"):
		return true
	}
	return false
}

// forget drops cached audiences for a workspace.
func (a *issueAudience) forget(workspaceID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gen[workspaceID]++
	prefix := workspaceID + "/"
	for k := range a.cache {
		if strings.HasPrefix(k, prefix) {
			delete(a.cache, k)
		}
	}
}

// resolve returns who can see the issue. fresh skips the cache (the event
// itself may have changed visibility). Fails closed: on a lookup error only
// the members already confirmed are returned.
func (a *issueAudience) resolve(ctx context.Context, workspaceID, issueID string, fresh bool) audienceEntry {
	key := workspaceID + "/" + issueID
	a.mu.Lock()
	startGen := a.gen[workspaceID]
	e, ok := a.cache[key]
	a.mu.Unlock()
	now := a.now()
	if !fresh && ok && now.Before(e.expires) {
		return e
	}

	entry := audienceEntry{expires: now.Add(a.ttl)}
	wsUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return entry
	}
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return entry
	}
	members, err := a.queries.ListMembers(ctx, wsUUID)
	if err != nil {
		slog.Warn("realtime: issue audience member lookup failed", "workspace_id", workspaceID, "error", err)
		return entry
	}
	visible := make([]string, 0, len(members))
	for _, m := range members {
		if m.Role == "owner" {
			visible = append(visible, util.UUIDToString(m.UserID))
			continue
		}
		owned, err := a.queries.IssueBelongsToUser(ctx, db.IssueBelongsToUserParams{
			IssueID:     issueUUID,
			WorkspaceID: wsUUID,
			UserID:      m.UserID,
		})
		if err != nil || !owned {
			continue
		}
		visible = append(visible, util.UUIDToString(m.UserID))
	}
	entry.all = len(visible) == len(members)
	if !entry.all {
		entry.members = visible
	}

	a.mu.Lock()
	if a.gen[workspaceID] == startGen {
		a.cache[key] = entry
	}
	a.mu.Unlock()
	return entry
}

// ownersOnly is the fail-closed audience: workspace owners, who see every
// issue anyway. Used when an event's issue cannot be determined.
func (a *issueAudience) ownersOnly(ctx context.Context, workspaceID string) audienceEntry {
	entry := audienceEntry{}
	wsUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return entry
	}
	members, err := a.queries.ListMembers(ctx, wsUUID)
	if err != nil {
		slog.Warn("realtime: owner lookup failed", "workspace_id", workspaceID, "error", err)
		return entry
	}
	for _, m := range members {
		if m.Role == "owner" {
			entry.members = append(entry.members, util.UUIDToString(m.UserID))
		}
	}
	return entry
}

// issueForTask returns the issue an agent task works on. hasIssue=false means
// the task is not about an issue (chat, run-only autopilot) and the event is
// not issue-scoped. err means the lookup failed and the caller must fail
// closed.
func (a *issueAudience) issueForTask(ctx context.Context, taskID string) (issueID string, hasIssue bool, err error) {
	a.mu.Lock()
	cached, ok := a.taskIssue[taskID]
	a.mu.Unlock()
	if ok {
		return cached, cached != "", nil
	}
	taskUUID, err := util.ParseUUID(taskID)
	if err != nil {
		return "", false, err
	}
	task, err := a.queries.GetAgentTask(ctx, taskUUID)
	if err != nil {
		return "", false, err
	}
	if task.IssueID.Valid {
		issueID = util.UUIDToString(task.IssueID)
	}
	a.mu.Lock()
	if len(a.taskIssue) > 10000 {
		a.taskIssue = map[string]string{} // bounded; entries are cheap to refetch
	}
	a.taskIssue[taskID] = issueID
	a.mu.Unlock()
	return issueID, issueID != "", nil
}

// issueEventRouting is what the fanout needs to know about one event.
type issueEventRouting struct {
	issueID string
	// taskID is set when the payload names an agent task but no issue; the
	// fanout resolves the task's issue (task:message / task:progress frames
	// carry agent output about the issue).
	taskID string
	// lostAccess are members the event may have just removed from the issue
	// (co-assignees removed, previous member assignee). Those who can no
	// longer see it get an issue:deleted frame so their client drops it.
	lostAccess []string
}

// routeOf extracts the issue an event is about from its marshaled frame.
// Workspace-level events (agents, daemons, projects, …) and events without an
// issue id return ok=false and keep the workspace broadcast. issue:deleted is
// workspace-wide on purpose: it only carries the id, and every client must
// evict the issue.
func routeOf(eventType string, frame []byte) (issueEventRouting, bool) {
	if eventType == protocol.EventIssueDeleted ||
		strings.HasPrefix(eventType, "agent:") ||
		strings.HasPrefix(eventType, "daemon:") ||
		strings.HasPrefix(eventType, "project:") ||
		strings.HasPrefix(eventType, "member:") ||
		strings.HasPrefix(eventType, "workspace:") {
		return issueEventRouting{}, false
	}
	var msg struct {
		Payload map[string]json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(frame, &msg); err != nil || msg.Payload == nil {
		return issueEventRouting{}, false
	}
	id := issueIDFromPayload(msg.Payload)
	if id == "" {
		if taskID := taskIDFromPayload(msg.Payload); taskID != "" {
			return issueEventRouting{taskID: taskID}, true
		}
		return issueEventRouting{}, false
	}
	r := issueEventRouting{issueID: id}
	if eventType == protocol.EventIssueUpdated {
		var removed []string
		_ = json.Unmarshal(msg.Payload["assignees_removed"], &removed)
		r.lostAccess = append(r.lostAccess, removed...)
		var prevType, prevID *string
		_ = json.Unmarshal(msg.Payload["prev_assignee_type"], &prevType)
		_ = json.Unmarshal(msg.Payload["prev_assignee_id"], &prevID)
		if prevType != nil && *prevType == "member" && prevID != nil {
			r.lostAccess = append(r.lostAccess, *prevID)
		}
	}
	return r, true
}

// issueIDFromPayload finds the issue id in the common payload shapes:
// {issue_id}, {issue: {id}}, or any top-level object carrying issue_id
// ({comment: {issue_id}}, {entry: {issue_id}}, {task: {issue_id}}, …).
func issueIDFromPayload(p map[string]json.RawMessage) string {
	valid := func(s string) string {
		if _, err := util.ParseUUID(s); err != nil {
			return ""
		}
		return s
	}
	var s string
	if raw, ok := p["issue_id"]; ok && json.Unmarshal(raw, &s) == nil && valid(s) != "" {
		return s
	}
	if raw, ok := p["issue"]; ok {
		var obj struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &obj) == nil && valid(obj.ID) != "" {
			return obj.ID
		}
	}
	for _, raw := range p {
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var obj struct {
			IssueID string `json:"issue_id"`
		}
		if json.Unmarshal(raw, &obj) == nil && valid(obj.IssueID) != "" {
			return obj.IssueID
		}
	}
	return ""
}

// taskIDFromPayload finds an agent task id: {task_id} or {task: {id}}.
func taskIDFromPayload(p map[string]json.RawMessage) string {
	var s string
	if raw, ok := p["task_id"]; ok && json.Unmarshal(raw, &s) == nil {
		if _, err := util.ParseUUID(s); err == nil {
			return s
		}
	}
	if raw, ok := p["task"]; ok {
		var obj struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			if _, err := util.ParseUUID(obj.ID); err == nil {
				return obj.ID
			}
		}
	}
	return ""
}
