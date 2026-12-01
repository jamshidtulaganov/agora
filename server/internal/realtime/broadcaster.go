package realtime

import "encoding/json"

// Scope types recognised by the broadcaster. Producers and consumers should
// use these constants rather than raw strings so a typo can never silently
// route an event to a non-existent room.
const (
	ScopeWorkspace = "workspace"
	ScopeUser      = "user"
	ScopeTask      = "task"
	ScopeChat      = "chat"
	// ScopeDaemonRuntime routes daemon wakeup frames through the Redis relay.
	// It is consumed by the daemon WebSocket hub, not by browser clients.
	ScopeDaemonRuntime = "daemon_runtime"
	// ScopeMember is one user's connections within one workspace (scope id
	// from MemberScopeID). Server-joined at connect, never by client frames.
	// Issue-scoped events go here, one member at a time, so the non-owner
	// visibility gate holds on the WebSocket too: a member only receives an
	// issue's content if they can see the issue.
	ScopeMember = "member"
)

// MemberScopeID is the ScopeMember id for a user in a workspace.
func MemberScopeID(workspaceID, userID string) string {
	return workspaceID + ":" + userID
}

// MemberRevokedType is the control frame type that, sent to a member scope,
// closes that member's connections to the workspace (they were removed from
// it). It is consumed by the Hub and never delivered to a client.
const MemberRevokedType = "member:revoked"

// MemberRevokedFrame builds the control frame for MemberRevokedType.
func MemberRevokedFrame() []byte {
	return []byte(`{"type":"` + MemberRevokedType + `"}`)
}

// isMemberRevokedFrame reports whether a member-scope message is the revoke
// control frame. Real event frames are larger and never carry this type; the
// size bound keeps the check from parsing every event.
func isMemberRevokedFrame(message []byte) bool {
	if len(message) > 256 {
		return false
	}
	var f struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(message, &f) == nil && f.Type == MemberRevokedType
}

// Broadcaster is the abstraction every realtime event producer should depend
// on instead of *Hub directly.
//
// Phase 1 (MUL-1138) extends the surface with BroadcastToScope so events can
// be fanned out to high-frequency per-resource scopes (`task:{id}`,
// `chat:{id}`) instead of the whole workspace. The legacy methods continue to
// work and now route through BroadcastToScope under the hood.
type Broadcaster interface {
	// BroadcastToScope fans a message out to every connection currently
	// subscribed to ({scopeType, scopeID}) on this node.
	BroadcastToScope(scopeType, scopeID string, message []byte)

	// BroadcastToWorkspace is a back-compat shortcut for
	// BroadcastToScope("workspace", workspaceID, message).
	BroadcastToWorkspace(workspaceID string, message []byte)

	// SendToUser is a back-compat shortcut for
	// BroadcastToScope("user", userID, message). The optional
	// excludeWorkspace argument is preserved for the `member:added`
	// dedup path: connections whose workspaceID matches excludeWorkspace
	// are skipped.
	SendToUser(userID string, message []byte, excludeWorkspace ...string)

	// Broadcast fans a message out to every connection on this node.
	// Used for daemon:* events that have no workspace scope.
	Broadcast(message []byte)
}

// DaemonRuntimeDeliverer consumes daemon-runtime scoped relay frames.
type DaemonRuntimeDeliverer interface {
	DeliverDaemonRuntime(scopeID string, frame []byte, eventID string)
}

// Compile-time assertion that *Hub continues to satisfy Broadcaster.
var _ Broadcaster = (*Hub)(nil)
