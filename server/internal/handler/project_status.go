package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// Per-project statuses.
//
// Every project shows the built-in statuses Backlog, To do, In progress,
// Review and Done. Blocked and Cancelled exist on every project too (old
// issues and agents use them) but are hidden from the project's board and
// pickers until an owner/admin turns them on. On top of those, owners and
// admins add custom statuses; each one sits on a base built-in status, which
// is what issue.status holds and what agents, QA and automations act on.

// projectStatusBuiltins is the display order of built-in statuses.
var projectStatusBuiltins = []string{"backlog", "todo", "in_progress", "in_review", "done", "blocked", "cancelled"}

// projectStatusOptional are the built-ins hidden until enabled per project.
var projectStatusOptional = map[string]bool{"blocked": true, "cancelled": true}

// projectStatusSettingsKey stores the enabled optional built-ins in
// project.settings as a JSON array, e.g. ["blocked"].
const projectStatusSettingsKey = "visible_optional_statuses"

const maxProjectStatuses = 30

type ProjectBuiltinStatusResponse struct {
	Status  string `json:"status"`
	Visible bool   `json:"visible"`
	// Optional built-ins (blocked, cancelled) can be shown or hidden; the
	// others are always visible.
	Optional bool `json:"optional"`
}

type ProjectStatusResponse struct {
	ID         string  `json:"id"`
	ProjectID  string  `json:"project_id"`
	Name       string  `json:"name"`
	BaseStatus string  `json:"base_status"`
	Position   float64 `json:"position"`
}

type ProjectStatusesResponse struct {
	Builtin []ProjectBuiltinStatusResponse `json:"builtin"`
	Custom  []ProjectStatusResponse        `json:"custom"`
	// CanManage tells the UI whether to show the add/rename/delete controls.
	CanManage bool `json:"can_manage"`
}

func projectStatusToResponse(s db.ProjectStatus) ProjectStatusResponse {
	return ProjectStatusResponse{
		ID:         uuidToString(s.ID),
		ProjectID:  uuidToString(s.ProjectID),
		Name:       s.Name,
		BaseStatus: s.BaseStatus,
		Position:   s.Position,
	}
}

func isBuiltinIssueStatus(s string) bool {
	for _, b := range projectStatusBuiltins {
		if b == s {
			return true
		}
	}
	return false
}

// visibleOptionalStatuses reads the enabled optional built-ins from settings.
func visibleOptionalStatuses(settings []byte) map[string]bool {
	out := map[string]bool{}
	var blob map[string]json.RawMessage
	if json.Unmarshal(settings, &blob) != nil {
		return out
	}
	var list []string
	if json.Unmarshal(blob[projectStatusSettingsKey], &list) != nil {
		return out
	}
	for _, s := range list {
		if projectStatusOptional[s] {
			out[s] = true
		}
	}
	return out
}

func (h *Handler) projectStatusesResponse(r *http.Request, project db.Project, canManage bool) (ProjectStatusesResponse, error) {
	rows, err := h.Queries.ListProjectStatuses(r.Context(), project.ID)
	if err != nil {
		return ProjectStatusesResponse{}, err
	}
	enabled := visibleOptionalStatuses(project.Settings)
	resp := ProjectStatusesResponse{
		Builtin:   make([]ProjectBuiltinStatusResponse, 0, len(projectStatusBuiltins)),
		Custom:    make([]ProjectStatusResponse, 0, len(rows)),
		CanManage: canManage,
	}
	for _, s := range projectStatusBuiltins {
		resp.Builtin = append(resp.Builtin, ProjectBuiltinStatusResponse{
			Status:   s,
			Visible:  !projectStatusOptional[s] || enabled[s],
			Optional: projectStatusOptional[s],
		})
	}
	for _, row := range rows {
		resp.Custom = append(resp.Custom, projectStatusToResponse(row))
	}
	return resp, nil
}

