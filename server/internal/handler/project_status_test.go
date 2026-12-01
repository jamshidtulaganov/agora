package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func newProjectForStatusTest(t *testing.T, title string) string {
	t.Helper()
	var projectID string
	if err := testPool.QueryRow(context.Background(),
		`INSERT INTO project (workspace_id, title) VALUES ($1, $2) RETURNING id`,
		testWorkspaceID, title).Scan(&projectID); err != nil {
		t.Fatalf("create project: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM project WHERE id = $1`, projectID) })
	return projectID
}

func projectStatusRequest(method, projectID, suffix, userID string, body any, statusID ...string) *http.Request {
	req := newRequest(method, "/api/projects/"+projectID+"/statuses"+suffix+"?workspace_id="+testWorkspaceID, body)
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	if len(statusID) > 0 {
		return withURLParams(req, "id", projectID, "statusId", statusID[0])
	}
	return withURLParam(req, "id", projectID)
}

func createCustomStatus(t *testing.T, projectID, name, base string) ProjectStatusResponse {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.CreateProjectStatus(w, projectStatusRequest("POST", projectID, "", "", map[string]any{"name": name, "base_status": base}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create status %q: %d %s", name, w.Code, w.Body.String())
	}
	var st ProjectStatusResponse
	json.NewDecoder(w.Body).Decode(&st)
	return st
}

func listProjectStatuses(t *testing.T, projectID, userID string) ProjectStatusesResponse {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.ListProjectStatuses(w, projectStatusRequest("GET", projectID, "", userID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list statuses: %d %s", w.Code, w.Body.String())
	}
	var resp ProjectStatusesResponse
	json.NewDecoder(w.Body).Decode(&resp)
	return resp
}

func TestProjectStatuses_ManageAndPermissions(t *testing.T) {
	projectID := newProjectForStatusTest(t, "Status test project")
	member := createCoAssigneeTestMember(t, "Status Member", "status-member@agora.test")

	// Defaults: five visible built-ins, Blocked/Cancelled hidden, no custom.
	resp := listProjectStatuses(t, projectID, "")
	visible := map[string]bool{}
	for _, b := range resp.Builtin {
		visible[b.Status] = b.Visible
	}
	for _, s := range []string{"backlog", "todo", "in_progress", "in_review", "done"} {
		if !visible[s] {
			t.Fatalf("built-in %s should be visible by default", s)
		}
	}
	if visible["blocked"] || visible["cancelled"] {
		t.Fatalf("blocked/cancelled should be hidden by default: %+v", resp.Builtin)
	}
	if len(resp.Custom) != 0 || !resp.CanManage {
		t.Fatalf("owner: expected no custom statuses and can_manage, got %+v", resp)
	}

	// A plain member can read but not manage.
	if got := listProjectStatuses(t, projectID, member); got.CanManage {
		t.Fatal("plain member should not be able to manage statuses")
	}
	w := httptest.NewRecorder()
	testHandler.CreateProjectStatus(w, projectStatusRequest("POST", projectID, "", member, map[string]any{"name": "Nope", "base_status": "todo"}))
	if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
		t.Fatalf("member create: expected 403/404, got %d", w.Code)
	}

	// Owner creates; duplicates (case-insensitive) and bad input are refused.
	waiting := createCustomStatus(t, projectID, "Waiting for client", "in_progress")
	w = httptest.NewRecorder()
	testHandler.CreateProjectStatus(w, projectStatusRequest("POST", projectID, "", "", map[string]any{"name": "waiting FOR client ", "base_status": "todo"}))
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate name: expected 409, got %d", w.Code)
	}
	for _, bad := range []map[string]any{{"name": "", "base_status": "todo"}, {"name": "X", "base_status": "nope"}} {
		w = httptest.NewRecorder()
		testHandler.CreateProjectStatus(w, projectStatusRequest("POST", projectID, "", "", bad))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad input %v: expected 400, got %d", bad, w.Code)
		}
	}

	// Rename.
	w = httptest.NewRecorder()
	testHandler.UpdateProjectStatus(w, projectStatusRequest("PATCH", projectID, "/"+waiting.ID, "", map[string]any{"name": "Waiting on client"}, waiting.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}

	// Show Blocked.
	w = httptest.NewRecorder()
	testHandler.SetProjectStatusVisibility(w, projectStatusRequest("PUT", projectID, "/visibility", "", map[string]any{"status": "blocked", "visible": true}))
	if w.Code != http.StatusOK {
		t.Fatalf("visibility: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	testHandler.SetProjectStatusVisibility(w, projectStatusRequest("PUT", projectID, "/visibility", "", map[string]any{"status": "done", "visible": false}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("hiding a core built-in: expected 400, got %d", w.Code)
	}
	resp = listProjectStatuses(t, projectID, "")
	for _, b := range resp.Builtin {
		if b.Status == "blocked" && !b.Visible {
			t.Fatal("blocked should now be visible")
		}
	}
	if len(resp.Custom) != 1 || resp.Custom[0].Name != "Waiting on client" || resp.Custom[0].BaseStatus != "in_progress" {
		t.Fatalf("custom statuses = %+v", resp.Custom)
	}

	// Delete.
	w = httptest.NewRecorder()
	testHandler.DeleteProjectStatus(w, projectStatusRequest("DELETE", projectID, "/"+waiting.ID, "", nil, waiting.ID))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if got := listProjectStatuses(t, projectID, ""); len(got.Custom) != 0 {
		t.Fatalf("after delete: %+v", got.Custom)
	}
}

func issueCustomStatus(t *testing.T, issueID string) (status string, custom *string) {
	t.Helper()
	if err := testPool.QueryRow(context.Background(),
		`SELECT status, custom_status_id::text FROM issue WHERE id = $1`, issueID).Scan(&status, &custom); err != nil {
		t.Fatalf("read issue: %v", err)
	}
	return status, custom
}

func TestIssueCustomStatus_UpdateCreateAndGuard(t *testing.T) {
	projectID := newProjectForStatusTest(t, "Custom status issues")
	otherProject := newProjectForStatusTest(t, "Other project")
	waiting := createCustomStatus(t, projectID, "Waiting for client", "in_progress")
	approval := createCustomStatus(t, projectID, "Client approval", "in_review")
	foreign := createCustomStatus(t, otherProject, "Elsewhere", "todo")

	// Create directly in a custom status: status becomes its base.
	w := httptest.NewRecorder()
	testHandler.CreateIssue(w, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "Custom status create", "project_id": projectID, "custom_status_id": waiting.ID,
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created IssueResponse
	json.NewDecoder(w.Body).Decode(&created)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID) })
	if created.Status != "in_progress" || created.CustomStatusID == nil || *created.CustomStatusID != waiting.ID {
		t.Fatalf("created status=%s custom=%v", created.Status, created.CustomStatusID)
	}

	// A status from another project, or a conflicting explicit status, is refused.
	for _, body := range []map[string]any{
		{"custom_status_id": foreign.ID},
		{"custom_status_id": approval.ID, "status": "done"},
	} {
		w, _ = updateIssueForTest(t, created.ID, body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("update %v: expected 400, got %d: %s", body, w.Code, w.Body.String())
		}
	}

	// Move to another custom status: base follows.
	w, updated := updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": approval.ID})
	if w.Code != http.StatusOK || updated.Status != "in_review" || updated.CustomStatusID == nil || *updated.CustomStatusID != approval.ID {
		t.Fatalf("move to approval: %d status=%s custom=%v", w.Code, updated.Status, updated.CustomStatusID)
	}

	// Writing the same base status keeps the custom status; an unrelated
	// update keeps it too.
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"status": "in_review", "priority": "high"})
	if w.Code != http.StatusOK || updated.CustomStatusID == nil {
		t.Fatalf("same-base write dropped the custom status: %d %v", w.Code, updated.CustomStatusID)
	}

	// Any path that moves the status off the base drops it — including raw
	// writes that bypass the handler (agents, QA, Bitrix use their own queries).
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status = 'done' WHERE id = $1`, created.ID); err != nil {
		t.Fatalf("raw status write: %v", err)
	}
	if status, custom := issueCustomStatus(t, created.ID); status != "done" || custom != nil {
		t.Fatalf("raw status change kept custom status: status=%s custom=%v", status, custom)
	}

	// Explicit null clears; moving the issue to another project clears.
	updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": waiting.ID})
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": nil})
	if w.Code != http.StatusOK || updated.CustomStatusID != nil || updated.Status != "in_progress" {
		t.Fatalf("clear: %d status=%s custom=%v", w.Code, updated.Status, updated.CustomStatusID)
	}
	updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": waiting.ID})
	w, updated = updateIssueForTest(t, created.ID, map[string]any{"project_id": otherProject})
	if w.Code != http.StatusOK || updated.CustomStatusID != nil {
		t.Fatalf("project move kept custom status: %d %v", w.Code, updated.CustomStatusID)
	}

	// Deleting a custom status drops issues back to its base.
	updateIssueForTest(t, created.ID, map[string]any{"project_id": projectID})
	updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": approval.ID})
	w = httptest.NewRecorder()
	testHandler.DeleteProjectStatus(w, projectStatusRequest("DELETE", projectID, "/"+approval.ID, "", nil, approval.ID))
	if status, custom := issueCustomStatus(t, created.ID); status != "in_review" || custom != nil {
		t.Fatalf("after deleting the status: status=%s custom=%v", status, custom)
	}

	// List responses carry the field.
	updateIssueForTest(t, created.ID, map[string]any{"custom_status_id": waiting.ID})
	w = httptest.NewRecorder()
	testHandler.ListIssues(w, newRequest("GET", "/api/issues?workspace_id="+testWorkspaceID+"&project_id="+projectID, nil))
	var list struct {
		Issues []IssueResponse `json:"issues"`
	}
	json.NewDecoder(w.Body).Decode(&list)
	found := false
	for _, is := range list.Issues {
		if is.ID == created.ID {
			found = is.CustomStatusID != nil && *is.CustomStatusID == waiting.ID
		}
	}
	if !found {
		t.Fatal("list response missing custom_status_id")
	}
}

func projectSettings(t *testing.T, projectID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := testPool.QueryRow(context.Background(), `SELECT settings FROM project WHERE id = $1`, projectID).Scan(&raw); err != nil {
		t.Fatalf("read settings: %v", err)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// The general project update replaces the settings blob for any member; the
// owner/admin-only keys must survive it unchanged (they have their own
// endpoints), while ordinary keys still update.
func TestUpdateProject_ProtectsOwnerOnlySettings(t *testing.T) {
	projectID := newProjectForStatusTest(t, "Protected settings")
	member := createCoAssigneeTestMember(t, "Settings Member", "settings-member@agora.test")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE project SET settings = '{"visible_optional_statuses":["blocked"],"config":{"AGORA_QA_GATE_ENFORCED":"true"},"sprint_mode":false}' WHERE id = $1`,
		projectID); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	for _, who := range []string{member, ""} { // a plain member, then the owner
		w := httptest.NewRecorder()
		req := newRequest("PUT", "/api/projects/"+projectID+"?workspace_id="+testWorkspaceID, map[string]any{
			"settings": map[string]any{
				"visible_optional_statuses": []string{"blocked", "cancelled"},
				"sprint_mode":               true,
			},
		})
		if who != "" {
			req.Header.Set("X-User-ID", who)
		}
		testHandler.UpdateProject(w, withURLParam(req, "id", projectID))
		if w.Code != http.StatusOK {
			t.Fatalf("update as %q: %d %s", who, w.Code, w.Body.String())
		}
		got := projectSettings(t, projectID)
		vis, _ := got["visible_optional_statuses"].([]any)
		if len(vis) != 1 || vis[0] != "blocked" {
			t.Fatalf("update as %q changed visible_optional_statuses: %v", who, got["visible_optional_statuses"])
		}
		cfg, _ := got["config"].(map[string]any)
		if cfg["AGORA_QA_GATE_ENFORCED"] != "true" {
			t.Fatalf("update as %q dropped config: %v", who, got["config"])
		}
		if got["sprint_mode"] != true {
			t.Fatalf("ordinary setting not applied: %v", got["sprint_mode"])
		}
	}
}

