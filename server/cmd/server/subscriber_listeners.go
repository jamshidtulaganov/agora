package main

import (
	"context"
	"log/slog"

	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// registerSubscriberListeners wires up event bus listeners that auto-subscribe
// relevant users to issues. This ensures creators, assignees, and commenters
// are automatically tracked as issue subscribers.
func registerSubscriberListeners(bus *events.Bus, queries *db.Queries) {
	// issue:created — subscribe creator + assignee (if different)
	bus.Subscribe(protocol.EventIssueCreated, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		// Issues created via handler use IssueResponse; autopilot-created issues
		// use map[string]any (see service/autopilot.go → issueToMap).
		issue, ok := extractIssueFields(payload["issue"])
		if !ok {
			return
		}

		// Subscribe the creator
		addSubscriber(bus, queries, e.WorkspaceID, issue.ID, issue.CreatorType, issue.CreatorID, "creator")

		// Subscribe the assignee if exists and different from creator. A squad
		// assignee resolves to its leader agent (subscriber accepts member/agent
		// only) — see resolveAssigneeRecipient.
		if issue.AssigneeType != nil && issue.AssigneeID != nil &&
			!(*issue.AssigneeType == issue.CreatorType && *issue.AssigneeID == issue.CreatorID) {
			if rt, rid, ok := resolveAssigneeRecipient(queries, *issue.AssigneeType, *issue.AssigneeID); ok {
				addSubscriber(bus, queries, e.WorkspaceID, issue.ID, rt, rid, "assignee")
			}
		}

		// Subscribe additional (co-)assignees.
		if issue.AdditionalAssigneeIDs != nil {
			for _, uid := range *issue.AdditionalAssigneeIDs {
				addSubscriber(bus, queries, e.WorkspaceID, issue.ID, "member", uid, "assignee")
			}
		}

		// Subscribe @mentioned users in description
		if issue.Description != nil && *issue.Description != "" {
			for _, m := range parseMentions(*issue.Description) {
				addSubscriber(bus, queries, e.WorkspaceID, issue.ID, m.Type, m.ID, "mentioned")
			}
		}
	})

	// issue:updated — subscribe new assignee or @mentioned users
	bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		issue, ok := extractIssueFields(payload["issue"])
		if !ok {
			return
		}

		// Subscribe new assignee if assignee changed (squad -> leader agent).
		if assigneeChanged, _ := payload["assignee_changed"].(bool); assigneeChanged {
			if issue.AssigneeType != nil && issue.AssigneeID != nil {
				if rt, rid, ok := resolveAssigneeRecipient(queries, *issue.AssigneeType, *issue.AssigneeID); ok {
					addSubscriber(bus, queries, e.WorkspaceID, issue.ID, rt, rid, "assignee")
				}
			}
		}

		// Subscribe newly added co-assignees.
		if added, _ := payload["assignees_added"].([]string); len(added) > 0 {
			for _, uid := range added {
				addSubscriber(bus, queries, e.WorkspaceID, issue.ID, "member", uid, "assignee")
			}
		}

		// People taken off the issue (co-assignees removed, or a member who
		// lost the primary assignment) keep receiving comment and status
		// notifications through their subscription — which carry issue
		// content. Drop the subscription when they can no longer see the issue.
		if removed, _ := payload["assignees_removed"].([]string); len(removed) > 0 {
			for _, uid := range removed {
				dropSubscriptionIfHidden(bus, queries, e.WorkspaceID, issue.ID, uid)
			}
		}
		if assigneeChanged, _ := payload["assignee_changed"].(bool); assigneeChanged {
			prevType, _ := payload["prev_assignee_type"].(*string)
			prevID, _ := payload["prev_assignee_id"].(*string)
			if prevType != nil && *prevType == "member" && prevID != nil {
				dropSubscriptionIfHidden(bus, queries, e.WorkspaceID, issue.ID, *prevID)
			}
		}

		// Subscribe newly @mentioned users in description
		if descriptionChanged, _ := payload["description_changed"].(bool); descriptionChanged && issue.Description != nil {
			newMentions := parseMentions(*issue.Description)
			if len(newMentions) > 0 {
				prevMentioned := map[string]bool{}
				if prevDescription, _ := payload["prev_description"].(*string); prevDescription != nil {
					for _, m := range parseMentions(*prevDescription) {
						prevMentioned[m.Type+":"+m.ID] = true
					}
				}
				for _, m := range newMentions {
					if !prevMentioned[m.Type+":"+m.ID] {
						addSubscriber(bus, queries, e.WorkspaceID, issue.ID, m.Type, m.ID, "mentioned")
					}
				}
			}
		}
	})

	// comment:created — subscribe the commenter
	bus.Subscribe(protocol.EventCommentCreated, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}

		// Comments created via handler use CommentResponse; agent comments from task.go use map[string]any
		var issueID, authorType, authorID string
		if comment, ok := payload["comment"].(handler.CommentResponse); ok {
			issueID = comment.IssueID
			authorType = comment.AuthorType
			authorID = comment.AuthorID
		} else if commentMap, ok := payload["comment"].(map[string]any); ok {
			issueID, _ = commentMap["issue_id"].(string)
			authorType, _ = commentMap["author_type"].(string)
			authorID, _ = commentMap["author_id"].(string)
		} else {
			return
		}
		if issueID == "" || authorID == "" {
			return
		}

		// Platform-authored system comments (MUL-2538 child-done parent notify)
		// have author_type='system' and a zero UUID author. They must NOT
		// add a subscriber row: issue_subscriber.user_type is constrained to
		// ('member','agent'), and a "system" subscriber has no inbox to read
		// anyway. Skip them at the side-effect boundary so the system event
		// stays a pure WS broadcast for the timeline.
		if authorType == "system" {
			return
		}

		addSubscriber(bus, queries, e.WorkspaceID, issueID, authorType, authorID, "commenter")
	})
}

