package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	"github.com/jamshidtulaganov/agora/server/internal/realtime"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// resolveAssigneeRecipient maps an issue assignee to a concrete notifiable /
// subscribable identity. The inbox_item and issue_subscriber tables only
// accept a 'member' or 'agent' recipient (CHECK constraint), so a SQUAD
// assignee must resolve to the squad's leader agent — mirroring how all
// squad-routed work runs through leader_id. Without this, assigning an issue
// to a squad silently dropped the assignment inbox notification and the
// assignee subscription (both writes failed the CHECK, were logged, and
// swallowed). Returns ok=false when the assignee cannot be resolved (blank id,
// or a squad with no valid leader) so callers skip the write cleanly.
func resolveAssigneeRecipient(queries *db.Queries, assigneeType, assigneeID string) (string, string, bool) {
	switch assigneeType {
	case "member", "agent":
		return assigneeType, assigneeID, assigneeID != ""
	case "squad":
		sid, err := util.ParseUUID(assigneeID)
		if err != nil {
			return "", "", false
		}
		squad, err := queries.GetSquad(context.Background(), sid)
		if err != nil || !squad.LeaderID.Valid {
			return "", "", false
		}
		return "agent", util.UUIDToString(squad.LeaderID), true
	default:
		return "", "", false
	}
}

