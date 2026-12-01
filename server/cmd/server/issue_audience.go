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
		queries: queries,
		ttl:     5 * time.Second,
		now:     time.Now,
		cache:   map[string]audienceEntry{},
	}
}

// forget drops cached audiences for a workspace (membership or roles changed).
func (a *issueAudience) forget(workspaceID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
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
	now := a.now()
	if !fresh {
		a.mu.Lock()
		e, ok := a.cache[key]
		a.mu.Unlock()
		if ok && now.Before(e.expires) {
			return e
		}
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
	a.cache[key] = entry
	a.mu.Unlock()
	return entry
}

// issueEventRouting is what the fanout needs to know about one event.
type issueEventRouting struct {
	issueID string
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