func (h *Handler) publishProjectStatusesChanged(r *http.Request, project db.Project) {
	wsID := uuidToString(project.WorkspaceID)
	actorType, actorID := h.resolveActor(r, requestUserID(r), wsID)
	h.publish(protocol.EventProjectStatusesChanged, wsID, actorType, actorID, map[string]any{
		"project_id": uuidToString(project.ID),
	})
}

// ListProjectStatuses — any workspace member.
func (h *Handler) ListProjectStatuses(w http.ResponseWriter, r *http.Request) {
	project, wsID, ok := h.loadProjectForConfig(w, r)
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, wsID, "project not found")
	if !ok {
		return
	}
	resp, err := h.projectStatusesResponse(r, project, roleAllowed(member.Role, "owner", "admin"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list project statuses")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

type createProjectStatusRequest struct {
	Name       string `json:"name"`
	BaseStatus string `json:"base_status"`
}

// CreateProjectStatus — owner/admin.
func (h *Handler) CreateProjectStatus(w http.ResponseWriter, r *http.Request) {
	project, wsID, ok := h.loadProjectForConfig(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceRole(w, r, wsID, "project not found", "owner", "admin"); !ok {
		return
	}
	var req createProjectStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > 40 {
		writeError(w, http.StatusBadRequest, "name must be 1-40 characters")
		return
	}
	if !isBuiltinIssueStatus(req.BaseStatus) {
		writeError(w, http.StatusBadRequest, "base_status must be one of backlog, todo, in_progress, in_review, done, blocked, cancelled")
		return
	}
	existing, err := h.Queries.ListProjectStatuses(r.Context(), project.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create project status")
		return
	}
	if len(existing) >= maxProjectStatuses {
		writeError(w, http.StatusBadRequest, "a project can have at most 30 custom statuses")
		return
	}
	created, err := h.Queries.CreateProjectStatus(r.Context(), db.CreateProjectStatusParams{
		WorkspaceID: project.WorkspaceID,
		ProjectID:   project.ID,
		Name:        name,
		BaseStatus:  req.BaseStatus,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "a status with this name already exists in the project")
			return
		}
		slog.Warn("create project status failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create project status")
		return
	}
	h.publishProjectStatusesChanged(r, project)
	writeJSON(w, http.StatusCreated, projectStatusToResponse(created))
}

type updateProjectStatusRequest struct {
	Name     *string  `json:"name"`
	Position *float64 `json:"position"`
}

// loadProjectStatus resolves {statusId} within the project. Writes 404 on miss.
func (h *Handler) loadProjectStatus(w http.ResponseWriter, r *http.Request, project db.Project) (db.ProjectStatus, bool) {
	sid, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "statusId"), "status id")
	if !ok {
		return db.ProjectStatus{}, false
	}
	st, err := h.Queries.GetProjectStatusInWorkspace(r.Context(), db.GetProjectStatusInWorkspaceParams{
		ID:          sid,
		WorkspaceID: project.WorkspaceID,
	})
	if err != nil || st.ProjectID != project.ID {
		writeError(w, http.StatusNotFound, "status not found")
		return db.ProjectStatus{}, false
	}
	return st, true
}

// UpdateProjectStatus renames or reorders a custom status — owner/admin. The
// base status is fixed at creation: changing it would silently move issues
// between stages without the agent/QA side effects a real status change has.
func (h *Handler) UpdateProjectStatus(w http.ResponseWriter, r *http.Request) {
	project, wsID, ok := h.loadProjectForConfig(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceRole(w, r, wsID, "project not found", "owner", "admin"); !ok {
		return
	}
	st, ok := h.loadProjectStatus(w, r, project)
	if !ok {
		return
	}
	var req updateProjectStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	params := db.UpdateProjectStatusParams{ID: st.ID, WorkspaceID: st.WorkspaceID}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len([]rune(name)) > 40 {
			writeError(w, http.StatusBadRequest, "name must be 1-40 characters")
			return
		}
		params.Name = pgtype.Text{String: name, Valid: true}
	}
	if req.Position != nil {
		params.Position = pgtype.Float8{Float64: *req.Position, Valid: true}
	}
	updated, err := h.Queries.UpdateProjectStatus(r.Context(), params)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "a status with this name already exists in the project")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update project status")
		return
	}
	h.publishProjectStatusesChanged(r, project)
	writeJSON(w, http.StatusOK, projectStatusToResponse(updated))
}