// registerListeners wires up event bus listeners for WS broadcasting.
// Personal events (inbox, invites) are sent only to the target user via
// SendToUser. All other events are broadcast to the workspace room.
//
// The broadcaster parameter is intentionally typed as the realtime.Broadcaster
// interface (not *realtime.Hub) so that this layer can later be swapped out
// for a Redis-backed relay or a feature-flagged dual-write implementation
// without touching any of the event listeners below. This is Phase 0 of the
// horizontal-scaling plan tracked in MUL-1138.
// registerListeners wires the event bus to the realtime broadcaster. audience
// (nil only in tests that do not exercise visibility) routes issue-scoped
// events to the members allowed to see the issue; see issueAudience.
func registerListeners(bus *events.Bus, b realtime.Broadcaster, audience *issueAudience) {
	// Personal events should NOT be broadcast to the whole workspace.
	personalEvents := map[string]bool{
		protocol.EventInboxNew:           true,
		protocol.EventInboxRead:          true,
		protocol.EventInboxArchived:      true,
		protocol.EventInboxBatchRead:     true,
		protocol.EventInboxBatchArchived: true,
		protocol.EventInvitationCreated:  true,
		protocol.EventInvitationRevoked:  true,
		// The Agora Assistant is user-scoped end to end: its events carry no
		// workspace and must never reach a workspace room.
		protocol.EventAssistantMessage:      true,
		protocol.EventAssistantToolActivity: true,
		protocol.EventAssistantRunFinished:  true,
	}

	// Helper: marshal event and send to a specific user.
	sendToRecipient := func(b realtime.Broadcaster, e events.Event, recipientID string) {
		if recipientID == "" {
			return
		}
		data, err := json.Marshal(map[string]any{"type": e.Type, "payload": e.Payload, "actor_id": e.ActorID, "actor_type": e.ActorType})
		if err != nil {
			return
		}
		realtime.M.RecordEvent(e.Type)
		b.SendToUser(recipientID, data)
	}

	// inbox:new — extract recipient from nested item
	bus.Subscribe(protocol.EventInboxNew, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		item, ok := payload["item"].(map[string]any)
		if !ok {
			return
		}
		recipientID, _ := item["recipient_id"].(string)
		sendToRecipient(b, e, recipientID)
	})

	// inbox:read, inbox:archived, inbox:batch-read, inbox:batch-archived
	// — extract recipient from top-level payload
	for _, eventType := range []string{
		protocol.EventInboxRead, protocol.EventInboxArchived,
		protocol.EventInboxBatchRead, protocol.EventInboxBatchArchived,
	} {
		bus.Subscribe(eventType, func(e events.Event) {
			payload, ok := e.Payload.(map[string]any)
			if !ok {
				return
			}
			recipientID, _ := payload["recipient_id"].(string)
			sendToRecipient(b, e, recipientID)
		})
	}

	// assistant:* — the payload names its own recipient. Every WS client is
	// already auto-subscribed to its user scope, so one SendToUser reaches the
	// person in whatever workspace tab they happen to have open.
	for _, eventType := range []string{
		protocol.EventAssistantMessage,
		protocol.EventAssistantToolActivity,
		protocol.EventAssistantRunFinished,
	} {
		bus.Subscribe(eventType, func(e events.Event) {
			payload, ok := e.Payload.(protocol.AssistantRecipient)
			if !ok {
				slog.Warn("assistant event with no recipient", "event_type", e.Type, "type", fmt.Sprintf("%T", e.Payload))
				return
			}
			sendToRecipient(b, e, payload.RecipientUserID())
		})
	}

	// invitation:created — send to the invitee so they see the invitation in real time.
	bus.Subscribe(protocol.EventInvitationCreated, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		inv, ok := payload["invitation"].(handler.InvitationResponse)
		if !ok {
			// Fallback for map encoding.
			if invMap, ok := payload["invitation"].(map[string]any); ok {
				if uid, _ := invMap["invitee_user_id"].(*string); uid != nil && *uid != "" {
					data, err := json.Marshal(map[string]any{"type": e.Type, "payload": e.Payload, "actor_id": e.ActorID, "actor_type": e.ActorType})
					if err != nil {
						return
					}
					realtime.M.RecordEvent(e.Type)
					b.SendToUser(*uid, data)
				}
			}
			return
		}
		if inv.InviteeUserID != nil && *inv.InviteeUserID != "" {
			data, err := json.Marshal(map[string]any{"type": e.Type, "payload": e.Payload, "actor_id": e.ActorID, "actor_type": e.ActorType})
			if err != nil {
				return
			}
			realtime.M.RecordEvent(e.Type)
			b.SendToUser(*inv.InviteeUserID, data)
		}
	})

	// invitation:revoked — send to the invitee so their pending list updates.
	bus.Subscribe(protocol.EventInvitationRevoked, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		uid, _ := payload["invitee_user_id"].(*string)
		if uid != nil && *uid != "" {
			sendToRecipient(b, e, *uid)
		}
	})

	// member:added — also send to the invited user so they discover the new workspace.
	// Pass excludeWorkspace so clients already in the target room (reached via
	// BroadcastToWorkspace in SubscribeAll) don't receive the event twice.
	bus.Subscribe(protocol.EventMemberAdded, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		var userID string
		switch m := payload["member"].(type) {
		case handler.MemberWithUserResponse:
			userID = m.UserID
		case map[string]any:
			userID, _ = m["user_id"].(string)
		default:
			slog.Warn("member:added: unexpected member payload type", "type", fmt.Sprintf("%T", payload["member"]))
		}
		if userID == "" {
			return
		}
		data, err := json.Marshal(map[string]any{"type": e.Type, "payload": e.Payload, "actor_id": e.ActorID, "actor_type": e.ActorType})
		if err != nil {
			return
		}
		realtime.M.RecordEvent(e.Type)
		b.SendToUser(userID, data, e.WorkspaceID)
	})

	// SubscribeAll handles workspace-broadcast for non-personal events.
	bus.SubscribeAll(func(e events.Event) {
		// Skip personal events — they are handled by type-specific listeners above.
		if personalEvents[e.Type] {
			return
		}

		msg := map[string]any{
			"type":       e.Type,
			"payload":    e.Payload,
			"actor_id":   e.ActorID,
			"actor_type": e.ActorType,
		}
		data, err := json.Marshal(msg)
		if err != nil {
			slog.Error("failed to marshal event", "event_type", e.Type, "error", err)
			return
		}

		// Phase 1 (MUL-1138): the per-resource scope routing for high-frequency
		// task/chat events is intentionally NOT enabled yet. The server-side
		// pieces — Hub.subscribe/unsubscribe protocol, ScopeAuthorizer, Redis
		// Streams relay — have all landed, but the client (WSClient + the
		// per-page chat/task hooks) does not yet send `subscribe` frames or
		// replay subscriptions on reconnect. Routing these events through
		// `BroadcastToScope("task"|"chat", ...)` today would silently drop
		// every chat/task message on the floor, breaking the live chat
		// timeline, chat unread badges, and pending-task UI.
		//
		// Until the client lands its scope-subscription PR, we keep
		// task/chat events on workspace fanout (same behavior as before this
		// PR). The `Event.TaskID` / `Event.ChatSessionID` hints are still
		// populated by producers so that flipping the switch later is a
		// one-line change here. See review on PR #1429 for context.

		if e.WorkspaceID != "" {
			realtime.M.RecordEvent(e.Type)
			if audience != nil {
				if invalidatesAudiences(e.Type) {
					audience.forget(e.WorkspaceID)
				}
				route, ok := routeOf(e.Type, data)
				if !ok && e.TaskID != "" && !strings.HasPrefix(e.Type, "chat:") {
					route, ok = issueEventRouting{taskID: e.TaskID}, true
				}
				if ok {
					fanoutIssueEvent(b, audience, e, route, data)
					return
				}
			}
			b.BroadcastToWorkspace(e.WorkspaceID, data)
			// A removed member's open sockets would otherwise keep receiving
			// workspace events until they reconnect (the connect-time
			// membership check is the only other gate). Close them, after the
			// member:removed frame above so their client still learns why.
			if e.Type == protocol.EventMemberRemoved {
				if uid := removedMemberUserID(e.Payload); uid != "" {
					b.BroadcastToScope(realtime.ScopeMember, realtime.MemberScopeID(e.WorkspaceID, uid), realtime.MemberRevokedFrame())
				}
			}
		} else if strings.HasPrefix(e.Type, "daemon:") {
			realtime.M.RecordEvent(e.Type)
			b.Broadcast(data)
		}
		// Otherwise drop — no global broadcast for non-daemon events without a workspace.
	})
}