// extractIssueFields normalizes an issue payload that may be either a
// handler.IssueResponse struct (HTTP handler path) or a map[string]any
// (autopilot service path) into a common shape.
func extractIssueFields(v any) (handler.IssueResponse, bool) {
	if issue, ok := v.(handler.IssueResponse); ok {
		return issue, true
	}
	m, ok := v.(map[string]any)
	if !ok {
		return handler.IssueResponse{}, false
	}
	issue := handler.IssueResponse{}
	issue.ID, _ = m["id"].(string)
	issue.WorkspaceID, _ = m["workspace_id"].(string)
	issue.CreatorType, _ = m["creator_type"].(string)
	issue.CreatorID, _ = m["creator_id"].(string)
	issue.AssigneeType, _ = m["assignee_type"].(*string)
	issue.AssigneeID, _ = m["assignee_id"].(*string)
	issue.Description, _ = m["description"].(*string)
	if issue.ID == "" || issue.CreatorID == "" {
		return handler.IssueResponse{}, false
	}
	return issue, true
}

// addSubscriber adds a user as an issue subscriber and publishes a
// subscriber:added event for real-time frontend sync.
func addSubscriber(bus *events.Bus, queries *db.Queries, workspaceID, issueID, userType, userID, reason string) {
	err := queries.AddIssueSubscriber(context.Background(), db.AddIssueSubscriberParams{
		IssueID:  parseUUID(issueID),
		UserType: userType,
		UserID:   parseUUID(userID),
		Reason:   reason,
	})
	if err != nil {
		slog.Error("failed to add issue subscriber",
			"issue_id", issueID,
			"user_type", userType,
			"user_id", userID,
			"reason", reason,
			"error", err,
		)
		return
	}

	bus.Publish(events.Event{
		Type:        protocol.EventSubscriberAdded,
		WorkspaceID: workspaceID,
		Payload: map[string]any{
			"issue_id":  issueID,
			"user_type": userType,
			"user_id":   userID,
			"reason":    reason,
		},
	})
}

// memberCanSeeIssue applies the non-owner visibility gate to a notification
// recipient: workspace owners see every issue; anyone else only issues they
// own (IssueBelongsToUser). Fails closed — a lookup error, or someone who is
// no longer a member, means "cannot see".
func memberCanSeeIssue(ctx context.Context, queries *db.Queries, workspaceID, issueID, userID string) bool {
	wsUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return false
	}
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return false
	}
	userUUID, err := util.ParseUUID(userID)
	if err != nil {
		return false
	}
	member, err := queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      userUUID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		return false
	}
	if member.Role == "owner" {
		return true
	}
	visible, err := queries.IssueBelongsToUser(ctx, db.IssueBelongsToUserParams{
		IssueID:     issueUUID,
		WorkspaceID: wsUUID,
		UserID:      userUUID,
	})
	return err == nil && visible
}

// dropSubscriptionIfHidden removes a member's issue subscription when the
// non-owner visibility gate no longer lets them see the issue. Workspace
// owners see everything and keep theirs. A lookup error removes the
// subscription (fail closed: a missed notification beats leaking content).
func dropSubscriptionIfHidden(bus *events.Bus, queries *db.Queries, workspaceID, issueID, userID string) {
	ctx := context.Background()
	issueUUID, err := util.ParseUUID(issueID)
	if err != nil {
		return
	}
	userUUID, err := util.ParseUUID(userID)
	if err != nil {
		return
	}
	if memberCanSeeIssue(ctx, queries, workspaceID, issueID, userID) {
		return
	}
	n, err := queries.RemoveIssueSubscriberReturning(ctx, db.RemoveIssueSubscriberReturningParams{
		IssueID:  issueUUID,
		UserType: "member",
		UserID:   userUUID,
	})
	if err != nil {
		slog.Error("failed to drop hidden issue subscriber", "issue_id", issueID, "user_id", userID, "error", err)
		return
	}
	if n == 0 {
		return
	}
	bus.Publish(events.Event{
		Type:        protocol.EventSubscriberRemoved,
		WorkspaceID: workspaceID,
		Payload: map[string]any{
			"issue_id":  issueID,
			"user_type": "member",
			"user_id":   userID,
		},
	})
}