// DeleteProjectStatus — owner/admin. Issues in the status fall back to its
// base status (their status column already holds it; the FK nulls
// custom_status_id), so nothing about their workflow changes.
func (h *Handler) DeleteProjectStatus(w http.ResponseWriter, r *http.Request) {
	project, wsID, ok := h.loadProjectForConfig(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceRole(w, r, wsID, "project not found", "owner", "admin"); !ok {
		return
	}
	st, ok := h.loadProjectStatus(w, r, project)
	if !ok {
		return
	}
	if err := h.Queries.DeleteProjectStatus(r.Context(), db.DeleteProjectStatusParams{
		ID:          st.ID,
		WorkspaceID: st.WorkspaceID,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete project status")
		return
	}
	h.publishProjectStatusesChanged(r, project)
	w.WriteHeader(http.StatusNoContent)
}

type setProjectStatusVisibilityRequest struct {
	Status  string `json:"status"`
	Visible bool   `json:"visible"`
}

// SetProjectStatusVisibility shows or hides an optional built-in (blocked,
// cancelled) on the project — owner/admin. Issues already in it keep it.
func (h *Handler) SetProjectStatusVisibility(w http.ResponseWriter, r *http.Request) {
	project, wsID, ok := h.loadProjectForConfig(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceRole(w, r, wsID, "project not found", "owner", "admin"); !ok {
		return
	}
	var req setProjectStatusVisibilityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !projectStatusOptional[req.Status] {
		writeError(w, http.StatusBadRequest, "only blocked and cancelled can be shown or hidden")
		return
	}
	enabled := visibleOptionalStatuses(project.Settings)
	if req.Visible {
		enabled[req.Status] = true
	} else {
		delete(enabled, req.Status)
	}
	list := make([]string, 0, len(enabled))
	for _, s := range projectStatusBuiltins {
		if enabled[s] {
			list = append(list, s)
		}
	}
	value, _ := json.Marshal(list)
	updated, err := h.Queries.SetProjectSettingKey(r.Context(), db.SetProjectSettingKeyParams{
		ID:          project.ID,
		WorkspaceID: project.WorkspaceID,
		Key:         projectStatusSettingsKey,
		Value:       value,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save project statuses")
		return
	}
	h.publishProjectStatusesChanged(r, updated)
	resp, err := h.projectStatusesResponse(r, updated, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list project statuses")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// resolveIssueCustomStatus validates a requested custom status for an issue
// that will live in projectID. Returns the status row, or writes a 400.
func (h *Handler) resolveIssueCustomStatus(w http.ResponseWriter, r *http.Request, workspaceID, projectID pgtype.UUID, raw string) (db.ProjectStatus, bool) {
	sid, ok := parseUUIDOrBadRequest(w, raw, "custom_status_id")
	if !ok {
		return db.ProjectStatus{}, false
	}
	st, err := h.Queries.GetProjectStatusInWorkspace(r.Context(), db.GetProjectStatusInWorkspaceParams{
		ID:          sid,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("resolve custom status failed", "error", err)
		}
		writeError(w, http.StatusBadRequest, "custom_status_id does not refer to a status in this workspace")
		return db.ProjectStatus{}, false
	}
	if !projectID.Valid || st.ProjectID != projectID {
		writeError(w, http.StatusBadRequest, "custom_status_id belongs to a different project than the issue")
		return db.ProjectStatus{}, false
	}
	return st, true
}