// fanoutIssueEvent delivers an issue-scoped event only to members who can see
// the issue — the WebSocket side of the non-owner visibility gate. Members the event
// just took off the issue get an issue:deleted frame instead, so their client
// evicts an issue it may no longer show.
func fanoutIssueEvent(b realtime.Broadcaster, audience *issueAudience, e events.Event, route issueEventRouting, data []byte) {
	ctx := context.Background()
	if route.issueID == "" && route.taskID != "" {
		issueID, hasIssue, err := audience.issueForTask(ctx, route.taskID)
		switch {
		case err != nil:
			// Cannot tell which issue the task is about: owners only.
			for _, uid := range audience.ownersOnly(ctx, e.WorkspaceID).members {
				b.BroadcastToScope(realtime.ScopeMember, realtime.MemberScopeID(e.WorkspaceID, uid), data)
			}
			return
		case !hasIssue:
			// Not about an issue (chat, run-only autopilot): workspace-level.
			b.BroadcastToWorkspace(e.WorkspaceID, data)
			return
		}
		route.issueID = issueID
	}
	fresh := e.Type == protocol.EventIssueCreated || e.Type == protocol.EventIssueUpdated
	// Always per member, even when everyone can see the issue: the member
	// list comes from the database, so a removed member whose socket is still
	// in the workspace room is never addressed.
	who := audience.resolve(ctx, e.WorkspaceID, route.issueID, fresh)
	can := make(map[string]bool, len(who.members))
	for _, uid := range who.members {
		can[uid] = true
		b.BroadcastToScope(realtime.ScopeMember, realtime.MemberScopeID(e.WorkspaceID, uid), data)
	}
	if len(route.lostAccess) == 0 {
		return
	}
	evict, err := json.Marshal(map[string]any{
		"type":       protocol.EventIssueDeleted,
		"payload":    map[string]any{"issue_id": route.issueID},
		"actor_id":   e.ActorID,
		"actor_type": e.ActorType,
	})
	if err != nil {
		return
	}
	sent := map[string]bool{}
	for _, uid := range route.lostAccess {
		if can[uid] || sent[uid] {
			continue
		}
		sent[uid] = true
		b.BroadcastToScope(realtime.ScopeMember, realtime.MemberScopeID(e.WorkspaceID, uid), evict)
	}
}

// removedMemberUserID reads user_id from a member:removed payload.
func removedMemberUserID(payload any) string {
	m, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	uid, _ := m["user_id"].(string)
	return uid
}
