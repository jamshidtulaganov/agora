package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jamshidtulaganov/agora/server/internal/assistant"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
)

// Assistant tools for per-project statuses. Every write runs through the real
// HTTP handler (assistantInvoke), so the owner/admin rule and validation are
// the same ones the project settings UI hits.

func (h *Handler) assistantProjectForStatuses(ctx context.Context, caller assistantCaller, workspaceID, ref string) (db.Workspace, db.Project, error) {
	ws, _, err := h.assistantMembership(ctx, caller.UUID, strings.TrimSpace(workspaceID))
	if err != nil {
		return db.Workspace{}, db.Project{}, err
	}
	project, err := h.assistantResolveProject(ctx, ws, ref)
	if err != nil {
		return db.Workspace{}, db.Project{}, err
	}
	return ws, project, nil
}

// assistantResolveProjectStatus finds a custom status of the project by UUID
// or (case-insensitive) name.
func (h *Handler) assistantResolveProjectStatus(ctx context.Context, project db.Project, ref string) (db.ProjectStatus, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return db.ProjectStatus{}, errors.New("status is required — a custom status name or UUID from list_project_statuses")
	}
	rows, err := h.Queries.ListProjectStatuses(ctx, project.ID)
	if err != nil {
		return db.ProjectStatus{}, errors.New("could not read the project's statuses")
	}
	if id, perr := util.ParseUUID(ref); perr == nil {
		for _, r := range rows {
			if r.ID == id {
				return r, nil
			}
		}
	}
	for _, r := range rows {
		if strings.EqualFold(strings.TrimSpace(r.Name), ref) {
			return r, nil
		}
	}
	return db.ProjectStatus{}, errors.New("no custom status \"" + ref + "\" in project " + project.Title + " — list_project_statuses shows the ones it has")
}

func (h *Handler) assistantListProjectStatuses(ctx context.Context, caller assistantCaller, raw json.RawMessage) (json.RawMessage, error) {
	var args assistantProjectRefArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errAssistantBadArgs
	}
	ws, project, err := h.assistantProjectForStatuses(ctx, caller, args.WorkspaceID, args.Project)
	if err != nil {
		return nil, err
	}
	projectID := uuidToString(project.ID)
	status, body := h.assistantInvoke(ctx, h.ListProjectStatuses, http.MethodGet, "/api/projects/"+projectID+"/statuses",
		caller.ID, uuidToString(ws.ID), "", map[string]string{"id": projectID})
	if status != http.StatusOK {
		return nil, assistantHandlerError(status, body, "could not list the project's statuses")
	}
	var resp ProjectStatusesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, errors.New("could not read the project's statuses")
	}
	return json.Marshal(map[string]any{
		"project":    project.Title,
		"builtin":    resp.Builtin,
		"custom":     resp.Custom,
		"can_manage": resp.CanManage,
	})
}

type assistantCreateProjectStatusArgs struct {
	WorkspaceID string `json:"workspace_id"`
	Project     string `json:"project"`
	Name        string `json:"name"`
	BaseStatus  string `json:"base_status"`
}

func (h *Handler) assistantCreateProjectStatus(ctx context.Context, caller assistantCaller, raw json.RawMessage) (json.RawMessage, error) {
	var args assistantCreateProjectStatusArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errAssistantBadArgs
	}
	ws, project, err := h.assistantProjectForStatuses(ctx, caller, args.WorkspaceID, args.Project)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{"name": strings.TrimSpace(args.Name), "base_status": args.BaseStatus})
	projectID := uuidToString(project.ID)
	status, respBody := h.assistantInvoke(ctx, h.CreateProjectStatus, http.MethodPost, "/api/projects/"+projectID+"/statuses",
		caller.ID, uuidToString(ws.ID), string(body), map[string]string{"id": projectID})
	if status != http.StatusCreated {
		return nil, assistantHandlerError(status, respBody, "could not add the status")
	}
	var created ProjectStatusResponse
	_ = json.Unmarshal(respBody, &created)
	return json.Marshal(map[string]any{
		"created":     true,
		"project":     project.Title,
		"status":      created.Name,
		"base_status": created.BaseStatus,
		"id":          created.ID,
	})
}

type assistantRenameProjectStatusArgs struct {
	WorkspaceID string `json:"workspace_id"`
	Project     string `json:"project"`
	Status      string `json:"status"`
	Name        string `json:"name"`
}