// Two admins toggling different optional statuses at the same time must
// both land — the toggle is one atomic UPDATE, not read-modify-write.
func TestSetProjectStatusVisibility_ConcurrentTogglesBothLand(t *testing.T) {
	projectID := newProjectForStatusTest(t, "Concurrent toggles")
	for round := 0; round < 10; round++ {
		if _, err := testPool.Exec(context.Background(),
			`UPDATE project SET settings = '{}' WHERE id = $1`, projectID); err != nil {
			t.Fatalf("reset: %v", err)
		}
		var wg sync.WaitGroup
		for _, status := range []string{"blocked", "cancelled"} {
			wg.Add(1)
			go func(status string) {
				defer wg.Done()
				w := httptest.NewRecorder()
				testHandler.SetProjectStatusVisibility(w, projectStatusRequest("PUT", projectID, "/visibility", "",
					map[string]any{"status": status, "visible": true}))
				if w.Code != http.StatusOK {
					t.Errorf("toggle %s: %d %s", status, w.Code, w.Body.String())
				}
			}(status)
		}
		wg.Wait()
		vis, _ := projectSettings(t, projectID)["visible_optional_statuses"].([]any)
		if len(vis) != 2 {
			t.Fatalf("round %d: a concurrent toggle was lost: %v", round, vis)
		}
	}

	// Hiding one keeps the other.
	w := httptest.NewRecorder()
	testHandler.SetProjectStatusVisibility(w, projectStatusRequest("PUT", projectID, "/visibility", "",
		map[string]any{"status": "blocked", "visible": false}))
	vis, _ := projectSettings(t, projectID)["visible_optional_statuses"].([]any)
	if w.Code != http.StatusOK || len(vis) != 1 || vis[0] != "cancelled" {
		t.Fatalf("hide blocked: %d %v", w.Code, vis)
	}
}