func (h *Handler) assistantRenameProjectStatus(ctx context.Context, caller assistantCaller, raw json.RawMessage) (json.RawMessage, error) {
	var args assistantRenameProjectStatusArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errAssistantBadArgs
	}
	ws, project, err := h.assistantProjectForStatuses(ctx, caller, args.WorkspaceID, args.Project)
	if err != nil {
		return nil, err
	}
	st, err := h.assistantResolveProjectStatus(ctx, project, args.Status)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{"name": strings.TrimSpace(args.Name)})
	projectID, statusID := uuidToString(project.ID), uuidToString(st.ID)
	status, respBody := h.assistantInvoke(ctx, h.UpdateProjectStatus, http.MethodPatch,
		"/api/projects/"+projectID+"/statuses/"+statusID, caller.ID, uuidToString(ws.ID), string(body),
		map[string]string{"id": projectID, "statusId": statusID})
	if status != http.StatusOK {
		return nil, assistantHandlerError(status, respBody, "could not rename the status")
	}
	return json.Marshal(map[string]any{
		"renamed": true,
		"project": project.Title,
		"from":    st.Name,
		"status":  strings.TrimSpace(args.Name),
	})
}

type assistantProjectStatusVisibilityArgs struct {
	WorkspaceID string `json:"workspace_id"`
	Project     string `json:"project"`
	Status      string `json:"status"`
	Visible     bool   `json:"visible"`
}

func (h *Handler) assistantSetProjectStatusVisibility(ctx context.Context, caller assistantCaller, raw json.RawMessage) (json.RawMessage, error) {
	var args assistantProjectStatusVisibilityArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errAssistantBadArgs
	}
	ws, project, err := h.assistantProjectForStatuses(ctx, caller, args.WorkspaceID, args.Project)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{"status": args.Status, "visible": args.Visible})
	projectID := uuidToString(project.ID)
	status, respBody := h.assistantInvoke(ctx, h.SetProjectStatusVisibility, http.MethodPut,
		"/api/projects/"+projectID+"/statuses/visibility", caller.ID, uuidToString(ws.ID), string(body),
		map[string]string{"id": projectID})
	if status != http.StatusOK {
		return nil, assistantHandlerError(status, respBody, "could not change the status visibility")
	}
	return json.Marshal(map[string]any{
		"updated": true,
		"project": project.Title,
		"status":  args.Status,
		"visible": args.Visible,
	})
}

type assistantDeleteProjectStatusArgs struct {
	WorkspaceID string `json:"workspace_id"`
	Project     string `json:"project"`
	Status      string `json:"status"`
}

func (h *Handler) assistantDeleteProjectStatus(ctx context.Context, caller assistantCaller, raw json.RawMessage) (json.RawMessage, error) {
	var args assistantDeleteProjectStatusArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, errAssistantBadArgs
	}
	ws, project, err := h.assistantProjectForStatuses(ctx, caller, args.WorkspaceID, args.Project)
	if err != nil {
		return nil, err
	}
	st, err := h.assistantResolveProjectStatus(ctx, project, args.Status)
	if err != nil {
		return nil, err
	}
	statusID := uuidToString(st.ID)
	out, err := h.assistantAwaitConfirmation(ctx, caller, raw, assistantOperationPlan{
		Tool: assistant.ToolDeleteProjectStatus,
		Summary: "Delete status “" + st.Name + "” from project " + project.Title +
			". Its issues move back to " + st.BaseStatus + ".",
		Workspace: ws,
		Target:    assistantOperationTarget{Type: "project status", Identifier: statusID, Title: st.Name},
	})
	if out != nil || err != nil {
		return out, err
	}
	projectID := uuidToString(project.ID)
	status, respBody := h.assistantInvoke(ctx, h.DeleteProjectStatus, http.MethodDelete,
		"/api/projects/"+projectID+"/statuses/"+statusID, caller.ID, uuidToString(ws.ID), "",
		map[string]string{"id": projectID, "statusId": statusID})
	if status != http.StatusNoContent && status != http.StatusOK {
		return nil, assistantHandlerError(status, respBody, "could not delete the status")
	}
	return json.Marshal(map[string]any{
		"deleted": true,
		"project": project.Title,
		"status":  st.Name,
	})
}
