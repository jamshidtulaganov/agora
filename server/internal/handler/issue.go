package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jamshidtulaganov/agora/server/internal/assistant"
	"github.com/jamshidtulaganov/agora/server/internal/issueguard"
	"github.com/jamshidtulaganov/agora/server/internal/logger"
	"github.com/jamshidtulaganov/agora/server/internal/middleware"
	"github.com/jamshidtulaganov/agora/server/internal/service"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	"github.com/jamshidtulaganov/agora/server/pkg/agent"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// IssueResponse is the JSON response for an issue.
type IssueResponse struct {
	ID            string  `json:"id"`
	WorkspaceID   string  `json:"workspace_id"`
	Number        int32   `json:"number"`
	Identifier    string  `json:"identifier"`
	Title         string  `json:"title"`
	Description   *string `json:"description"`
	Status        string  `json:"status"`
	Priority      string  `json:"priority"`
	AssigneeType  *string `json:"assignee_type"`
	AssigneeID    *string `json:"assignee_id"`
	CreatorType   string  `json:"creator_type"`
	CreatorID     string  `json:"creator_id"`
	ParentIssueID *string `json:"parent_issue_id"`
	ProjectID     *string `json:"project_id"`
	Position      float64 `json:"position"`
	StartDate     *string `json:"start_date"`
	DueDate       *string `json:"due_date"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	// Metadata is the per-issue KV map (see issue_metadata.go). Always emitted
	// (empty object when unset) so frontend code can `issue.metadata[key]`
	// without nil-guarding the parent field.
	Metadata    map[string]any          `json:"metadata"`
	Reactions   []IssueReactionResponse `json:"reactions,omitempty"`
	Attachments []AttachmentResponse    `json:"attachments,omitempty"`
	// Labels are bulk-attached by list/detail endpoints so the client can render
	// chips without an N+1 round-trip per row. Pointer + omitempty so paths that
	// don't load labels (e.g. UpdateIssue, batch UpdateIssues, the issue:updated
	// WS broadcast) emit no `labels` field at all — the client merge then
	// preserves whatever labels are already in cache. nil pointer = "field
	// absent, do not touch"; non-nil (incl. empty slice) = authoritative list.
	Labels *[]LabelResponse `json:"labels,omitempty"`
	// SprintID is the id of the sprint this issue belongs to (or nil when it
	// belongs to none). Bulk-attached by the same list/detail endpoints that
	// attach labels so the client can filter/group by sprint without an N+1.
	// Nullable; omitempty keeps it absent on write/broadcast paths that don't
	// load it, so the client cache isn't clobbered.
	SprintID *string `json:"sprint_id,omitempty"`
	// OrchestratorAgentID is the agent that OWNS this issue's pipeline — the
	// squad lead, or the solo agent itself (see orchestratorForIssue). Every
	// agent-run task has one (mandatory attach). DETAIL-ONLY: attached by
	// GetIssue, never by list endpoints (resolving it per-row would N+1), so it
	// is absent (omitempty) on list/broadcast paths — the client renders
	// "Orchestrated by X" only on the issue it opened.
	OrchestratorAgentID *string `json:"orchestrator_agent_id,omitempty"`
	// AdditionalAssigneeIDs are the member user ids that share this issue with
	// the primary assignee (issue_assignee). Same nil-pointer contract as
	// Labels: absent = "not loaded on this path, keep the cached value";
	// non-nil (incl. empty) = authoritative.
	AdditionalAssigneeIDs *[]string `json:"additional_assignee_ids,omitempty"`
	// CustomStatusID is the project's custom status the issue is in (see
	// project_status), or null. When set, Status holds its base status, which
	// is what agents, QA and automations act on. Always emitted: every issue
	// read path selects the column, so null is authoritative ("no custom
	// status") rather than "not loaded".
	CustomStatusID *string `json:"custom_status_id"`
}

func issueToResponse(i db.Issue, issuePrefix string) IssueResponse {
	identifier := issuePrefix + "-" + strconv.Itoa(int(i.Number))
	return IssueResponse{
		ID:             uuidToString(i.ID),
		WorkspaceID:    uuidToString(i.WorkspaceID),
		Number:         i.Number,
		Identifier:     identifier,
		Title:          i.Title,
		Description:    textToPtr(i.Description),
		Status:         i.Status,
		Priority:       i.Priority,
		AssigneeType:   textToPtr(i.AssigneeType),
		AssigneeID:     uuidToPtr(i.AssigneeID),
		CreatorType:    i.CreatorType,
		CreatorID:      uuidToString(i.CreatorID),
		ParentIssueID:  uuidToPtr(i.ParentIssueID),
		ProjectID:      uuidToPtr(i.ProjectID),
		Position:       i.Position,
		StartDate:      dateToPtr(i.StartDate),
		DueDate:        dateToPtr(i.DueDate),
		CreatedAt:      timestampToString(i.CreatedAt),
		UpdatedAt:      timestampToString(i.UpdatedAt),
		Metadata:       parseIssueMetadata(i.Metadata),
		CustomStatusID: uuidToPtr(i.CustomStatusID),
	}
}

// issueListRowToResponse converts a list-query row (no description) to an IssueResponse.
func issueListRowToResponse(i db.ListIssuesRow, issuePrefix string) IssueResponse {
	identifier := issuePrefix + "-" + strconv.Itoa(int(i.Number))
	return IssueResponse{
		ID:             uuidToString(i.ID),
		WorkspaceID:    uuidToString(i.WorkspaceID),
		Number:         i.Number,
		Identifier:     identifier,
		Title:          i.Title,
		Description:    textToPtr(i.Description),
		Status:         i.Status,
		Priority:       i.Priority,
		AssigneeType:   textToPtr(i.AssigneeType),
		AssigneeID:     uuidToPtr(i.AssigneeID),
		CreatorType:    i.CreatorType,
		CreatorID:      uuidToString(i.CreatorID),
		ParentIssueID:  uuidToPtr(i.ParentIssueID),
		ProjectID:      uuidToPtr(i.ProjectID),
		Position:       i.Position,
		StartDate:      dateToPtr(i.StartDate),
		DueDate:        dateToPtr(i.DueDate),
		CreatedAt:      timestampToString(i.CreatedAt),
		UpdatedAt:      timestampToString(i.UpdatedAt),
		Metadata:       parseIssueMetadata(i.Metadata),
		CustomStatusID: uuidToPtr(i.CustomStatusID),
	}
}

// labelsByIssue bulk-loads labels for the given issue IDs and returns a map
// keyed by issue UUID string. On error or empty input, returns an empty map —
// label rendering is non-critical and we'd rather serve issues without labels
// than fail the whole list call.
func (h *Handler) labelsByIssue(ctx context.Context, wsUUID pgtype.UUID, issueIDs []pgtype.UUID) map[string][]LabelResponse {
	out := map[string][]LabelResponse{}
	if len(issueIDs) == 0 {
		return out
	}
	rows, err := h.Queries.ListLabelsForIssues(ctx, db.ListLabelsForIssuesParams{
		IssueIds:    issueIDs,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		slog.Warn("ListLabelsForIssues failed", "error", err)
		return out
	}
	for _, r := range rows {
		issueID := uuidToString(r.IssueID)
		out[issueID] = append(out[issueID], LabelResponse{
			ID:          uuidToString(r.ID),
			WorkspaceID: uuidToString(r.WorkspaceID),
			Name:        r.Name,
			Color:       r.Color,
			CreatedAt:   timestampToString(r.CreatedAt),
			UpdatedAt:   timestampToString(r.UpdatedAt),
		})
	}
	return out
}

// sprintIdsByIssue bulk-loads the sprint id for the given issue IDs and returns
// a map keyed by issue UUID string. Mirrors labelsByIssue: on error or empty
// input it returns an empty map — sprint membership is non-critical, we'd
// rather serve issues without it than fail the whole list call. issue_to_sprint
// is keyed by issue_id (PK), so each issue maps to at most one sprint id.
func (h *Handler) sprintIdsByIssue(ctx context.Context, issueIDs []pgtype.UUID) map[string]string {
	out := map[string]string{}
	if len(issueIDs) == 0 {
		return out
	}
	rows, err := h.Queries.ListSprintIdsForIssues(ctx, issueIDs)
	if err != nil {
		slog.Warn("ListSprintIdsForIssues failed", "error", err)
		return out
	}
	for _, r := range rows {
		out[uuidToString(r.IssueID)] = uuidToString(r.SprintID)
	}
	return out
}

func openIssueRowToResponse(i db.ListOpenIssuesRow, issuePrefix string) IssueResponse {
	identifier := issuePrefix + "-" + strconv.Itoa(int(i.Number))
	return IssueResponse{
		ID:             uuidToString(i.ID),
		WorkspaceID:    uuidToString(i.WorkspaceID),
		Number:         i.Number,
		Identifier:     identifier,
		Title:          i.Title,
		Description:    textToPtr(i.Description),
		Status:         i.Status,
		Priority:       i.Priority,
		AssigneeType:   textToPtr(i.AssigneeType),
		AssigneeID:     uuidToPtr(i.AssigneeID),
		CreatorType:    i.CreatorType,
		CreatorID:      uuidToString(i.CreatorID),
		ParentIssueID:  uuidToPtr(i.ParentIssueID),
		ProjectID:      uuidToPtr(i.ProjectID),
		Position:       i.Position,
		StartDate:      dateToPtr(i.StartDate),
		DueDate:        dateToPtr(i.DueDate),
		CreatedAt:      timestampToString(i.CreatedAt),
		UpdatedAt:      timestampToString(i.UpdatedAt),
		Metadata:       parseIssueMetadata(i.Metadata),
		CustomStatusID: uuidToPtr(i.CustomStatusID),
	}
}

type IssueAssigneeGroupResponse struct {
	ID           string          `json:"id"`
	AssigneeType *string         `json:"assignee_type"`
	AssigneeID   *string         `json:"assignee_id"`
	Issues       []IssueResponse `json:"issues"`
	Total        int64           `json:"total"`
}

type GroupedIssuesResponse struct {
	Groups []IssueAssigneeGroupResponse `json:"groups"`
}

type groupedIssueRow struct {
	db.ListIssuesRow
	GroupTotal int64
}

func assigneeGroupID(assigneeType pgtype.Text, assigneeID pgtype.UUID) string {
	if assigneeType.Valid && assigneeID.Valid {
		return "assignee:" + assigneeType.String + ":" + uuidToString(assigneeID)
	}
	return "assignee:unassigned"
}

// SearchIssueResponse extends IssueResponse with search metadata.
type SearchIssueResponse struct {
	IssueResponse
	MatchSource               string  `json:"match_source"`
	MatchedSnippet            *string `json:"matched_snippet,omitempty"`
	MatchedDescriptionSnippet *string `json:"matched_description_snippet,omitempty"`
	MatchedCommentSnippet     *string `json:"matched_comment_snippet,omitempty"`
}

// extractSnippet extracts a snippet of text around the first occurrence of query.
// Returns up to ~120 runes centered on the match. Uses rune-based slicing to
// avoid splitting multi-byte UTF-8 characters (important for CJK content).
// For multi-word queries, tries phrase match first; if not found, locates the
// earliest occurring individual term and centers the snippet around it.
func extractSnippet(content, query string) string {
	runes := []rune(content)
	lowerRunes := []rune(strings.ToLower(content))
	queryRunes := []rune(strings.ToLower(query))

	idx := findRuneSubstring(lowerRunes, queryRunes)

	// If phrase not found, try individual terms for multi-word queries.
	matchLen := len(queryRunes)
	if idx < 0 {
		terms := strings.Fields(strings.ToLower(query))
		if len(terms) > 1 {
			earliest := -1
			earliestLen := 0
			for _, term := range terms {
				termRunes := []rune(term)
				pos := findRuneSubstring(lowerRunes, termRunes)
				if pos >= 0 && (earliest < 0 || pos < earliest) {
					earliest = pos
					earliestLen = len(termRunes)
				}
			}
			if earliest >= 0 {
				idx = earliest
				matchLen = earliestLen
			}
		}
	}

	if idx < 0 {
		if len(runes) > 120 {
			return string(runes[:120]) + "..."
		}
		return content
	}
	start := idx - 40
	if start < 0 {
		start = 0
	}
	end := idx + matchLen + 80
	if end > len(runes) {
		end = len(runes)
	}
	snippet := string(runes[start:end])
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(runes) {
		snippet = snippet + "..."
	}
	return snippet
}

// findRuneSubstring returns the index of needle in haystack, or -1 if not found.
func findRuneSubstring(haystack, needle []rune) int {
	if len(needle) == 0 || len(haystack) < len(needle) {
		return -1
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// descriptionContains checks if the description text contains the search phrase or all terms.
func descriptionContains(desc pgtype.Text, phrase string, terms []string) bool {
	if !desc.Valid || desc.String == "" {
		return false
	}
	lower := strings.ToLower(desc.String)
	if strings.Contains(lower, strings.ToLower(phrase)) {
		return true
	}
	if len(terms) > 1 {
		for _, t := range terms {
			if !strings.Contains(lower, strings.ToLower(t)) {
				return false
			}
		}
		return true
	}
	return false
}

// escapeLike escapes LIKE special characters (%, _, \) in user input.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// splitSearchTerms splits a query into individual search terms, filtering empty strings.
func splitSearchTerms(q string) []string {
	fields := strings.FieldsFunc(q, func(r rune) bool {
		return unicode.IsSpace(r)
	})
	terms := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			terms = append(terms, f)
		}
	}
	return terms
}

// identifierNumberRe matches patterns like "MUL-123" or "ABC-45".
var identifierNumberRe = regexp.MustCompile(`(?i)^[a-z]+-(\d+)$`)

// parseQueryNumber extracts an issue number from the query if it looks like
// an identifier (e.g. "MUL-123") or a bare number (e.g. "123").
func parseQueryNumber(q string) (int, bool) {
	q = strings.TrimSpace(q)
	// Check for identifier pattern like "MUL-123"
	if m := identifierNumberRe.FindStringSubmatch(q); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n, true
		}
	}
	// Check for bare number
	if n, err := strconv.Atoi(q); err == nil && n > 0 {
		return n, true
	}
	return 0, false
}

// searchResult holds a raw row from the dynamic search query.
type searchResult struct {
	issue                 db.Issue
	totalCount            int64
	matchSource           string
	matchedCommentContent string
}

// buildSearchQuery builds a dynamic SQL query for issue search.
// It uses LOWER(column) LIKE for case-insensitive matching compatible with pg_bigm 1.2 GIN indexes.
// Search patterns are lowercased in Go to avoid redundant LOWER() on the pattern side in SQL.
// LIKE patterns are pre-built in Go (e.g. "%html%") so pg_bigm can extract bigrams from a single parameter value.
func buildSearchQuery(phrase string, terms []string, queryNum int, hasNum bool, includeClosed bool, restrictUser pgtype.UUID) (string, []any) {
	// Lowercase in Go so SQL only needs LOWER() on the column side.
	phrase = strings.ToLower(phrase)
	for i, t := range terms {
		terms[i] = strings.ToLower(t)
	}

	// Parameter index tracker
	argIdx := 1
	args := []any{}
	nextArg := func(val any) string {
		args = append(args, val)
		s := fmt.Sprintf("$%d", argIdx)
		argIdx++
		return s
	}

	escapedPhrase := escapeLike(phrase)
	// $1: exact phrase (for exact title match)
	phraseParam := nextArg(escapedPhrase)
	// $2: "%phrase%" (contains pattern — pre-built for pg_bigm index usage)
	phraseContainsParam := nextArg("%" + escapedPhrase + "%")
	// $3: "phrase%" (starts-with pattern)
	phraseStartsWithParam := nextArg(escapedPhrase + "%")

	wsParam := nextArg(nil) // $4 — workspace_id, will be filled by caller position

	// Build per-term LIKE conditions only for multi-word search.
	var termContainsParams []string
	if len(terms) > 1 {
		for _, t := range terms {
			et := escapeLike(t)
			termContainsParams = append(termContainsParams, nextArg("%"+et+"%"))
		}
	}

	// --- WHERE clause ---
	var whereParts []string

	// Full phrase match: title, description, or comment
	phraseMatch := fmt.Sprintf(
		"(LOWER(i.title) LIKE %s OR LOWER(COALESCE(i.description, '')) LIKE %s OR EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = i.id AND LOWER(c.content) LIKE %s))",
		phraseContainsParam, phraseContainsParam, phraseContainsParam,
	)
	whereParts = append(whereParts, phraseMatch)

	// Multi-word AND match (each term must appear somewhere)
	if len(termContainsParams) > 1 {
		var termConditions []string
		for _, tp := range termContainsParams {
			termConditions = append(termConditions, fmt.Sprintf(
				"(LOWER(i.title) LIKE %s OR LOWER(COALESCE(i.description, '')) LIKE %s OR EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = i.id AND LOWER(c.content) LIKE %s))",
				tp, tp, tp,
			))
		}
		whereParts = append(whereParts, "("+strings.Join(termConditions, " AND ")+")")
	}

	// Number match
	numParam := ""
	if hasNum {
		numParam = nextArg(queryNum)
		whereParts = append(whereParts, fmt.Sprintf("i.number = %s", numParam))
	}

	whereClause := "(" + strings.Join(whereParts, " OR ") + ")"

	if !includeClosed {
		whereClause += " AND i.status NOT IN ('done', 'cancelled')"
	}

	// Restricted visibility (non-owner): only the caller's own issues. The arg is
	// reserved here — before limit/offset — so it doesn't disturb the positional
	// fills the caller does for $4 (workspace) and the trailing limit/offset.
	if restrictUser.Valid {
		restrictParam := nextArg(restrictUser)
		whereClause += " AND " + issueOwnershipClause(restrictParam, wsParam)
	}

	// --- ORDER BY clause ---
	// Build ranking CASE with fine-grained tiers.
	var rankCases []string

	// Tier 0: Identifier exact match
	if hasNum {
		rankCases = append(rankCases, fmt.Sprintf("WHEN i.number = %s THEN 0", numParam))
	}

	// Tier 1: Exact title match
	rankCases = append(rankCases, fmt.Sprintf("WHEN LOWER(i.title) = %s THEN 1", phraseParam))

	// Tier 2: Title starts with phrase
	rankCases = append(rankCases, fmt.Sprintf("WHEN LOWER(i.title) LIKE %s THEN 2", phraseStartsWithParam))

	// Tier 3: Title contains phrase
	rankCases = append(rankCases, fmt.Sprintf("WHEN LOWER(i.title) LIKE %s THEN 3", phraseContainsParam))

	// Tier 4: Title matches all words (multi-word only)
	if len(termContainsParams) > 1 {
		var titleTerms []string
		for _, tp := range termContainsParams {
			titleTerms = append(titleTerms, fmt.Sprintf("LOWER(i.title) LIKE %s", tp))
		}
		rankCases = append(rankCases, fmt.Sprintf("WHEN (%s) THEN 4", strings.Join(titleTerms, " AND ")))
	}

	// Tier 5: Description contains phrase
	rankCases = append(rankCases, fmt.Sprintf("WHEN LOWER(COALESCE(i.description, '')) LIKE %s THEN 5", phraseContainsParam))

	// Tier 6: Description matches all words (multi-word only)
	if len(termContainsParams) > 1 {
		var descTerms []string
		for _, tp := range termContainsParams {
			descTerms = append(descTerms, fmt.Sprintf("LOWER(COALESCE(i.description, '')) LIKE %s", tp))
		}
		rankCases = append(rankCases, fmt.Sprintf("WHEN (%s) THEN 6", strings.Join(descTerms, " AND ")))
	}

	// Tier 7: Comment contains phrase
	rankCases = append(rankCases, fmt.Sprintf("WHEN EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = i.id AND LOWER(c.content) LIKE %s) THEN 7", phraseContainsParam))

	// Tier 8: Comment matches all words (multi-word only)
	if len(termContainsParams) > 1 {
		var commentTerms []string
		for _, tp := range termContainsParams {
			commentTerms = append(commentTerms, fmt.Sprintf("LOWER(c.content) LIKE %s", tp))
		}
		rankCases = append(rankCases, fmt.Sprintf("WHEN EXISTS (SELECT 1 FROM comment c WHERE c.issue_id = i.id AND (%s)) THEN 8", strings.Join(commentTerms, " AND ")))
	}

	rankExpr := "CASE " + strings.Join(rankCases, " ") + " ELSE 9 END"

	// Status priority: active issues first
	statusRank := `CASE i.status
		WHEN 'in_progress' THEN 0
		WHEN 'in_review' THEN 1
		WHEN 'todo' THEN 2
		WHEN 'blocked' THEN 3
		WHEN 'backlog' THEN 4
		WHEN 'done' THEN 5
		WHEN 'cancelled' THEN 6
		ELSE 7
	END`

	// --- match_source expression ---
	matchSourceExpr := fmt.Sprintf(`CASE
		WHEN LOWER(i.title) LIKE %s THEN 'title'
		WHEN LOWER(COALESCE(i.description, '')) LIKE %s THEN 'description'
		ELSE 'comment'
	END`, phraseContainsParam, phraseContainsParam)

	// For multi-word: also check if all terms match in title/description
	if len(termContainsParams) > 1 {
		var titleTerms []string
		var descTerms []string
		for _, tp := range termContainsParams {
			titleTerms = append(titleTerms, fmt.Sprintf("LOWER(i.title) LIKE %s", tp))
			descTerms = append(descTerms, fmt.Sprintf("LOWER(COALESCE(i.description, '')) LIKE %s", tp))
		}
		matchSourceExpr = fmt.Sprintf(`CASE
			WHEN LOWER(i.title) LIKE %s THEN 'title'
			WHEN (%s) THEN 'title'
			WHEN LOWER(COALESCE(i.description, '')) LIKE %s THEN 'description'
			WHEN (%s) THEN 'description'
			ELSE 'comment'
		END`,
			phraseContainsParam, strings.Join(titleTerms, " AND "),
			phraseContainsParam, strings.Join(descTerms, " AND "),
		)
	}

	// --- matched_comment_content subquery ---
	// Always return matching comment content regardless of match_source,
	// so frontend can display comment snippet alongside title/description matches.
	commentSubquery := fmt.Sprintf(`COALESCE(
		(SELECT c.content FROM comment c
		 WHERE c.issue_id = i.id AND LOWER(c.content) LIKE %s
		 ORDER BY c.created_at DESC LIMIT 1),
		''
	)`, phraseContainsParam)

	if len(termContainsParams) > 1 {
		var commentTerms []string
		for _, tp := range termContainsParams {
			commentTerms = append(commentTerms, fmt.Sprintf("LOWER(c.content) LIKE %s", tp))
		}
		commentSubquery = fmt.Sprintf(`COALESCE(
			(SELECT c.content FROM comment c
			 WHERE c.issue_id = i.id AND (LOWER(c.content) LIKE %s OR (%s))
			 ORDER BY c.created_at DESC LIMIT 1),
			''
		)`, phraseContainsParam, strings.Join(commentTerms, " AND "))
	}

	limitParam := nextArg(nil)  // placeholder
	offsetParam := nextArg(nil) // placeholder

	query := fmt.Sprintf(`SELECT i.id, i.workspace_id, i.title, i.description, i.status, i.priority,
		i.assignee_type, i.assignee_id, i.creator_type, i.creator_id,
		i.parent_issue_id, i.acceptance_criteria, i.context_refs, i.position,
		i.start_date, i.due_date, i.created_at, i.updated_at, i.number, i.project_id, i.custom_status_id,
		COUNT(*) OVER() AS total_count,
		%s AS match_source,
		%s AS matched_comment_content
	FROM issue i
	WHERE i.workspace_id = %s AND %s
	ORDER BY %s, %s, i.updated_at DESC
	LIMIT %s OFFSET %s`,
		matchSourceExpr,
		commentSubquery,
		wsParam,
		whereClause,
		rankExpr,
		statusRank,
		limitParam,
		offsetParam,
	)

	return query, args
}

func (h *Handler) SearchIssues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := h.resolveWorkspaceID(r)

	q := r.URL.Query().Get("q")
	if q == "" {
		writeError(w, http.StatusBadRequest, "q parameter is required")
		return
	}

	limit := 20
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 50 {
		limit = 50
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if v, err := strconv.Atoi(o); err == nil && v >= 0 {
			offset = v
		}
	}

	includeClosed := r.URL.Query().Get("include_closed") == "true"

	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	terms := splitSearchTerms(q)
	queryNum, hasNum := parseQueryNumber(q)

	sqlQuery, args := buildSearchQuery(q, terms, queryNum, hasNum, includeClosed, h.issueVisibilityRestriction(r))
	// Fill placeholder args: $4 = workspace_id, last two = limit, offset
	args[3] = wsUUID
	args[len(args)-2] = limit
	args[len(args)-1] = offset

	rows, err := h.DB.Query(ctx, sqlQuery, args...)
	if err != nil {
		slog.Warn("search issues failed", "error", err, "workspace_id", workspaceID, "query", q)
		writeError(w, http.StatusInternalServerError, "failed to search issues")
		return
	}
	defer rows.Close()

	var results []searchResult
	for rows.Next() {
		var sr searchResult
		if err := rows.Scan(
			&sr.issue.ID,
			&sr.issue.WorkspaceID,
			&sr.issue.Title,
			&sr.issue.Description,
			&sr.issue.Status,
			&sr.issue.Priority,
			&sr.issue.AssigneeType,
			&sr.issue.AssigneeID,
			&sr.issue.CreatorType,
			&sr.issue.CreatorID,
			&sr.issue.ParentIssueID,
			&sr.issue.AcceptanceCriteria,
			&sr.issue.ContextRefs,
			&sr.issue.Position,
			&sr.issue.StartDate,
			&sr.issue.DueDate,
			&sr.issue.CreatedAt,
			&sr.issue.UpdatedAt,
			&sr.issue.Number,
			&sr.issue.ProjectID,
			&sr.issue.CustomStatusID,
			&sr.totalCount,
			&sr.matchSource,
			&sr.matchedCommentContent,
		); err != nil {
			slog.Warn("search issues scan failed", "error", err)
			writeError(w, http.StatusInternalServerError, "failed to search issues")
			return
		}
		results = append(results, sr)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("search issues rows error", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to search issues")
		return
	}

	var total int64
	if len(results) > 0 {
		total = results[0].totalCount
	}

	prefix := h.getIssuePrefix(ctx, wsUUID)
	resp := make([]SearchIssueResponse, len(results))
	for i, sr := range results {
		sir := SearchIssueResponse{
			IssueResponse: issueToResponse(sr.issue, prefix),
			MatchSource:   sr.matchSource,
		}
		// Always populate comment snippet when a matching comment exists
		if sr.matchedCommentContent != "" {
			snippet := extractSnippet(sr.matchedCommentContent, q)
			sir.MatchedCommentSnippet = &snippet
			// Keep backward compat: also set MatchedSnippet for comment-source matches
			if sr.matchSource == "comment" {
				sir.MatchedSnippet = &snippet
			}
		}
		// Populate description snippet when description matches
		if sr.matchSource == "description" || descriptionContains(sr.issue.Description, q, terms) {
			if sr.issue.Description.Valid && sr.issue.Description.String != "" {
				snippet := extractSnippet(sr.issue.Description.String, q)
				sir.MatchedDescriptionSnippet = &snippet
			}
		}
		resp[i] = sir
	}

	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, map[string]any{
		"issues": resp,
		"total":  total,
	})
}

// issueVisibilityRestriction returns the user id that an issue list must be
// scoped to when the caller is NOT a workspace owner. Owners see every issue in
// the workspace; everyone else (admin or member) sees only issues that are
// theirs — created by them, assigned to them directly, to an agent they own, or
// to a squad they (or an agent they own) belong to / lead. The returned UUID feeds the
// restrict_to_user narg; an unset UUID (Valid=false) disables the gate.
//
// Fail-CLOSED: only a confirmed `owner` role gets an unrestricted view. A member
// lookup error, or any non-owner role, returns the caller's id so a leak can't
// slip through on an unexpected error path.
func (h *Handler) issueVisibilityRestriction(r *http.Request) pgtype.UUID {
	// Agent / daemon / runtime actors (task-token, cloud-PAT) authenticate as
	// their owner's user id but must see every issue they operate on — they run
	// work across the whole workspace, not just their owner's slice. X-Actor-Source
	// is server-set only (the auth middleware strips any client-supplied value),
	// so its presence authoritatively marks a non-human actor: never restrict them.
	// The gate is for genuine human member sessions (session JWT / member token),
	// which carry no X-Actor-Source.
	if r.Header.Get("X-Actor-Source") != "" {
		return pgtype.UUID{}
	}
	userID := requestUserID(r)
	wsID := h.resolveWorkspaceID(r)
	if userID == "" || wsID == "" {
		return pgtype.UUID{}
	}
	uid, err := util.ParseUUID(userID)
	if err != nil {
		return pgtype.UUID{}
	}
	wsUUID, werr := util.ParseUUID(wsID)
	if werr != nil {
		return uid // can't confirm owner → restrict
	}
	member, merr := h.Queries.GetMemberByUserAndWorkspace(r.Context(), db.GetMemberByUserAndWorkspaceParams{
		UserID:      uid,
		WorkspaceID: wsUUID,
	})
	if merr == nil && member.Role == "owner" {
		return pgtype.UUID{} // owner → unrestricted
	}
	return uid // admin / member / lookup error → restricted to their own issues
}

// issueOwnershipClause returns a dynamic-SQL WHERE fragment (an AND-gate) that
// keeps only issues owned by the user bound to `ref` (a $N placeholder already
// registered in the caller's args): created by them, assigned to them directly
// (member), to an agent they own, or to a squad they (or an agent they own)
// belong to / lead.
// `wsRef` is the placeholder holding the workspace id ("$1" for the list/board
// builders, "$4" for search). Shared by the paged list, the grouped board, and
// search so the non-owner visibility gate is identical everywhere.
func issueOwnershipClause(ref, wsRef string) string {
	return fmt.Sprintf(`(
    (i.creator_type = 'member' AND i.creator_id = %[1]s::uuid)
    OR (i.assignee_type = 'member' AND i.assignee_id = %[1]s::uuid)
    OR EXISTS (SELECT 1 FROM issue_assignee ia WHERE ia.issue_id = i.id AND ia.user_id = %[1]s::uuid)
    OR (i.assignee_type = 'agent' AND i.assignee_id IN (
          SELECT a.id FROM agent a WHERE a.workspace_id = %[2]s AND a.owner_id = %[1]s::uuid))
    OR (i.assignee_type = 'squad' AND i.assignee_id IN (
          SELECT sm.squad_id FROM squad_member sm JOIN squad s ON s.id = sm.squad_id
           WHERE s.workspace_id = %[2]s AND sm.member_type = 'member' AND sm.member_id = %[1]s::uuid
          UNION SELECT s.id FROM squad s JOIN agent a ON a.id = s.leader_id
           WHERE s.workspace_id = %[2]s AND a.owner_id = %[1]s::uuid
          UNION SELECT sm.squad_id FROM squad_member sm JOIN squad s ON s.id = sm.squad_id
            JOIN agent a ON a.id = sm.member_id
           WHERE s.workspace_id = %[2]s AND sm.member_type = 'agent' AND a.owner_id = %[1]s::uuid)))`, ref, wsRef)
}

// issueAssigneeMatchClause matches issues assigned to the user bound to `ref`
// (a $N placeholder): either as the primary assignee or as an additional
// member assignee (issue_assignee). Every "assigned to X" filter goes through
// here so co-assigned issues show up wherever the primary would.
func issueAssigneeMatchClause(ref string) string {
	return fmt.Sprintf(
		"(i.assignee_id = %[1]s::uuid OR EXISTS (SELECT 1 FROM issue_assignee ia WHERE ia.issue_id = i.id AND ia.user_id = %[1]s::uuid))",
		ref)
}

// issueAssigneeAnyClause is issueAssigneeMatchClause for a uuid[] placeholder.
func issueAssigneeAnyClause(ref string) string {
	return fmt.Sprintf(
		"(i.assignee_id = ANY(%[1]s::uuid[]) OR EXISTS (SELECT 1 FROM issue_assignee ia WHERE ia.issue_id = i.id AND ia.user_id = ANY(%[1]s::uuid[])))",
		ref)
}

// issueAccessDenied reports whether the requester is a restricted (non-owner)
// member who does NOT own this issue. It guards the single-issue reads
// (detail, children) that resolve through loadIssueForUser — which admits any
// workspace member — so a direct issue id can't bypass the visibility gate the
// list/board/search surfaces enforce. Fails CLOSED: a lookup error denies.
func (h *Handler) issueAccessDenied(r *http.Request, issue db.Issue) bool {
	return h.issueAccessDeniedFor(r.Context(), h.issueVisibilityRestriction(r), issue)
}

// issueAccessDeniedFor is issueAccessDenied with the restriction resolved
// once by the caller (batch paths check many issues for the same requester).
func (h *Handler) issueAccessDeniedFor(ctx context.Context, restrict pgtype.UUID, issue db.Issue) bool {
	if !restrict.Valid {
		return false // owner (or unresolved context that already denied elsewhere)
	}
	owned, err := h.Queries.IssueBelongsToUser(ctx, db.IssueBelongsToUserParams{
		IssueID:     issue.ID,
		WorkspaceID: issue.WorkspaceID,
		UserID:      restrict,
	})
	if err != nil {
		return true // fail closed
	}
	return !owned
}

func (h *Handler) ListIssues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}

	// Non-owners see only their own issues (set for both the open_only and the
	// paged path below). Unset for owners.
	restrictUser := h.issueVisibilityRestriction(r)

	// Parse optional filter params. Malformed UUIDs in filters return 400 —
	// silently coercing them to a zero UUID would mask a client bug and let
	// the query return an empty result set (or worse, match a NULL row).
	var priorityFilter pgtype.Text
	if p := r.URL.Query().Get("priority"); p != "" {
		priorityFilter = pgtype.Text{String: p, Valid: true}
	}
	var assigneeFilter pgtype.UUID
	if a := r.URL.Query().Get("assignee_id"); a != "" {
		id, ok := parseUUIDOrBadRequest(w, a, "assignee_id")
		if !ok {
			return
		}
		assigneeFilter = id
	}
	var assigneeIdsFilter []pgtype.UUID
	if ids := r.URL.Query().Get("assignee_ids"); ids != "" {
		for _, raw := range strings.Split(ids, ",") {
			if s := strings.TrimSpace(raw); s != "" {
				id, ok := parseUUIDOrBadRequest(w, s, "assignee_ids")
				if !ok {
					return
				}
				assigneeIdsFilter = append(assigneeIdsFilter, id)
			}
		}
	}
	var creatorFilter pgtype.UUID
	if c := r.URL.Query().Get("creator_id"); c != "" {
		id, ok := parseUUIDOrBadRequest(w, c, "creator_id")
		if !ok {
			return
		}
		creatorFilter = id
	}
	var projectFilter pgtype.UUID
	if p := r.URL.Query().Get("project_id"); p != "" {
		id, ok := parseUUIDOrBadRequest(w, p, "project_id")
		if !ok {
			return
		}
		projectFilter = id
	}
	// involves_user_id widens the assignee filter to surface issues where the
	// user is the indirect assignee (their owned agent, or a squad they belong
	// to / lead / have an agent inside). Direct member-assignment is excluded
	// by design — that is the meaning of `assignee_id` (tab 1), and tab 3 must
	// be disjoint from tab 1.
	var involvesUserFilter pgtype.UUID
	if u := r.URL.Query().Get("involves_user_id"); u != "" {
		id, ok := parseUUIDOrBadRequest(w, u, "involves_user_id")
		if !ok {
			return
		}
		involvesUserFilter = id
	}

	metadataFilter, ok := parseMetadataFilterParam(w, r.URL.Query().Get("metadata"))
	if !ok {
		return
	}

	// open_only=true returns all non-done/cancelled issues (no limit).
	if r.URL.Query().Get("open_only") == "true" {
		issues, err := h.Queries.ListOpenIssues(ctx, db.ListOpenIssuesParams{
			WorkspaceID:    wsUUID,
			Priority:       priorityFilter,
			AssigneeID:     assigneeFilter,
			AssigneeIds:    assigneeIdsFilter,
			CreatorID:      creatorFilter,
			ProjectID:      projectFilter,
			InvolvesUserID: involvesUserFilter,
			MetadataFilter: metadataFilter,
			RestrictToUser: restrictUser,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list issues")
			return
		}

		prefix := h.getIssuePrefix(ctx, wsUUID)
		ids := make([]pgtype.UUID, len(issues))
		for i, issue := range issues {
			ids[i] = issue.ID
		}
		labelsMap := h.labelsByIssue(ctx, wsUUID, ids)
		sprintMap := h.sprintIdsByIssue(ctx, ids)
		assigneesMap := h.additionalAssigneesByIssue(ctx, ids)
		resp := make([]IssueResponse, len(issues))
		for i, issue := range issues {
			resp[i] = openIssueRowToResponse(issue, prefix)
			labels := labelsMap[resp[i].ID]
			if labels == nil {
				labels = []LabelResponse{}
			}
			resp[i].Labels = &labels
			if sid, ok := sprintMap[resp[i].ID]; ok {
				resp[i].SprintID = &sid
			}
			attachAdditionalAssignees(&resp[i], assigneesMap)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"issues": resp,
			"total":  len(resp),
		})
		return
	}

	limit := 100
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	// 500, not 100: the QA cockpit + Bugs lens are queue views that request
	// up to a few hundred in_review issues; the old clamp silently dropped
	// the tail with no "showing X of N" indicator (audit P0 truncation).
	if limit > 500 {
		limit = 500
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if v, err := strconv.Atoi(o); err == nil && v >= 0 {
			offset = v
		}
	}

	var statusFilter pgtype.Text
	if s := r.URL.Query().Get("status"); s != "" {
		statusFilter = pgtype.Text{String: s, Valid: true}
	}

	// scheduled=true restricts the result to issues that have at least one of
	// start_date / due_date set. Used by the Project Gantt view, which only
	// renders schedulable rows and shouldn't pay for the full project list.
	var scheduledFilter pgtype.Bool
	if r.URL.Query().Get("scheduled") == "true" {
		scheduledFilter = pgtype.Bool{Bool: true, Valid: true}
	}

	// Parse sort and direction params for dynamic ORDER BY.
	// Manual sort (position) is always ASC — direction is ignored because
	// the user defines order through drag-and-drop, reversing it has no
	// product meaning.
	sortCol := "position"
	if s := r.URL.Query().Get("sort"); s != "" {
		switch s {
		case "position", "title", "created_at", "start_date", "due_date":
			sortCol = s
		case "priority":
			sortCol = "CASE i.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END"
		default:
			writeError(w, http.StatusBadRequest, "invalid sort value")
			return
		}
	}
	sortDir := "ASC"
	if sortCol != "position" {
		if d := r.URL.Query().Get("direction"); d != "" {
			switch strings.ToLower(d) {
			case "asc":
				sortDir = "ASC"
			case "desc":
				sortDir = "DESC"
			default:
				writeError(w, http.StatusBadRequest, "invalid direction value")
				return
			}
		}
	}

	// Build dynamic SQL — same approach as ListGroupedIssues.
	where := []string{"i.workspace_id = $1"}
	args := []any{wsUUID}
	addArg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	if statusFilter.Valid {
		where = append(where, fmt.Sprintf("i.status = %s", addArg(statusFilter.String)))
	}
	if priorityFilter.Valid {
		where = append(where, fmt.Sprintf("i.priority = %s", addArg(priorityFilter.String)))
	}
	if assigneeFilter.Valid {
		where = append(where, issueAssigneeMatchClause(addArg(assigneeFilter)))
	}
	if len(assigneeIdsFilter) > 0 {
		where = append(where, issueAssigneeAnyClause(addArg(assigneeIdsFilter)))
	}
	if creatorFilter.Valid {
		where = append(where, fmt.Sprintf("i.creator_id = %s::uuid", addArg(creatorFilter)))
	}
	if projectFilter.Valid {
		where = append(where, fmt.Sprintf("i.project_id = %s::uuid", addArg(projectFilter)))
	}
	if scheduledFilter.Valid {
		where = append(where, "(i.start_date IS NOT NULL OR i.due_date IS NOT NULL)")
	}
	if metadataFilter != nil {
		where = append(where, fmt.Sprintf("i.metadata @> %s::jsonb", addArg(string(metadataFilter))))
	}
	if involvesUserFilter.Valid {
		ref := addArg(involvesUserFilter)
		where = append(where, fmt.Sprintf(`(
    (i.assignee_type = 'agent' AND i.assignee_id IN (
       SELECT a.id FROM agent a
        WHERE a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
    ))
    OR (i.assignee_type = 'squad' AND i.assignee_id IN (
       SELECT sm.squad_id
         FROM squad_member sm
         JOIN squad s ON s.id = sm.squad_id
        WHERE s.workspace_id = $1
          AND sm.member_type = 'member'
          AND sm.member_id   = %[1]s::uuid
       UNION
       SELECT s.id
         FROM squad s
         JOIN agent a ON a.id = s.leader_id
        WHERE s.workspace_id = $1
          AND a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
       UNION
       SELECT sm.squad_id
         FROM squad_member sm
         JOIN squad s ON s.id = sm.squad_id
         JOIN agent a ON a.id = sm.member_id
        WHERE s.workspace_id = $1
          AND sm.member_type = 'agent'
          AND a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
    ))
)`, ref))
	}
	// Restricted visibility: a non-owner sees ONLY their own issues.
	if restrictUser.Valid {
		where = append(where, issueOwnershipClause(addArg(restrictUser), "$1"))
	}

	whereSql := strings.Join(where, " AND ")

	// Build ORDER BY clause.
	orderBy := sortCol
	if !strings.HasPrefix(sortCol, "CASE") {
		orderBy = "i." + sortCol
	}
	orderBy += " " + sortDir
	if sortCol == "start_date" || sortCol == "due_date" {
		orderBy += " NULLS LAST"
	}
	orderBy += ", i.created_at DESC"

	offsetRef := addArg(int64(offset))
	limitRef := addArg(int64(limit))

	query := fmt.Sprintf(`SELECT i.id, i.workspace_id, i.title, i.description, i.status, i.priority,
       i.assignee_type, i.assignee_id, i.creator_type, i.creator_id,
       i.parent_issue_id, i.position, i.start_date, i.due_date, i.created_at, i.updated_at, i.number, i.project_id, i.metadata, i.custom_status_id
FROM issue i
WHERE %s
ORDER BY %s
LIMIT %s OFFSET %s`, whereSql, orderBy, limitRef, offsetRef)

	rows, err := h.DB.Query(ctx, query, args...)
	if err != nil {
		slog.Warn("ListIssues query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list issues")
		return
	}
	defer rows.Close()

	var issues []db.ListIssuesRow
	for rows.Next() {
		var row db.ListIssuesRow
		if err := rows.Scan(
			&row.ID,
			&row.WorkspaceID,
			&row.Title,
			&row.Description,
			&row.Status,
			&row.Priority,
			&row.AssigneeType,
			&row.AssigneeID,
			&row.CreatorType,
			&row.CreatorID,
			&row.ParentIssueID,
			&row.Position,
			&row.StartDate,
			&row.DueDate,
			&row.CreatedAt,
			&row.UpdatedAt,
			&row.Number,
			&row.ProjectID,
			&row.Metadata,
			&row.CustomStatusID,
		); err != nil {
			slog.Warn("ListIssues scan failed", "error", err)
			writeError(w, http.StatusInternalServerError, "failed to list issues")
			return
		}
		issues = append(issues, row)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("ListIssues rows failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list issues")
		return
	}

	// Get the true total count for pagination awareness.
	countQuery := fmt.Sprintf(`SELECT COUNT(*) FROM issue i WHERE %s`, whereSql)
	// Count query uses the same args minus the OFFSET and LIMIT params (last two added).
	countArgs := args[:len(args)-2]
	var total int64
	if err := h.DB.QueryRow(ctx, countQuery, countArgs...).Scan(&total); err != nil {
		total = int64(len(issues))
	}

	prefix := h.getIssuePrefix(ctx, wsUUID)
	ids := make([]pgtype.UUID, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	labelsMap := h.labelsByIssue(ctx, wsUUID, ids)
	sprintMap := h.sprintIdsByIssue(ctx, ids)
	assigneesMap := h.additionalAssigneesByIssue(ctx, ids)
	resp := make([]IssueResponse, len(issues))
	for i, issue := range issues {
		resp[i] = issueListRowToResponse(issue, prefix)
		labels := labelsMap[resp[i].ID]
		if labels == nil {
			labels = []LabelResponse{}
		}
		resp[i].Labels = &labels
		if sid, ok := sprintMap[resp[i].ID]; ok {
			resp[i].SprintID = &sid
		}
		attachAdditionalAssignees(&resp[i], assigneesMap)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"issues": resp,
		"total":  total,
	})
}

type issueActorFilter struct {
	actorType string
	actorID   pgtype.UUID
}

func splitCommaParam(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isIssueActorType(s string) bool {
	return s == "member" || s == "agent" || s == "squad"
}

func parseUUIDParamList(w http.ResponseWriter, raw, fieldName string) ([]pgtype.UUID, bool) {
	parts := splitCommaParam(raw)
	if len(parts) == 0 {
		return nil, true
	}
	ids := make([]pgtype.UUID, 0, len(parts))
	for _, part := range parts {
		id, ok := parseUUIDOrBadRequest(w, part, fieldName)
		if !ok {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

func parseActorFilterList(w http.ResponseWriter, raw, fieldName string) ([]issueActorFilter, bool) {
	parts := splitCommaParam(raw)
	if len(parts) == 0 {
		return nil, true
	}
	filters := make([]issueActorFilter, 0, len(parts))
	for _, part := range parts {
		pieces := strings.SplitN(part, ":", 2)
		if len(pieces) != 2 || !isIssueActorType(pieces[0]) || strings.TrimSpace(pieces[1]) == "" {
			writeError(w, http.StatusBadRequest, "invalid "+fieldName)
			return nil, false
		}
		id, ok := parseUUIDOrBadRequest(w, strings.TrimSpace(pieces[1]), fieldName)
		if !ok {
			return nil, false
		}
		filters = append(filters, issueActorFilter{
			actorType: pieces[0],
			actorID:   id,
		})
	}
	return filters, true
}

func (h *Handler) ListGroupedIssues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.DB == nil {
		writeError(w, http.StatusInternalServerError, "database is unavailable")
		return
	}

	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = "assignee"
	}
	if groupBy != "assignee" {
		writeError(w, http.StatusBadRequest, "unsupported group_by")
		return
	}

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}

	limit := 50
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	// 500, not 100: the QA cockpit + Bugs lens are queue views that request
	// up to a few hundred in_review issues; the old clamp silently dropped
	// the tail with no "showing X of N" indicator (audit P0 truncation).
	if limit > 500 {
		limit = 500
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if v, err := strconv.Atoi(o); err == nil && v > 0 {
			offset = v
		}
	}

	where := []string{"i.workspace_id = $1"}
	args := []any{wsUUID}
	addArg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	statuses := splitCommaParam(r.URL.Query().Get("statuses"))
	if len(statuses) == 0 {
		statuses = splitCommaParam(r.URL.Query().Get("status"))
	}
	if len(statuses) > 0 {
		where = append(where, fmt.Sprintf("i.status = ANY(%s::text[])", addArg(statuses)))
	}

	priorities := splitCommaParam(r.URL.Query().Get("priorities"))
	if len(priorities) == 0 {
		priorities = splitCommaParam(r.URL.Query().Get("priority"))
	}
	if len(priorities) > 0 {
		where = append(where, fmt.Sprintf("i.priority = ANY(%s::text[])", addArg(priorities)))
	}

	assigneeTypes := splitCommaParam(r.URL.Query().Get("assignee_types"))
	if len(assigneeTypes) > 0 {
		for _, assigneeType := range assigneeTypes {
			if !isIssueActorType(assigneeType) {
				writeError(w, http.StatusBadRequest, "invalid assignee_types")
				return
			}
		}
		where = append(where, fmt.Sprintf("i.assignee_type = ANY(%s::text[])", addArg(assigneeTypes)))
	}

	if raw := r.URL.Query().Get("assignee_id"); raw != "" {
		id, ok := parseUUIDOrBadRequest(w, raw, "assignee_id")
		if !ok {
			return
		}
		where = append(where, issueAssigneeMatchClause(addArg(id)))
	}
	if raw := r.URL.Query().Get("assignee_ids"); raw != "" {
		ids, ok := parseUUIDParamList(w, raw, "assignee_ids")
		if !ok {
			return
		}
		if len(ids) > 0 {
			where = append(where, issueAssigneeAnyClause(addArg(ids)))
		}
	}
	if raw := r.URL.Query().Get("creator_id"); raw != "" {
		id, ok := parseUUIDOrBadRequest(w, raw, "creator_id")
		if !ok {
			return
		}
		where = append(where, fmt.Sprintf("i.creator_id = %s::uuid", addArg(id)))
	}
	if raw := r.URL.Query().Get("project_id"); raw != "" {
		id, ok := parseUUIDOrBadRequest(w, raw, "project_id")
		if !ok {
			return
		}
		where = append(where, fmt.Sprintf("i.project_id = %s::uuid", addArg(id)))
	}
	if filter, ok := parseMetadataFilterParam(w, r.URL.Query().Get("metadata")); !ok {
		return
	} else if filter != nil {
		where = append(where, fmt.Sprintf("i.metadata @> %s::jsonb", addArg(string(filter))))
	}
	// Mirror the involves_user_id 4-branch UNION from sqlc's ListIssues /
	// ListOpenIssues / CountIssues. ListGroupedIssues is a hand-written dynamic
	// SQL builder that does not share parameters with sqlc, so the fragment is
	// re-implemented here in lock-step. Member-direct assignment is excluded by
	// design: that semantics belongs to tab 1 (`assignee_id`), and tab 3 must
	// stay disjoint from tab 1.
	if raw := r.URL.Query().Get("involves_user_id"); raw != "" {
		id, ok := parseUUIDOrBadRequest(w, raw, "involves_user_id")
		if !ok {
			return
		}
		ref := addArg(id)
		where = append(where, fmt.Sprintf(`(
    (i.assignee_type = 'agent' AND i.assignee_id IN (
       SELECT a.id FROM agent a
        WHERE a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
    ))
    OR (i.assignee_type = 'squad' AND i.assignee_id IN (
       SELECT sm.squad_id
         FROM squad_member sm
         JOIN squad s ON s.id = sm.squad_id
        WHERE s.workspace_id = $1
          AND sm.member_type = 'member'
          AND sm.member_id   = %[1]s::uuid
       UNION
       SELECT s.id
         FROM squad s
         JOIN agent a ON a.id = s.leader_id
        WHERE s.workspace_id = $1
          AND a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
       UNION
       SELECT sm.squad_id
         FROM squad_member sm
         JOIN squad s ON s.id = sm.squad_id
         JOIN agent a ON a.id = sm.member_id
        WHERE s.workspace_id = $1
          AND sm.member_type = 'agent'
          AND a.workspace_id = $1
          AND a.owner_id     = %[1]s::uuid
    ))
)`, ref))
	}
	// Restricted visibility (non-owner): only the caller's own issues.
	if restrictUser := h.issueVisibilityRestriction(r); restrictUser.Valid {
		where = append(where, issueOwnershipClause(addArg(restrictUser), "$1"))
	}

	assigneeFilters, ok := parseActorFilterList(w, r.URL.Query().Get("assignee_filters"), "assignee_filters")
	if !ok {
		return
	}
	includeNoAssignee := r.URL.Query().Get("include_no_assignee") == "true"
	if len(assigneeFilters) > 0 || includeNoAssignee {
		ors := make([]string, 0, len(assigneeFilters)+1)
		for _, filter := range assigneeFilters {
			if filter.actorType == "member" {
				// A member filter also matches issues the member co-owns as an
				// additional assignee (issue_assignee), not just the primary.
				ors = append(ors, issueAssigneeMatchClause(addArg(filter.actorID)))
				continue
			}
			ors = append(ors, fmt.Sprintf(
				"(i.assignee_type = %s::text AND i.assignee_id = %s::uuid)",
				addArg(filter.actorType),
				addArg(filter.actorID),
			))
		}
		if includeNoAssignee {
			ors = append(ors, "(i.assignee_type IS NULL AND i.assignee_id IS NULL)")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}

	creatorFilters, ok := parseActorFilterList(w, r.URL.Query().Get("creator_filters"), "creator_filters")
	if !ok {
		return
	}
	if len(creatorFilters) > 0 {
		ors := make([]string, 0, len(creatorFilters))
		for _, filter := range creatorFilters {
			ors = append(ors, fmt.Sprintf(
				"(i.creator_type = %s::text AND i.creator_id = %s::uuid)",
				addArg(filter.actorType),
				addArg(filter.actorID),
			))
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}

	projectIDs, ok := parseUUIDParamList(w, r.URL.Query().Get("project_ids"), "project_ids")
	if !ok {
		return
	}
	includeNoProject := r.URL.Query().Get("include_no_project") == "true"
	if len(projectIDs) > 0 || includeNoProject {
		ors := make([]string, 0, 2)
		if len(projectIDs) > 0 {
			ors = append(ors, fmt.Sprintf("i.project_id = ANY(%s::uuid[])", addArg(projectIDs)))
		}
		if includeNoProject {
			ors = append(ors, "i.project_id IS NULL")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}

	labelIDs, ok := parseUUIDParamList(w, r.URL.Query().Get("label_ids"), "label_ids")
	if !ok {
		return
	}
	if len(labelIDs) > 0 {
		where = append(where, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM issue_to_label itl WHERE itl.issue_id = i.id AND itl.label_id = ANY(%s::uuid[]))",
			addArg(labelIDs),
		))
	}

	if groupAssigneeType := r.URL.Query().Get("group_assignee_type"); groupAssigneeType != "" {
		if groupAssigneeType == "none" {
			where = append(where, "(i.assignee_type IS NULL AND i.assignee_id IS NULL)")
		} else {
			if !isIssueActorType(groupAssigneeType) {
				writeError(w, http.StatusBadRequest, "invalid group_assignee_type")
				return
			}
			rawID := r.URL.Query().Get("group_assignee_id")
			if rawID == "" {
				writeError(w, http.StatusBadRequest, "invalid group_assignee_id")
				return
			}
			assigneeID, ok := parseUUIDOrBadRequest(w, rawID, "group_assignee_id")
			if !ok {
				return
			}
			where = append(where, fmt.Sprintf(
				"(i.assignee_type = %s::text AND i.assignee_id = %s::uuid)",
				addArg(groupAssigneeType),
				addArg(assigneeID),
			))
		}
	}

	sortCol := "position"
	if s := r.URL.Query().Get("sort"); s != "" {
		switch s {
		case "position", "title", "created_at", "start_date", "due_date":
			sortCol = s
		case "priority":
			sortCol = "CASE i.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END"
		default:
			writeError(w, http.StatusBadRequest, "invalid sort value")
			return
		}
	}
	sortDir := "ASC"
	if sortCol != "position" {
		if d := r.URL.Query().Get("direction"); d != "" {
			switch strings.ToLower(d) {
			case "asc":
				sortDir = "ASC"
			case "desc":
				sortDir = "DESC"
			default:
				writeError(w, http.StatusBadRequest, "invalid direction value")
				return
			}
		}
	}

	intraGroupOrder := sortCol
	if !strings.HasPrefix(sortCol, "CASE") {
		intraGroupOrder = "i." + sortCol
	}
	intraGroupOrder += " " + sortDir
	if sortCol == "start_date" || sortCol == "due_date" {
		intraGroupOrder += " NULLS LAST"
	}
	intraGroupOrder += ", i.created_at DESC"

	offsetRef := addArg(int64(offset))
	limitRef := addArg(int64(limit))
	query := fmt.Sprintf(`
WITH ranked AS (
	SELECT
		i.id, i.workspace_id, i.title, i.description, i.status, i.priority,
		i.assignee_type, i.assignee_id, i.creator_type, i.creator_id,
		i.parent_issue_id, i.position, i.due_date, i.created_at, i.updated_at,
		i.number, i.project_id, i.metadata, i.custom_status_id,
		COUNT(*) OVER (PARTITION BY i.assignee_type, i.assignee_id) AS group_total,
		ROW_NUMBER() OVER (
			PARTITION BY i.assignee_type, i.assignee_id
			ORDER BY %s
		) AS rn
	FROM issue i
	WHERE %s
)
SELECT
	id, workspace_id, title, description, status, priority,
	assignee_type, assignee_id, creator_type, creator_id,
	parent_issue_id, position, due_date, created_at, updated_at,
	number, project_id, metadata, custom_status_id, group_total
FROM ranked
WHERE rn > %s AND rn <= %s + %s
ORDER BY
	CASE assignee_type
		WHEN 'member' THEN 0
		WHEN 'agent' THEN 1
		WHEN 'squad' THEN 2
		ELSE 3
	END,
	assignee_type NULLS LAST,
	assignee_id NULLS LAST,
	rn`, intraGroupOrder, strings.Join(where, " AND "), offsetRef, offsetRef, limitRef)

	rows, err := h.DB.Query(ctx, query, args...)
	if err != nil {
		slog.Warn("ListGroupedIssues query failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list grouped issues")
		return
	}
	defer rows.Close()

	groupedRows := []groupedIssueRow{}
	for rows.Next() {
		var row groupedIssueRow
		if err := rows.Scan(
			&row.ID,
			&row.WorkspaceID,
			&row.Title,
			&row.Description,
			&row.Status,
			&row.Priority,
			&row.AssigneeType,
			&row.AssigneeID,
			&row.CreatorType,
			&row.CreatorID,
			&row.ParentIssueID,
			&row.Position,
			&row.DueDate,
			&row.CreatedAt,
			&row.UpdatedAt,
			&row.Number,
			&row.ProjectID,
			&row.Metadata,
			&row.CustomStatusID,
			&row.GroupTotal,
		); err != nil {
			slog.Warn("ListGroupedIssues scan failed", "error", err)
			writeError(w, http.StatusInternalServerError, "failed to list grouped issues")
			return
		}
		groupedRows = append(groupedRows, row)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("ListGroupedIssues rows failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list grouped issues")
		return
	}

	ids := make([]pgtype.UUID, len(groupedRows))
	for i, row := range groupedRows {
		ids[i] = row.ID
	}
	labelsMap := h.labelsByIssue(ctx, wsUUID, ids)
	sprintMap := h.sprintIdsByIssue(ctx, ids)
	assigneesMap := h.additionalAssigneesByIssue(ctx, ids)
	prefix := h.getIssuePrefix(ctx, wsUUID)

	groups := []IssueAssigneeGroupResponse{}
	groupIndex := map[string]int{}
	for _, row := range groupedRows {
		groupID := assigneeGroupID(row.AssigneeType, row.AssigneeID)
		idx, exists := groupIndex[groupID]
		if !exists {
			idx = len(groups)
			groupIndex[groupID] = idx
			groups = append(groups, IssueAssigneeGroupResponse{
				ID:           groupID,
				AssigneeType: textToPtr(row.AssigneeType),
				AssigneeID:   uuidToPtr(row.AssigneeID),
				Issues:       []IssueResponse{},
				Total:        row.GroupTotal,
			})
		}

		issue := issueListRowToResponse(row.ListIssuesRow, prefix)
		labels := labelsMap[issue.ID]
		if labels == nil {
			labels = []LabelResponse{}
		}
		issue.Labels = &labels
		if sid, ok := sprintMap[issue.ID]; ok {
			issue.SprintID = &sid
		}
		attachAdditionalAssignees(&issue, assigneesMap)
		groups[idx].Issues = append(groups[idx].Issues, issue)
	}

	writeJSON(w, http.StatusOK, GroupedIssuesResponse{Groups: groups})
}

func (h *Handler) GetIssue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	issue, ok := h.loadIssueForUser(w, r, id)
	if !ok {
		return
	}
	prefix := h.getIssuePrefix(r.Context(), issue.WorkspaceID)
	resp := issueToResponse(issue, prefix)
	detailLabels := h.labelsByIssue(r.Context(), issue.WorkspaceID, []pgtype.UUID{issue.ID})[uuidToString(issue.ID)]
	if detailLabels == nil {
		detailLabels = []LabelResponse{}
	}
	resp.Labels = &detailLabels
	if sid, ok := h.sprintIdsByIssue(r.Context(), []pgtype.UUID{issue.ID})[uuidToString(issue.ID)]; ok {
		resp.SprintID = &sid
	}
	attachAdditionalAssignees(&resp, h.additionalAssigneesByIssue(r.Context(), []pgtype.UUID{issue.ID}))
	// The orchestrator that owns this task's pipeline (mandatory-attach). Detail
	// only — the client resolves the agent's name/avatar from its own cache, so
	// we emit just the id (like assignee_id).
	if orch, ok := h.orchestratorForIssue(r.Context(), issue); ok {
		oid := uuidToString(orch.ID)
		resp.OrchestratorAgentID = &oid
	}

	// Fetch issue reactions.
	reactions, err := h.Queries.ListIssueReactions(r.Context(), issue.ID)
	if err == nil && len(reactions) > 0 {
		resp.Reactions = make([]IssueReactionResponse, len(reactions))
		for i, rx := range reactions {
			resp.Reactions[i] = issueReactionToResponse(rx)
		}
	}

	// Fetch issue-level attachments.
	attachments, err := h.Queries.ListAttachmentsByIssue(r.Context(), db.ListAttachmentsByIssueParams{
		IssueID:     issue.ID,
		WorkspaceID: issue.WorkspaceID,
	})
	if err == nil && len(attachments) > 0 {
		resp.Attachments = make([]AttachmentResponse, len(attachments))
		for i, a := range attachments {
			resp.Attachments[i] = h.attachmentToResponse(a)
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) ListChildIssues(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	issue, ok := h.loadIssueForUser(w, r, id)
	if !ok {
		return
	}
	children, err := h.Queries.ListChildIssues(r.Context(), issue.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list child issues")
		return
	}
	prefix := h.getIssuePrefix(r.Context(), issue.WorkspaceID)
	resp := make([]IssueResponse, len(children))
	for i, child := range children {
		resp[i] = issueToResponse(child, prefix)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issues": resp,
	})
}

// Cap on the number of parents we'll fan-out children for in one request.
// Swimlane's visible-lane count is naturally bounded by what fits on screen
// (typically <= 50), but cap explicitly so a malicious caller can't ANY()
// across the whole workspace's issue set in a single round trip.
const listChildrenByParentsLimit = 200

// ListChildrenByParents returns the union of children for the
// provided parent ids. Replaces the N-call fan-out Swimlane would otherwise
// have to make on mount (one /issues/:id/children per visible parent lane).
//
// Workspace scope is enforced at the query level — any parent_id that doesn't
// belong to the caller's workspace simply yields zero children, so callers
// can't probe parents across workspace boundaries.
func (h *Handler) ListChildrenByParents(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}

	raw := r.URL.Query().Get("parent_ids")
	if raw == "" {
		// Empty input is a no-op response (not an error) — simplifies the
		// client which calls this unconditionally on Swimlane mount even
		// when there are zero visible parent lanes.
		writeJSON(w, http.StatusOK, map[string]any{"issues": []IssueResponse{}})
		return
	}

	parts := strings.Split(raw, ",")
	if len(parts) > listChildrenByParentsLimit {
		writeError(w, http.StatusBadRequest, "too many parent_ids")
		return
	}
	parentIDs := make([]pgtype.UUID, 0, len(parts))
	for _, s := range parts {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		id, ok := parseUUIDOrBadRequest(w, s, "parent_ids")
		if !ok {
			return
		}
		parentIDs = append(parentIDs, id)
	}
	if len(parentIDs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"issues": []IssueResponse{}})
		return
	}

	children, err := h.Queries.ListChildrenByParents(r.Context(), db.ListChildrenByParentsParams{
		WorkspaceID:    wsUUID,
		ParentIds:      parentIDs,
		RestrictToUser: h.issueVisibilityRestriction(r),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list child issues")
		return
	}
	prefix := h.getIssuePrefix(r.Context(), wsUUID)
	resp := make([]IssueResponse, len(children))
	for i, child := range children {
		resp[i] = issueToResponse(child, prefix)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issues": resp,
	})
}

func (h *Handler) ChildIssueProgress(w http.ResponseWriter, r *http.Request) {
	wsID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, wsID, "workspace_id")
	if !ok {
		return
	}

	rows, err := h.Queries.ChildIssueProgress(r.Context(), db.ChildIssueProgressParams{
		WorkspaceID:    wsUUID,
		RestrictToUser: h.issueVisibilityRestriction(r),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get child issue progress")
		return
	}

	type progressEntry struct {
		ParentIssueID string `json:"parent_issue_id"`
		Total         int64  `json:"total"`
		Done          int64  `json:"done"`
	}
	resp := make([]progressEntry, len(rows))
	for i, row := range rows {
		resp[i] = progressEntry{
			ParentIssueID: uuidToString(row.ParentIssueID),
			Total:         row.Total,
			Done:          row.Done,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"progress": resp,
	})
}

// QuickCreateIssueRequest is the body for POST /api/issues/quick-create. The
// user picks an actor (agent or squad) in the modal and types one line of
// natural language; the server validates the actor's reachability up front,
// queues a quick-create task, and returns 202 immediately. The agent
// translates the prompt into a `agora issue create` invocation in the
// background; success and failure both surface as inbox notifications to
// the requester.
//
// Exactly one of AgentID / SquadID is required. When SquadID is set, the
// task is enqueued against the squad's leader agent and the leader receives
// the same Operating Protocol briefing it would for an issue assigned to
// the squad, so it can choose to delegate to a squad member as usual.
//
// ProjectID is optional and lets the modal target a specific project so
// the agent's `agora issue create` invocation passes `--project <uuid>`
// instead of letting it default. The frontend remembers the user's last
// pick per workspace, so frequent users skip retyping "in project X".
//
// ParentIssueID is optional and is set by the "Add sub issue" entry point
// when the modal is opened from an existing issue. The agent passes it
// through as `--parent <uuid>` so the new issue is filed as a sub-issue,
// keeping the sub-issue intent of the entry point regardless of whether
// the user submits via manual or agent mode.
type QuickCreateIssueRequest struct {
	AgentID       string   `json:"agent_id,omitempty"`
	SquadID       string   `json:"squad_id,omitempty"`
	Prompt        string   `json:"prompt"`
	ProjectID     string   `json:"project_id,omitempty"`
	ParentIssueID string   `json:"parent_issue_id,omitempty"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
}

// QuickCreateIssueResponse echoes the queued task id so the frontend can
// correlate the eventual inbox item, even though completion is fully async.
type QuickCreateIssueResponse struct {
	TaskID string `json:"task_id"`
}

func (h *Handler) QuickCreateIssue(w http.ResponseWriter, r *http.Request) {
	var req QuickCreateIssueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}

	hasAgent := strings.TrimSpace(req.AgentID) != ""
	hasSquad := strings.TrimSpace(req.SquadID) != ""
	if hasAgent == hasSquad {
		writeError(w, http.StatusBadRequest, "exactly one of agent_id or squad_id is required")
		return
	}

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}

	requesterID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	requesterUUID, ok := parseUUIDOrBadRequest(w, requesterID, "requester_id")
	if !ok {
		return
	}

	// Resolve the actor to the agent that will actually run the task. For
	// agent picks that's the agent itself; for squad picks it's the squad's
	// leader agent. The leader receives a squad-leader briefing on dispatch
	// (see daemon.go), matching the behavior of an issue assigned to the
	// squad — picking a squad here is functionally "ask the squad leader to
	// create this issue, on behalf of the squad".
	var agentUUID pgtype.UUID
	var squadUUID pgtype.UUID
	if hasSquad {
		var ok bool
		squadUUID, ok = parseUUIDOrBadRequest(w, req.SquadID, "squad_id")
		if !ok {
			return
		}
		squad, err := h.Queries.GetSquadInWorkspace(r.Context(), db.GetSquadInWorkspaceParams{
			ID:          squadUUID,
			WorkspaceID: wsUUID,
		})
		if err != nil {
			writeError(w, http.StatusNotFound, "squad not found")
			return
		}
		if squad.ArchivedAt.Valid {
			writeError(w, http.StatusBadRequest, "squad is archived")
			return
		}
		agentUUID = squad.LeaderID
	} else {
		var ok bool
		agentUUID, ok = parseUUIDOrBadRequest(w, req.AgentID, "agent_id")
		if !ok {
			return
		}
	}

	// Reuse the same workspace-membership / archived / private-agent
	// ownership rules as `validateAssigneePair` so a user can't POST a
	// private agent_id they shouldn't be able to dispatch (the frontend
	// filters them out, but the handler is the trust boundary). Squad
	// picks reach this with the resolved leader agent; the same rules
	// apply — a private leader behind a squad the user can't reach
	// should still be rejected.
	if status, msg := h.validateAssigneePair(
		r.Context(), r, workspaceID,
		pgtype.Text{String: "agent", Valid: true},
		agentUUID,
	); status != 0 {
		writeError(w, status, msg)
		return
	}

	// Re-load the agent for the runtime liveness check below. Safe by
	// construction: validateAssigneePair just confirmed it exists in this
	// workspace and the caller has visibility.
	agent, err := h.Queries.GetAgentInWorkspace(r.Context(), db.GetAgentInWorkspaceParams{
		ID:          agentUUID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if !agent.RuntimeID.Valid {
		writeAgentUnavailable(w, "agent has no runtime")
		return
	}
	if !h.isRuntimeOnline(r.Context(), agent.RuntimeID) {
		writeAgentUnavailable(w, "agent's runtime is offline")
		return
	}

	// Daemon CLI version gate. The agent-side prompt + create-flow rely on
	// behaviors introduced in MinQuickCreateCLIVersion (URL attachment
	// handling, quick-create attachment binding, no-retry on partial failure).
	// Older daemons either double-create issues on partial CLI failures, drop
	// attachment bindings, or mishandle pasted screenshot URLs; fail closed
	// before enqueuing rather than surface the breakage as an inbox failure
	// twenty seconds later. Dev-built
	// daemons (git-describe shape) are exempted inside CheckMinCLIVersion
	// so `make daemon` works without weakening staging or production.
	if status, payload := h.checkQuickCreateDaemonVersion(r.Context(), agent.RuntimeID); status != 0 {
		writeJSON(w, status, payload)
		return
	}

	attachmentIDs, ok := parseUUIDSliceOrBadRequest(w, req.AttachmentIDs, "attachment_ids")
	if !ok {
		return
	}

	// Optional project_id — validate it belongs to the same workspace before
	// pinning the task to it. The handler is the trust boundary; the frontend
	// already only shows projects from the active workspace, but we re-check
	// here so a forged request can't smuggle a foreign project ID through.
	var projectUUID pgtype.UUID
	if strings.TrimSpace(req.ProjectID) != "" {
		pid, ok := parseUUIDOrBadRequest(w, req.ProjectID, "project_id")
		if !ok {
			return
		}
		if _, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{
			ID:          pid,
			WorkspaceID: wsUUID,
		}); err != nil {
			writeError(w, http.StatusBadRequest, "project not found")
			return
		}
		projectUUID = pid
	}

	// Optional parent_issue_id — validate same-workspace membership just like
	// the regular CreateIssue path. Frontend seeds this from the "Add sub
	// issue" entry, but the handler re-checks so a forged request can't
	// smuggle a foreign parent UUID through.
	var parentIssueUUID pgtype.UUID
	if strings.TrimSpace(req.ParentIssueID) != "" {
		pid, ok := parseUUIDOrBadRequest(w, req.ParentIssueID, "parent_issue_id")
		if !ok {
			return
		}
		parent, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
			ID:          pid,
			WorkspaceID: wsUUID,
		})
		if err != nil || !parent.ID.Valid {
			writeError(w, http.StatusBadRequest, "parent issue not found in this workspace")
			return
		}
		parentIssueUUID = pid
	}

	task, err := h.TaskService.EnqueueQuickCreateTask(r.Context(), wsUUID, requesterUUID, agentUUID, squadUUID, prompt, projectUUID, parentIssueUUID, attachmentIDs)
	if err != nil {
		slog.Warn("quick-create enqueue failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to enqueue quick-create task")
		return
	}

	writeJSON(w, http.StatusAccepted, QuickCreateIssueResponse{TaskID: uuidToString(task.ID)})
}

// writeAgentUnavailable returns 422 with a stable error code so the modal
// can show a "switch agent" hint without parsing the human-readable reason.
func writeAgentUnavailable(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	json.NewEncoder(w).Encode(map[string]any{
		"code":   "agent_unavailable",
		"reason": reason,
	})
}

// isRuntimeOnline returns true when the given runtime is currently
// reachable (status == "online"). Quick-create rejects submissions whose
// agent's runtime is offline so the user gets immediate feedback in the
// modal instead of an inbox failure twenty seconds later.
func (h *Handler) isRuntimeOnline(ctx context.Context, runtimeID pgtype.UUID) bool {
	rt, err := h.Queries.GetAgentRuntime(ctx, runtimeID)
	if err != nil {
		return false
	}
	return rt.Status == "online"
}

// checkQuickCreateDaemonVersion enforces MinQuickCreateCLIVersion against the
// CLI version the daemon reported at registration time (stored on the runtime
// row's metadata.cli_version). Returns (0, nil) when the version is
// acceptable, otherwise (status, payload) ready to hand to writeJSON.
//
// Failure shape is stable so the modal can branch on the `code` field and
// surface a "needs upgrade" hint that points at the specific runtime:
//
//	422 {
//	  "code": "daemon_version_unsupported",
//	  "current_version": "0.2.18" | "",
//	  "min_version":     "0.2.21",
//	  "runtime_id":      "<uuid>"
//	}
func (h *Handler) checkQuickCreateDaemonVersion(ctx context.Context, runtimeID pgtype.UUID) (int, map[string]any) {
	rt, err := h.Queries.GetAgentRuntime(ctx, runtimeID)
	if err != nil {
		// Runtime row vanished between the online check and here — treat
		// as unavailable rather than wedging the request on a 500.
		return http.StatusUnprocessableEntity, map[string]any{
			"code":   "agent_unavailable",
			"reason": "agent's runtime is no longer registered",
		}
	}
	current := readRuntimeCLIVersion(rt.Metadata)
	switch err := agent.CheckMinCLIVersion(current); {
	case err == nil:
		return 0, nil
	case errors.Is(err, agent.ErrCLIVersionMissing), errors.Is(err, agent.ErrCLIVersionTooOld):
		return http.StatusUnprocessableEntity, map[string]any{
			"code":            "daemon_version_unsupported",
			"current_version": current,
			"min_version":     agent.MinQuickCreateCLIVersion,
			"runtime_id":      uuidToString(runtimeID),
		}
	default:
		// Defensive fall-through: unknown error from the version check is
		// also fail-closed, since the gate exists precisely because we
		// can't trust older daemons with this flow.
		return http.StatusUnprocessableEntity, map[string]any{
			"code":            "daemon_version_unsupported",
			"current_version": current,
			"min_version":     agent.MinQuickCreateCLIVersion,
			"runtime_id":      uuidToString(runtimeID),
		}
	}
}

// readRuntimeCLIVersion pulls metadata.cli_version off a runtime row. The
// metadata column is JSONB on the wire; the daemon stores the agora CLI
// version under that key during registration (see DaemonRegister).
func readRuntimeCLIVersion(metadata []byte) string {
	if len(metadata) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(metadata, &m); err != nil {
		return ""
	}
	if v, ok := m["cli_version"].(string); ok {
		return v
	}
	return ""
}

type CreateIssueRequest struct {
	Title         string   `json:"title"`
	Description   *string  `json:"description"`
	Status        string   `json:"status"`
	Priority      string   `json:"priority"`
	AssigneeType  *string  `json:"assignee_type"`
	AssigneeID    *string  `json:"assignee_id"`
	ParentIssueID *string  `json:"parent_issue_id"`
	ProjectID     *string  `json:"project_id"`
	StartDate     *string  `json:"start_date"`
	DueDate       *string  `json:"due_date"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
	// AdditionalAssigneeIDs are extra member assignees beside the primary
	// assignee (see issue_assignee.go).
	AdditionalAssigneeIDs []string `json:"additional_assignee_ids,omitempty"`
	// CustomStatusID creates the issue in one of its project's custom
	// statuses; status then defaults to (and must equal) its base status.
	CustomStatusID *string `json:"custom_status_id,omitempty"`
	// OriginType / OriginID stamp the new issue with its provenance so
	// platform-internal flows can deterministically locate it later. Only
	// trusted callers should set these — currently the daemon CLI passes
	// them through for quick-create tasks (origin_type=quick_create,
	// origin_id=agent_task_queue.id).
	OriginType *string `json:"origin_type,omitempty"`
	OriginID   *string `json:"origin_id,omitempty"`

	AllowDuplicate bool `json:"allow_duplicate,omitempty"`

	// SuppressExternalNotifications lets a scripted creation (the onboarding
	// starter issues the web app seeds after signup) skip the OUTWARD room
	// broadcast (Telegram report chat). It mutes nothing else — inbox items,
	// websocket events and automations all still fire. Client-declared and
	// low-trust by design: the only thing a lying client gains is silence
	// about an issue it itself created, which is not an escalation.
	SuppressExternalNotifications bool `json:"suppress_external_notifications,omitempty"`
}

func duplicateIssueMessage(issue IssueResponse) string {
	return issueguard.DuplicateMessage(issue.Identifier, issue.Title, issue.Status)
}

func (h *Handler) CreateIssue(w http.ResponseWriter, r *http.Request) {
	var req CreateIssueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Title == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}

	// Get creator from context (set by auth middleware)
	creatorID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	status := req.Status
	if status == "" {
		status = "todo"
	}
	priority := req.Priority
	if priority == "" {
		priority = "none"
	}

	var assigneeType pgtype.Text
	var assigneeID pgtype.UUID
	if req.AssigneeType != nil {
		assigneeType = pgtype.Text{String: *req.AssigneeType, Valid: true}
	}
	if req.AssigneeID != nil {
		id, ok := parseUUIDOrBadRequest(w, *req.AssigneeID, "assignee_id")
		if !ok {
			return
		}
		assigneeID = id
	}

	if status, msg := h.validateAssigneePair(r.Context(), r, workspaceID, assigneeType, assigneeID); status != 0 {
		writeError(w, status, msg)
		return
	}
	additionalAssignees, ok := h.parseAdditionalAssignees(w, r.Context(), wsUUID, req.AdditionalAssigneeIDs, assigneeType, assigneeID)
	if !ok {
		return
	}
	additionalAssigneeStrs := make([]string, len(additionalAssignees))
	for i, id := range additionalAssignees {
		additionalAssigneeStrs[i] = uuidToString(id)
	}

	var parentIssueID pgtype.UUID
	var projectID pgtype.UUID
	if req.ProjectID != nil {
		id, ok := parseUUIDOrBadRequest(w, *req.ProjectID, "project_id")
		if !ok {
			return
		}
		projectID = id
	}
	// Project↔squad binding: if the target project is squad-bound, the assignee
	// must belong to that squad (validateAssigneePair only checks workspace).
	if status, msg := h.enforceProjectSquadAssignee(r.Context(), projectID, wsUUID, assigneeType, assigneeID); status != 0 {
		writeError(w, status, msg)
		return
	}
	// Custom status: must belong to the issue's project; the issue is created
	// in its base status (an explicit status must agree).
	var customStatusID pgtype.UUID
	if req.CustomStatusID != nil {
		st, ok := h.resolveIssueCustomStatus(w, r, wsUUID, projectID, *req.CustomStatusID)
		if !ok {
			return
		}
		if req.Status != "" && req.Status != st.BaseStatus {
			writeError(w, http.StatusBadRequest, "status conflicts with the custom status's base status")
			return
		}
		status = st.BaseStatus
		customStatusID = st.ID
	}
	if req.ParentIssueID != nil {
		id, ok := parseUUIDOrBadRequest(w, *req.ParentIssueID, "parent_issue_id")
		if !ok {
			return
		}
		parentIssueID = id
	}
	// Cross-workspace parent / project existence is enforced inside
	// IssueService.Create (atomically with the create), so every entry
	// point — HTTP, Lark, future MCP — gets the same boundary check
	// without duplicating the lookup here.

	attachmentIDs, ok := parseUUIDSliceOrBadRequest(w, req.AttachmentIDs, "attachment_ids")
	if !ok {
		return
	}

	var startDate pgtype.Date
	if req.StartDate != nil && *req.StartDate != "" {
		d, err := util.ParseCalendarDate(*req.StartDate)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start_date format, expected YYYY-MM-DD")
			return
		}
		startDate = d
	}

	var dueDate pgtype.Date
	if req.DueDate != nil && *req.DueDate != "" {
		d, err := util.ParseCalendarDate(*req.DueDate)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid due_date format, expected YYYY-MM-DD")
			return
		}
		dueDate = d
	}

	// Determine creator identity: agent (via X-Agent-ID header) or member.
	creatorType, actualCreatorID := h.resolveActor(r, creatorID, workspaceID)

	// Optional origin stamping (quick-create / autopilot). Only the
	// allowed origin types are accepted; anything else is rejected so a
	// rogue caller can't mint arbitrary origin labels. Both fields must
	// be provided together.
	var originType pgtype.Text
	var originID pgtype.UUID
	if req.OriginType != nil || req.OriginID != nil {
		if req.OriginType == nil || req.OriginID == nil {
			writeError(w, http.StatusBadRequest, "origin_type and origin_id must be provided together")
			return
		}
		switch *req.OriginType {
		case "quick_create":
			// Allowed — daemon CLI passes this through from a quick-create task.
		default:
			writeError(w, http.StatusBadRequest, "unsupported origin_type")
			return
		}
		oid, ok := parseUUIDOrBadRequest(w, *req.OriginID, "origin_id")
		if !ok {
			return
		}
		originType = pgtype.Text{String: *req.OriginType, Valid: true}
		originID = oid
	}

	// Prefix is workspace-level; pre-compute once so both the broadcast
	// payload builder and the HTTP response share the same value.
	prefix := h.getIssuePrefix(r.Context(), wsUUID)
	clientPlatform, _, _ := middleware.ClientMetadataFromContext(r.Context())
	// Local Playwright creates real rows and must exercise the normal websocket
	// event path, but it must never flood a developer's configured Telegram
	// report room. The marker is accepted only on a non-production server with
	// the explicit local verification-code switch enabled; client metadata is
	// never trusted for this decision in production.
	suppressExternalNotifications := suppressExternalNotificationsForClient(clientPlatform) ||
		req.SuppressExternalNotifications

	// Analytics agent ID: assignee agent when the issue is being assigned
	// to an agent, otherwise the creator agent for agent-authored issues.
	// Resolved here (not in the service) because creator identity is HTTP-side.
	analyticsAgentID := ""
	if assigneeType.Valid && assigneeType.String == "agent" {
		analyticsAgentID = uuidToString(assigneeID)
	}
	if creatorType == "agent" && analyticsAgentID == "" {
		analyticsAgentID = actualCreatorID
	}

	buildAttachmentResponses := func(atts []db.Attachment) []AttachmentResponse {
		if len(atts) == 0 {
			return nil
		}
		out := make([]AttachmentResponse, len(atts))
		for i, a := range atts {
			out[i] = h.attachmentToResponse(a)
		}
		return out
	}

	res, err := h.IssueService.Create(r.Context(), service.IssueCreateParams{
		WorkspaceID:           wsUUID,
		Title:                 req.Title,
		Description:           ptrToText(req.Description),
		Status:                status,
		Priority:              priority,
		AssigneeType:          assigneeType,
		AssigneeID:            assigneeID,
		CreatorType:           creatorType,
		CreatorID:             parseUUID(actualCreatorID),
		ParentIssueID:         parentIssueID,
		ProjectID:             projectID,
		StartDate:             startDate,
		DueDate:               dueDate,
		OriginType:            originType,
		OriginID:              originID,
		AttachmentIDs:         attachmentIDs,
		AllowDuplicate:        req.AllowDuplicate,
		AdditionalAssigneeIDs: additionalAssignees,
		CustomStatusID:        customStatusID,
	}, service.IssueCreateOpts{
		AssistantCreatorID: assistantIssueCreator(r.Context(), actualCreatorID),
		ActorID:            actualCreatorID,
		AnalyticsAgentID:   analyticsAgentID,
		Platform:           clientPlatform,
		BroadcastPayload: func(issue db.Issue, atts []db.Attachment) map[string]any {
			payload := issueToResponse(issue, prefix)
			payload.Attachments = buildAttachmentResponses(atts)
			payload.AdditionalAssigneeIDs = &additionalAssigneeStrs
			eventPayload := map[string]any{"issue": payload}
			if suppressExternalNotifications {
				eventPayload[protocol.EventPayloadSuppressExternalNotifications] = true
			}
			return eventPayload
		},
	})

	if errors.Is(err, service.ErrActiveDuplicate) {
		dup := *res.DuplicateIssue
		existing := issueToResponse(dup, h.getIssuePrefix(r.Context(), dup.WorkspaceID))
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":  "active_duplicate_issue",
			"error": duplicateIssueMessage(existing),
			"issue": existing,
		})
		return
	}
	if errors.Is(err, service.ErrParentIssueNotFound) {
		writeError(w, http.StatusBadRequest, "parent issue not found in this workspace")
		return
	}
	if errors.Is(err, service.ErrProjectNotFound) {
		writeError(w, http.StatusBadRequest, "project not found in this workspace")
		return
	}
	if err != nil {
		slog.Warn("create issue failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", workspaceID)...)
		writeError(w, http.StatusInternalServerError, "failed to create issue: "+err.Error())
		return
	}

	issue := res.Issue
	slog.Info("issue created", append(logger.RequestAttrs(r), "issue_id", uuidToString(issue.ID), "title", issue.Title, "status", issue.Status, "workspace_id", workspaceID)...)

	resp := issueToResponse(issue, prefix)
	resp.Attachments = buildAttachmentResponses(res.Attachments)
	resp.AdditionalAssigneeIDs = &additionalAssigneeStrs
	writeJSON(w, http.StatusCreated, resp)
}

func suppressExternalNotificationsForClient(platform string) bool {
	return strings.EqualFold(strings.TrimSpace(platform), "e2e") &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production") &&
		strings.TrimSpace(os.Getenv("AGORA_DEV_VERIFICATION_CODE")) != ""
}

type UpdateIssueRequest struct {
	Title         *string  `json:"title"`
	Description   *string  `json:"description"`
	Status        *string  `json:"status"`
	Priority      *string  `json:"priority"`
	AssigneeType  *string  `json:"assignee_type"`
	AssigneeID    *string  `json:"assignee_id"`
	Position      *float64 `json:"position"`
	StartDate     *string  `json:"start_date"`
	DueDate       *string  `json:"due_date"`
	ParentIssueID *string  `json:"parent_issue_id"`
	ProjectID     *string  `json:"project_id"`
	// AttachmentIDs lets the description editor bind newly uploaded files to
	// this issue so they surface in `GET /api/issues/:id/attachments` and the
	// editor's preview Eye keeps working past a refresh. Existing bindings
	// are idempotent — re-sending the same id is a no-op.
	AttachmentIDs []string `json:"attachment_ids"`
	// AdditionalAssigneeIDs, when present (even []), REPLACES the issue's
	// co-assignee set. Absent = leave it alone.
	AdditionalAssigneeIDs []string `json:"additional_assignee_ids"`
	// CustomStatusID moves the issue into one of its project's custom
	// statuses (and so to that status's base status). null clears it, leaving
	// the issue in the base status. Absent = leave it alone.
	CustomStatusID *string `json:"custom_status_id"`
}

// maybeEnqueueKnowledgeCapture fires a one-off knowledge-capture run when an
// issue transitions INTO `done`. The workspace's KB-synthesizer agent is
// resolved (and auto-provisioned if absent — capture is default-ON; see
// resolveKBSynthesizer) and triggered on the issue to distill its durable
// learnings into structured knowledge_item rows via a ```knowledge-items```
// comment block, which the server compiles into the per-project `<slug>-kb`
// skill. No-op unless the issue belongs to a project (the KB is per-project)
// and a synthesizer resolves. Best-effort: any failure degrades to "no
// capture" and never blocks the status transition. Callers MUST only invoke
// this on a genuine prev!=done -> done transition so it fires exactly once per
// completion. Disable entirely with AGORA_KB_CAPTURE_DISABLED=1; per-workspace
// opt-out is archiving the "KB Synthesizer" agent.
func (h *Handler) maybeEnqueueKnowledgeCapture(ctx context.Context, issue db.Issue) {
	if os.Getenv("AGORA_KB_CAPTURE_DISABLED") == "1" {
		return
	}
	if !issue.ProjectID.Valid {
		return // KB is per-project; skip project-less issues
	}
	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return
	}
	// Resolve the KB skill name fail-closed on workspace (issue.project_id is a
	// plain FK with no same-workspace constraint). No resolvable name → there
	// is no compile target, so nothing to distill into.
	kbName := ""
	if project, perr := h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{
		ID:          issue.ProjectID,
		WorkspaceID: issue.WorkspaceID,
	}); perr == nil {
		kbName = service.ProjectKBSkillName(project)
	}
	if kbName == "" {
		return
	}
	// Find or auto-provision the synthesizer. !ok covers: no online runtime,
	// auto-provisioning disabled, or the workspace opted out by archiving the
	// agent — all silent, retried on the next completion.
	agentID, ok := h.resolveKBSynthesizer(ctx, ws, issue)
	if !ok {
		return
	}
	// Backlog guard: capture is best-effort by contract. A daemon offline for
	// days must not stockpile a backlog that fires the whole queue of paid LLM
	// runs at reconnect. Skip beyond a modest in-flight count.
	if n, cerr := h.Queries.CountInFlightTasksForAgent(ctx, agentID); cerr == nil && n >= 10 {
		slog.Info("knowledge-capture skipped: synthesizer backlog", "issue_id", uuidToString(issue.ID), "in_flight", n)
		return
	}
	// Server-authored distillation contract. The prompt rides as the task's
	// trigger comment (mention tasks carry no instruction field), authored BY
	// the synthesizer via a direct Queries.CreateComment — the agent-comment
	// ingest path (and its knowledge-items capture hook) is deliberately
	// bypassed, so the inline schema examples cannot self-ingest.
	prompt := buildKnowledgeCapturePrompt()
	comment, cerr := h.Queries.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
		AuthorType: "agent", AuthorID: agentID,
		Content: prompt, Type: "comment", ParentID: pgtype.UUID{Valid: false},
	})
	if cerr != nil {
		slog.Warn("knowledge-capture prompt comment failed", "issue_id", uuidToString(issue.ID), "error", cerr)
		return
	}
	// Per-task model escalation (§13.3): a large issue thread needs a bigger
	// model than the synthesizer's cheap default to distill well. Only escalate
	// on claude-provider runtimes (opencode runs the free GLM model, which owns
	// its own context handling); the override loses to issue cost-tier labels.
	modelOverride := h.kbCaptureModelOverride(ctx, agentID, issue)
	if _, err := h.TaskService.EnqueueTaskForMentionWithModel(ctx, issue, agentID, comment.ID, modelOverride); err != nil {
		slog.Warn("knowledge-capture enqueue failed", "issue_id", uuidToString(issue.ID), "agent_id", uuidToString(agentID), "error", err)
		return
	}
	slog.Info("knowledge-capture enqueued on done", "issue_id", uuidToString(issue.ID), "agent_id", uuidToString(agentID), "kb_skill", kbName, "model_override", modelOverride.String)
}

// kbCaptureModelOverride returns a per-task model escalation for a
// knowledge-capture run when the issue thread is large (§13.3). Empty (no
// override) unless the synthesizer runs on a claude-provider runtime AND the
// thread exceeds kbLargeContextRunes; then it returns the sonnet id. Thread
// size = description + acceptance criteria + all comment bodies.
func (h *Handler) kbCaptureModelOverride(ctx context.Context, agentID pgtype.UUID, issue db.Issue) pgtype.Text {
	agent, err := h.Queries.GetAgent(ctx, agentID)
	if err != nil || !agent.RuntimeID.Valid {
		return pgtype.Text{}
	}
	runtime, rerr := h.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	if rerr != nil || runtime.Provider != "claude" {
		return pgtype.Text{}
	}
	runes := utf8.RuneCountInString(issue.Description.String) + utf8.RuneCount(issue.AcceptanceCriteria)
	comments, cerr := h.Queries.ListCommentsForIssue(ctx, db.ListCommentsForIssueParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, Limit: 2000,
	})
	if cerr == nil {
		for _, c := range comments {
			runes += utf8.RuneCountInString(c.Content)
		}
	}
	if runes <= kbLargeContextRunes {
		return pgtype.Text{}
	}
	return pgtype.Text{String: kbSynthEscalationModel, Valid: true}
}

func buildKnowledgeCapturePrompt() string {
	return `[AUTOMATED] Capture durable learnings from this completed issue.

Post one concise comment in the issue's language with a one-sentence human summary, followed only by any needed machine blocks:
- ` + "`knowledge-items`" + `: up to 5 new English items shaped as [{"kind":"gotcha","module":"","title":"fact","body":"why it matters and what to do"}]. Allowed kinds: architecture, gotcha, convention, nav, decision.
- ` + "`qa-manifest`" + `: only for verified new routes or flows, shaped as {"routes":{"Label":"/path"},"flows":[{"name":"Flow","path":"/path","steps":["open X"],"assert":"proof"}]}.

Do not summarize the ticket, repeat existing knowledge, edit skills, or run the Agora skill CLI. If nothing new is durable, say so briefly and omit both blocks.`
}

// clearStaleQAGateLabels detaches both qa:pass and qa:fail at the start of a
// fresh QA cycle (a genuine re-entry into in_review), so the previous cycle's
// verdict can't survive the fix. Best-effort; publishes one labels-changed
// event when anything was actually removed.
func (h *Handler) clearStaleQAGateLabels(ctx context.Context, issue db.Issue) {
	had := false
	// qa:stale/qa:blocked are gate-machinery states from the previous cycle —
	// a re-entry is exactly the retry they asked for, so they clear too.
	// review:pass/review:fail/merge:approved are the reviewer + human-approval
	// gate states (Review stage v2): the fresh cycle's diff has not been
	// re-reviewed or re-approved, so the previous cycle's verdicts clear with
	// the QA pair.
	for _, name := range []string{"qa:pass", "qa:fail", "qa:stale", "qa:blocked", "review:pass", "review:fail", "merge:approved"} {
		if h.issueHasLabelNameHandler(ctx, issue, name) {
			h.TaskService.DetachIssueLabelByName(ctx, issue, name)
			had = true
		}
	}
	if had {
		h.publish(protocol.EventIssueLabelsChanged, uuidToString(issue.WorkspaceID), "system", "", map[string]any{
			"issue_id": uuidToString(issue.ID),
		})
		slog.Info("cleared stale QA gate labels on in_review re-entry", "issue_id", uuidToString(issue.ID))
	}
	// A fresh cycle also resets the auto-file-bug dedup stamp: the old stamp
	// was per-issue-lifetime, so a GENUINE regression in a later cycle never
	// filed a new bug (audit P2).
	if _, err := h.Queries.DeleteIssueMetadataKey(ctx, db.DeleteIssueMetadataKeyParams{
		ID: issue.ID, WorkspaceID: issue.WorkspaceID, Key: "qa_bug_filed",
	}); err != nil {
		slog.Warn("reset qa_bug_filed stamp failed", "error", err, "issue_id", uuidToString(issue.ID))
	}
}

// issueHasLabelNameHandler mirrors the service-side check for handler use.
func (h *Handler) issueHasLabelNameHandler(ctx context.Context, issue db.Issue, name string) bool {
	labels, err := h.Queries.ListLabelsByIssue(ctx, db.ListLabelsByIssueParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		return false
	}
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l.Name), name) {
			return true
		}
	}
	return false
}

// maybePromoteTestCasesOnDone grows the project's QA base suite from finished
// work: on a genuine ->done transition, the issue's automated test cases are
// copied into the project's standing base scripts ("[KEY] <title>", issue_id
// NULL), so every future run_qa / run_test_cases regression-tests this feature
// or fix. Deterministic server-side copy — no agent run, no fabrication risk.
// Dedupe lives in the SQL (re-fires are no-ops); best-effort like its sibling
// maybeEnqueueKnowledgeCapture.
func (h *Handler) maybePromoteTestCasesOnDone(ctx context.Context, issue db.Issue) {
	if !issue.ProjectID.Valid {
		return
	}
	issueKey := fmt.Sprintf("%s-%d", h.getIssuePrefix(ctx, issue.WorkspaceID), issue.Number)
	promoted, err := h.Queries.PromoteIssueTestCasesToProject(ctx, db.PromoteIssueTestCasesToProjectParams{
		IssueID:   issue.ID,
		ProjectID: issue.ProjectID,
		IssueKey:  issueKey,
	})
	if err != nil {
		slog.Warn("test-case promotion failed", "issue_id", uuidToString(issue.ID), "error", err)
		return
	}
	if promoted > 0 {
		slog.Info("promoted issue test cases to project base suite",
			"issue_id", uuidToString(issue.ID), "issue_key", issueKey, "count", promoted)
	}
}

// gateStatusTransition applies the done-gates to a requested status and
// returns the status to actually write: the QA gate, the sprint-PR merge
// gate, the design gate and the design-lint gate can each redirect a direct
// move to done back to in_review. Shared by plain status writes and custom
// statuses (whose base status goes through the same gates).
func (h *Handler) gateStatusTransition(r *http.Request, prevIssue db.Issue, userID, workspaceID, requested string) string {
	// Structural QA gate: a squad-orchestrated issue can't skip in_review on
	// its way to done without a qa:pass sign-off — redirect the write to
	// in_review so the QA lead runs first (no-op unless AGORA_QA_GATE_ENFORCED).
	target := requested
	gateActorType, _ := h.resolveActor(r, userID, workspaceID)
	if newStatus, redirected := h.enforceQAGateBeforeDone(r.Context(), prevIssue, gateActorType, prevIssue.Status, target); redirected {
		target = newStatus
		slog.Info("qa-gate: redirected direct →done to →in_review",
			append(logger.RequestAttrs(r), "issue_id", uuidToString(prevIssue.ID), "requested", requested)...)
	}
	// Sprint-PR merge gate: don't let a task read done while its PR into the
	// sprint branch is unmerged (qa:pass is the merge gate, not completion).
	if newStatus, held := h.enforceSprintPRMergedBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); held {
		target = newStatus
	}
	// Design gate (opt-in, default off): a design-decomposed issue can't skip
	// in_review to done without a passing/skipped design verdict.
	if newStatus, redirected := h.enforceDesignGateBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); redirected {
		target = newStatus
		slog.Info("design-gate: redirected direct →done to →in_review",
			append(logger.RequestAttrs(r), "issue_id", uuidToString(prevIssue.ID), "requested", requested)...)
	}
	// Design-lint gate (opt-in): a change that eroded the design system
	// (block-severity lint finding) can't skip in_review to done.
	if newStatus, redirected := h.enforceDesignLintGateBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); redirected {
		target = newStatus
		slog.Info("design-lint-gate: redirected direct →done to →in_review",
			append(logger.RequestAttrs(r), "issue_id", uuidToString(prevIssue.ID), "requested", requested)...)
	}
	return target
}

func (h *Handler) UpdateIssue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	prevIssue, ok := h.loadIssueForUser(w, r, id)
	if !ok {
		return
	}
	// loadIssueForUser already refused issues the caller cannot see; the
	// restriction is re-checked under the row lock in updateIssueTx.
	restrictUser := h.issueVisibilityRestriction(r)
	userID := requestUserID(r)
	workspaceID := uuidToString(prevIssue.WorkspaceID)

	// Read body as raw bytes so we can detect which fields were explicitly sent.
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var req UpdateIssueRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Track which fields were explicitly present in JSON (even if null)
	var rawFields map[string]json.RawMessage
	json.Unmarshal(bodyBytes, &rawFields)

	// Pre-fill nullable fields (bare sqlc.narg) with current values
	params := db.UpdateIssueParams{
		ID:            prevIssue.ID,
		AssigneeType:  prevIssue.AssigneeType,
		AssigneeID:    prevIssue.AssigneeID,
		StartDate:     prevIssue.StartDate,
		DueDate:       prevIssue.DueDate,
		ParentIssueID: prevIssue.ParentIssueID,
		ProjectID:     prevIssue.ProjectID,
	}

	// COALESCE fields — only set when explicitly provided
	if req.Title != nil {
		params.Title = pgtype.Text{String: *req.Title, Valid: true}
	}
	if req.Description != nil {
		params.Description = pgtype.Text{String: *req.Description, Valid: true}
	}
	if req.Status != nil {
		params.Status = pgtype.Text{String: h.gateStatusTransition(r, prevIssue, userID, workspaceID, *req.Status), Valid: true}
	}
	if req.Priority != nil {
		params.Priority = pgtype.Text{String: *req.Priority, Valid: true}
	}
	if req.Position != nil {
		params.Position = pgtype.Float8{Float64: *req.Position, Valid: true}
	}
	// Nullable fields — only override when explicitly present in JSON
	if _, ok := rawFields["assignee_type"]; ok {
		if req.AssigneeType != nil {
			params.AssigneeType = pgtype.Text{String: *req.AssigneeType, Valid: true}
		} else {
			params.AssigneeType = pgtype.Text{Valid: false} // explicit null = unassign
		}
	}
	if _, ok := rawFields["assignee_id"]; ok {
		if req.AssigneeID != nil {
			id, ok := parseUUIDOrBadRequest(w, *req.AssigneeID, "assignee_id")
			if !ok {
				return
			}
			params.AssigneeID = id
		} else {
			params.AssigneeID = pgtype.UUID{Valid: false} // explicit null = unassign
		}
	}
	if _, ok := rawFields["start_date"]; ok {
		if req.StartDate != nil && *req.StartDate != "" {
			d, err := util.ParseCalendarDate(*req.StartDate)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid start_date format, expected YYYY-MM-DD")
				return
			}
			params.StartDate = d
		} else {
			params.StartDate = pgtype.Date{Valid: false} // explicit null = clear date
		}
	}
	if _, ok := rawFields["due_date"]; ok {
		if req.DueDate != nil && *req.DueDate != "" {
			d, err := util.ParseCalendarDate(*req.DueDate)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid due_date format, expected YYYY-MM-DD")
				return
			}
			params.DueDate = d
		} else {
			params.DueDate = pgtype.Date{Valid: false} // explicit null = clear date
		}
	}
	if _, ok := rawFields["parent_issue_id"]; ok {
		if req.ParentIssueID != nil {
			newParentID, ok := parseUUIDOrBadRequest(w, *req.ParentIssueID, "parent_issue_id")
			if !ok {
				return
			}
			// Cannot set self as parent. Compare against prevIssue.ID (the
			// resolved entity), not the raw URL string — `id` may be an
			// identifier like "MUL-7".
			if newParentID == prevIssue.ID {
				writeError(w, http.StatusBadRequest, "an issue cannot be its own parent")
				return
			}
			// Validate parent exists in the same workspace.
			if _, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
				ID:          newParentID,
				WorkspaceID: prevIssue.WorkspaceID,
			}); err != nil {
				writeError(w, http.StatusBadRequest, "parent issue not found in this workspace")
				return
			}
			// Cycle detection: walk up from the new parent to ensure we don't reach this issue.
			cursor := newParentID
			for depth := 0; depth < 10; depth++ {
				ancestor, err := h.Queries.GetIssue(r.Context(), cursor)
				if err != nil || !ancestor.ParentIssueID.Valid {
					break
				}
				if ancestor.ParentIssueID == prevIssue.ID {
					writeError(w, http.StatusBadRequest, "circular parent relationship detected")
					return
				}
				cursor = ancestor.ParentIssueID
			}
			params.ParentIssueID = newParentID
		} else {
			params.ParentIssueID = pgtype.UUID{Valid: false} // explicit null = remove parent
		}
	}
	if _, ok := rawFields["project_id"]; ok {
		if req.ProjectID != nil {
			projectUUID, ok := parseUUIDOrBadRequest(w, *req.ProjectID, "project_id")
			if !ok {
				return
			}
			// Validate the project belongs to THIS issue's workspace. issue.project_id
			// is a plain FK with no same-workspace constraint (migration 034), so
			// without this a caller could re-point their own issue at another
			// tenant's project — folding it into that project's cross-tenant issue
			// stats and leaking its configured qa_smoke_url back via
			// /qa-preview-url. Mirrors the parent_issue_id guard above and the
			// identical check CreateIssue already performs.
			if _, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{
				ID:          projectUUID,
				WorkspaceID: prevIssue.WorkspaceID,
			}); err != nil {
				writeError(w, http.StatusBadRequest, "project not found in this workspace")
				return
			}
			params.ProjectID = projectUUID
		} else {
			params.ProjectID = pgtype.UUID{Valid: false}
		}
	}

	// Validate the resulting (assignee_type, assignee_id) pair when the caller
	// touches either field. Existing data on the issue is left alone if the
	// caller is not changing it.
	_, touchedType := rawFields["assignee_type"]
	_, touchedID := rawFields["assignee_id"]
	_, touchedProject := rawFields["project_id"]
	if touchedType || touchedID {
		if status, msg := h.validateAssigneePair(r.Context(), r, workspaceID, params.AssigneeType, params.AssigneeID); status != 0 {
			writeError(w, status, msg)
			return
		}
	}
	// Project↔squad binding: re-check on any assignee OR project change, so
	// neither swapping the assignee nor moving the issue into a squad-bound
	// project can smuggle in an out-of-squad agent.
	if touchedType || touchedID || touchedProject {
		wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
		if !ok {
			return
		}
		if status, msg := h.enforceProjectSquadAssignee(r.Context(), params.ProjectID, wsUUID, params.AssigneeType, params.AssigneeID); status != 0 {
			writeError(w, status, msg)
			return
		}
	}

	attachmentIDs, ok := parseUUIDSliceOrBadRequest(w, req.AttachmentIDs, "attachment_ids")
	if !ok {
		return
	}

	// Custom status: validated against the RESULTING project, then written
	// together with its base status (through the same done-gates as a plain
	// status change). A gate redirect leaves a base that no longer matches,
	// and the issue_custom_status_guard trigger then drops the custom status.
	_, touchedCustomStatus := rawFields["custom_status_id"]
	if touchedCustomStatus {
		if req.CustomStatusID != nil {
			st, ok := h.resolveIssueCustomStatus(w, r, prevIssue.WorkspaceID, params.ProjectID, *req.CustomStatusID)
			if !ok {
				return
			}
			if req.Status != nil && *req.Status != st.BaseStatus {
				writeError(w, http.StatusBadRequest, "status conflicts with the custom status's base status")
				return
			}
			params.Status = pgtype.Text{String: h.gateStatusTransition(r, prevIssue, userID, workspaceID, st.BaseStatus), Valid: true}
			params.CustomStatusID = st.ID
		} else {
			params.CustomStatusID = pgtype.UUID{Valid: false}
		}
	}

	// Co-assignees: an explicit list replaces the set. Validated against the
	// RESULTING primary so a member is never both primary and additional.
	_, touchedAdditional := rawFields["additional_assignee_ids"]
	var desiredAdditional []pgtype.UUID
	if touchedAdditional {
		desiredAdditional, ok = h.parseAdditionalAssignees(w, r.Context(), prevIssue.WorkspaceID, req.AdditionalAssigneeIDs, params.AssigneeType, params.AssigneeID)
		if !ok {
			return
		}
	}

	// The issue row and its co-assignee set change together or not at all:
	// both decide who can see the issue. Lock the row so concurrent updates
	// serialize, re-check visibility under the lock (a concurrent write may
	// have just removed the caller), then write both and commit.
	_, setStart := rawFields["start_date"]
	_, setDue := rawFields["due_date"]
	_, setParent := rawFields["parent_issue_id"]
	txRes, status, err := h.updateIssueTx(r.Context(), prevIssue, params, restrictUser, issueWriteFields{
		AssigneeType: touchedType, AssigneeID: touchedID, StartDate: setStart, DueDate: setDue,
		ParentIssueID: setParent, ProjectID: touchedProject, Additional: touchedAdditional,
		CustomStatus: touchedCustomStatus,
	}, desiredAdditional)
	if err != nil {
		slog.Warn("update issue failed", append(logger.RequestAttrs(r), "error", err, "issue_id", id, "workspace_id", workspaceID)...)
		if status == http.StatusNotFound {
			writeError(w, status, "issue not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update issue: "+err.Error())
		return
	}
	// Diff against the row as it was under the lock, not the pre-lock read:
	// that is the state this write actually replaced.
	prevIssue = txRes.Prev
	issue := txRes.Issue
	finalAdditional, assigneesAdded, assigneesRemoved := txRes.Final, txRes.Added, txRes.Removed

	if len(attachmentIDs) > 0 {
		h.linkAttachmentsByIssueIDs(r.Context(), issue.ID, issue.WorkspaceID, attachmentIDs)
	}

	prefix := h.getIssuePrefix(r.Context(), issue.WorkspaceID)
	resp := issueToResponse(issue, prefix)
	slog.Info("issue updated", append(logger.RequestAttrs(r), "issue_id", id, "workspace_id", workspaceID)...)

	resp.AdditionalAssigneeIDs = &finalAdditional

	assigneeChanged := (req.AssigneeType != nil || req.AssigneeID != nil) &&
		(prevIssue.AssigneeType.String != issue.AssigneeType.String || uuidToString(prevIssue.AssigneeID) != uuidToString(issue.AssigneeID))
	statusChanged := (req.Status != nil || touchedCustomStatus) && prevIssue.Status != issue.Status
	customStatusChanged := uuidToString(prevIssue.CustomStatusID) != uuidToString(issue.CustomStatusID)
	priorityChanged := req.Priority != nil && prevIssue.Priority != issue.Priority
	descriptionChanged := req.Description != nil && textToPtr(prevIssue.Description) != resp.Description
	titleChanged := req.Title != nil && prevIssue.Title != issue.Title
	prevStartDate := dateToPtr(prevIssue.StartDate)
	startDateChanged := prevStartDate != resp.StartDate && (prevStartDate == nil) != (resp.StartDate == nil) ||
		(prevStartDate != nil && resp.StartDate != nil && *prevStartDate != *resp.StartDate)
	prevDueDate := dateToPtr(prevIssue.DueDate)
	dueDateChanged := prevDueDate != resp.DueDate && (prevDueDate == nil) != (resp.DueDate == nil) ||
		(prevDueDate != nil && resp.DueDate != nil && *prevDueDate != *resp.DueDate)

	// Determine actor identity: agent (via X-Agent-ID header) or member.
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	orchestrationOwned := h.orchestrationOwnsIssuePipeline(r.Context(), issue.ID)

	h.publish(protocol.EventIssueUpdated, workspaceID, actorType, actorID, map[string]any{
		"issue":                 resp,
		"assignee_changed":      assigneeChanged,
		"status_changed":        statusChanged,
		"priority_changed":      priorityChanged,
		"start_date_changed":    startDateChanged,
		"due_date_changed":      dueDateChanged,
		"description_changed":   descriptionChanged,
		"title_changed":         titleChanged,
		"prev_title":            prevIssue.Title,
		"prev_assignee_type":    textToPtr(prevIssue.AssigneeType),
		"prev_assignee_id":      uuidToPtr(prevIssue.AssigneeID),
		"prev_status":           prevIssue.Status,
		"prev_priority":         prevIssue.Priority,
		"prev_start_date":       prevStartDate,
		"prev_due_date":         prevDueDate,
		"prev_description":      textToPtr(prevIssue.Description),
		"creator_type":          prevIssue.CreatorType,
		"creator_id":            uuidToString(prevIssue.CreatorID),
		"assignees_added":       assigneesAdded,
		"assignees_removed":     assigneesRemoved,
		"custom_status_changed": customStatusChanged,
		"prev_custom_status_id": uuidToPtr(prevIssue.CustomStatusID),
	})

	// Reconcile task queue when assignee changes.
	if assigneeChanged && !orchestrationOwned {
		h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)

		if h.shouldEnqueueAgentTask(r.Context(), issue) {
			h.TaskService.EnqueueTaskForIssue(r.Context(), issue)
			h.kickVideoFrameExtraction(issue)
		}

		// Squad assign: trigger the squad leader, respecting the backlog
		// parking-lot rule used by agent assignment.
		if h.shouldEnqueueSquadLeaderOnAssign(r.Context(), issue) {
			h.enqueueSquadLeaderTask(r.Context(), issue, pgtype.UUID{}, actorType, actorID)
		}
	}

	// Trigger the assigned agent when an issue moves out of backlog. Backlog
	// acts as a parking lot — moving to an active status signals the issue is
	// ready for work. Agent actors are allowed here so the documented
	// serial sub-task workflow works (parent agent finishes Step 1, then
	// promotes Step 2 from backlog→todo, regardless of who Step 2 is
	// assigned to). The only excluded case is the real self-loop: an agent
	// promoting the same issue its current task is running on. Same-agent,
	// cross-issue handoff (Agent A finishing one task and promoting another
	// issue assigned to A) must still fire — that is the documented serial
	// chain.
	if statusChanged && !assigneeChanged &&
		prevIssue.Status == "backlog" && issue.Status != "done" && issue.Status != "cancelled" &&
		!orchestrationOwned &&
		!h.isAgentRunningOnIssue(r, actorType, issue) {
		if h.isAgentAssigneeReady(r.Context(), issue) {
			h.TaskService.EnqueueTaskForIssue(r.Context(), issue)
			h.kickVideoFrameExtraction(issue)
		}
		if h.isSquadLeaderReady(r.Context(), issue) {
			h.enqueueSquadLeaderTask(r.Context(), issue, pgtype.UUID{}, actorType, actorID)
		}
	}

	// Auto knowledge-capture on completion: when an issue transitions into
	// done, fire the workspace's KB synthesizer to distill it into the project
	// knowledgebase. Guarded to a genuine prev!=done -> done transition so it
	// runs exactly once per completion.
	if statusChanged && issue.Status == "done" && prevIssue.Status != "done" {
		h.maybeEnqueueKnowledgeCapture(r.Context(), issue)
		h.maybePromoteTestCasesOnDone(r.Context(), issue)
	}

	// Entering in_review starts a FRESH review cycle: the diff just changed, so
	// the previous cycle's QA verdict, reviewer verdict and human approval are
	// all stale and must not survive into it. Cheap DB-only sweep — no agent
	// dispatch — so it runs on every entry regardless of QA configuration.
	//
	// QA is NOT on the dev → review path. An issue entering in_review goes
	// straight to the human who reviews and merges it. The QA machinery is
	// intact and ON DEMAND (the Release page, the QA lens, and the manual
	// run_qa / gen_test_cases / run_test_cases slice actions), and a landed
	// qa:fail still blocks the merge (computeMergeReadiness). A project that
	// wants the gate back can opt in with AGORA_AUTO_QA_ENABLED — and then it
	// gets ONE dispatch, the gate itself.
	//
	// What is gone unconditionally is the four-dispatch fan-out that used to
	// fire here: run_qa + gen_test_cases + compile_tests + run_test_cases, each
	// deliberately routed to a DIFFERENT QA agent and therefore each guaranteed
	// a cold boot. run_test_cases alone measured +920s median / +5276s p90 on
	// the in_review tail while duplicating cases run_qa already executes (its
	// gate context carries the same case list) — and in six weeks of production
	// it produced zero durable test_run rows.
	if statusChanged && issue.Status == "in_review" && prevIssue.Status != "in_review" &&
		!orchestrationOwned {
		safeGo("freshReviewCycle:in_review", func() {
			h.clearStaleQAGateLabels(context.Background(), issue)
			h.maybeRunQAOnInReview(context.Background(), issue, actorType, actorID)
			// Review-first: in_review IS the code-review column on the Agora board,
			// so entering it summons the independent reviewer the same way a
			// tracker's Code Review column does. Self-gated on
			// AGORA_AUTO_REVIEW_ENABLED and needs a branch or PR to read.
			h.maybeRunReviewOnInReview(context.Background(), issue, actorType, actorID)
		})
	}

	// Shift-left QA prep on dev start: when a project opted into automatic QA,
	// a QA agent authors this issue's test cases so the gate later executes a
	// suite that is already sitting ready. Off the critical path — nothing waits
	// on it, and dev is never blocked by it. Self-gated on AGORA_AUTO_QA_ENABLED
	// and idempotent (skips when cases exist).
	//
	// It is NOT necessarily concurrent with dev, despite firing at dev start. In
	// local_directory mode the daemon holds a per-issue worktree lock, so this
	// task sits in `waiting_local_directory` until the dev task releases it —
	// observed live on EED-221. It runs genuinely parallel only where each task
	// gets its own checkout. Either way it is prep, not a gate: the worst case is
	// that the cases land later than intended and run_qa authors its own.
	if statusChanged && issue.Status == "in_progress" && prevIssue.Status != "in_progress" &&
		!orchestrationOwned {
		safeGo("autoGenTests:in_progress", func() {
			h.maybeGenTests(context.Background(), issue, actorType, actorID, true)
		})
	}

	// Cancel active tasks when the issue is cancelled by a user.
	// This is distinct from agent-managed status transitions — cancellation
	// is a user-initiated terminal action that should stop execution.
	if statusChanged && issue.Status == "cancelled" {
		h.cancelActiveOrchestrationForIssue(r.Context(), issue.ID, actorType, parseUUID(actorID))
		h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)
	}

	// Platform-driven parent notification: when this issue transitions into
	// `done` and has a parent, post a top-level system comment on the parent
	// (MUL-2538 — replaces the agent-prompt rule that caused self-mention
	// loops in PR #2918). The helper guards on transition + parent state and
	// fails best-effort.
	if statusChanged {
		h.notifyParentOfChildDone(r.Context(), prevIssue, issue, actorType, actorID)
	}

	// User-defined automations. Emitted from here — where the before/after is
	// known — rather than off the event bus, whose issue:updated payload cannot
	// say which field moved. Detached inside; a rule never delays this response.
	if statusChanged {
		h.emitAutomationEvent(r.Context(), AutomationEvent{
			Trigger: automationTriggerStatusChanged, Issue: issue,
			FromStatus: prevIssue.Status, ToStatus: issue.Status,
			ActorType: actorType, ActorID: actorID,
		})
	}
	if assigneeChanged {
		h.emitAutomationEvent(r.Context(), AutomationEvent{
			Trigger: automationTriggerAssigned, Issue: issue,
			ActorType: actorType, ActorID: actorID,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

// validateAssigneePair verifies the (assignee_type, assignee_id) pair refers
// to an existing entity in the workspace. For agent assignees it also rejects
// archived agents and runs the private-agent gate via canAccessPrivateAgent
// — assigning an issue is a task-producing surface, so it must use the same
// predicate as chat / @-mention / history. Agent callers (X-Agent-ID) bypass
// the gate so A2A flows can still hand work off to private agents.
//
// Returns (statusCode, errorMessage). statusCode == 0 means the pair is valid;
// callers should treat any non-zero status as a rejection and surface it back
// to the client.
func (h *Handler) validateAssigneePair(ctx context.Context, r *http.Request, workspaceID string, assigneeType pgtype.Text, assigneeID pgtype.UUID) (int, string) {
	// Both unset → unassigned issue, valid.
	if !assigneeType.Valid && !assigneeID.Valid {
		return 0, ""
	}
	// Exactly one of type/id provided → callers must always pair them.
	if assigneeType.Valid != assigneeID.Valid {
		return http.StatusBadRequest, "assignee_type and assignee_id must be provided together"
	}
	wsUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return http.StatusBadRequest, "invalid workspace_id"
	}
	switch assigneeType.String {
	case "member":
		if _, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
			UserID:      assigneeID,
			WorkspaceID: wsUUID,
		}); err != nil {
			return http.StatusBadRequest, "assignee_id does not refer to a member of this workspace"
		}
		return 0, ""
	case "agent":
		agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{
			ID:          assigneeID,
			WorkspaceID: wsUUID,
		})
		if err != nil {
			return http.StatusBadRequest, "assignee_id does not refer to an agent of this workspace"
		}
		if agent.ArchivedAt.Valid {
			return http.StatusBadRequest, "cannot assign to archived agent"
		}
		actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
		if !h.canAccessPrivateAgent(ctx, agent, actorType, actorID, workspaceID) {
			return http.StatusForbidden, "cannot assign to private agent"
		}
		return 0, ""
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
			ID:          assigneeID,
			WorkspaceID: wsUUID,
		})
		if err != nil {
			return http.StatusBadRequest, "assignee_id does not refer to a squad in this workspace"
		}
		if squad.ArchivedAt.Valid {
			return http.StatusBadRequest, "cannot assign to an archived squad"
		}
		leader, err := h.Queries.GetAgent(ctx, squad.LeaderID)
		if err != nil || leader.ArchivedAt.Valid {
			return http.StatusBadRequest, "squad leader is archived; cannot assign to this squad"
		}
		actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
		if !h.canAccessPrivateAgent(ctx, leader, actorType, actorID, workspaceID) {
			return http.StatusForbidden, "cannot assign to squad with private leader"
		}
		return 0, ""
	default:
		return http.StatusBadRequest, "assignee_type must be 'member', 'agent', or 'squad'"
	}
}

// enforceProjectSquadAssignee gates issue assignment by the project↔squad
// binding (project.squad_id). When a project is bound to a squad, "only that
// squad and its agents do that project's tasks": a squad assignee must BE the
// bound squad, and an agent assignee must be a member of it (or its leader).
// Human (member) assignees and unassigned issues are unconstrained — the
// binding governs the automated workforce, not people. No-op when the project
// has no binding, or there is no project / no assignee. Returns (status, msg)
// like validateAssigneePair: (0, "") allows.
func (h *Handler) enforceProjectSquadAssignee(ctx context.Context, projectID, wsUUID pgtype.UUID, assigneeType pgtype.Text, assigneeID pgtype.UUID) (int, string) {
	if !projectID.Valid || !assigneeType.Valid || !assigneeID.Valid {
		return 0, ""
	}
	if assigneeType.String == "member" {
		return 0, ""
	}
	project, err := h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{
		ID:          projectID,
		WorkspaceID: wsUUID,
	})
	if err != nil || !project.SquadID.Valid {
		return 0, ""
	}
	switch assigneeType.String {
	case "squad":
		if assigneeID.Bytes == project.SquadID.Bytes {
			return 0, ""
		}
		return http.StatusForbidden, "this project is bound to a different squad; assign its squad or one of its member agents"
	case "agent":
		isMember, err := h.Queries.IsSquadMember(ctx, db.IsSquadMemberParams{
			SquadID:    project.SquadID,
			MemberType: "agent",
			MemberID:   assigneeID,
		})
		if err == nil && isMember {
			return 0, ""
		}
		// The leader may not carry a squad_member row in every setup; accept it
		// explicitly so a project can always be driven by its squad's leader.
		if squad, err := h.Queries.GetSquad(ctx, project.SquadID); err == nil && assigneeID.Bytes == squad.LeaderID.Bytes {
			return 0, ""
		}
		return http.StatusForbidden, "this project is bound to a squad; only that squad's agents may be assigned"
	}
	return 0, ""
}

// shouldEnqueueAgentTask returns true when an issue creation or assignment
// should trigger the assigned agent. Backlog issues are skipped — backlog
// acts as a parking lot where issues can be pre-assigned without immediately
// triggering execution. Moving out of backlog is handled separately in
// UpdateIssue.
func (h *Handler) shouldEnqueueAgentTask(ctx context.Context, issue db.Issue) bool {
	if issue.Status == "backlog" {
		return false
	}
	return h.isAgentAssigneeReady(ctx, issue)
}

// shouldEnqueueOnComment returns true if a member comment on this issue should
// trigger the assigned agent. Fires for any status — comments are
// conversational and can happen at any stage, including after completion
// (e.g. follow-up questions on a done issue).
//
// Mirrors the private-agent gate that computeMentionedAgentCommentTriggers applies on the
// @mention path: once an owner/admin assigns a private agent to an issue, the
// agent's UUID is "welded" onto the issue and remains visible to every member
// who can view it. Without this check any of those members could dispatch a new
// task to the private agent simply by commenting (#3300).
func (h *Handler) shouldEnqueueOnComment(ctx context.Context, issue db.Issue, actorType, actorID string) bool {
	if !issue.AssigneeType.Valid || issue.AssigneeType.String != "agent" || !issue.AssigneeID.Valid {
		return false
	}
	agent, err := h.Queries.GetAgent(ctx, issue.AssigneeID)
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return false
	}
	if !h.canAccessPrivateAgent(ctx, agent, actorType, actorID, uuidToString(issue.WorkspaceID)) {
		return false
	}
	// Coalescing queue: allow enqueue when a task is running (so the agent
	// picks up new comments on the next cycle) but skip if this agent already
	// has a pending task (natural dedup for rapid-fire comments).
	hasPending, err := h.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: issue.ID,
		AgentID: issue.AssigneeID,
	})
	if err != nil || hasPending {
		return false
	}
	return true
}

// isAgentRunningOnIssue reports whether the calling agent's current task
// (identified by X-Task-ID) is running for the exact issue being promoted.
// That is the only true self-loop on backlog→active: the agent flipping
// the same issue its own task is executing for would immediately re-enqueue
// itself, complete the run, flip again, and so on.
//
// Same-agent cross-issue handoff (Agent A finishing a task on issue I1 then
// promoting issue I2 — even when I2 is also assigned to A) is NOT a loop
// and must fire; that is the documented serial sub-task chain. Member
// actors never match.
//
// X-Task-ID is guaranteed to be present and consistent when actorType is
// "agent": resolveActor demotes the actor to "member" otherwise (handler.go
// resolveActor). We still recheck defensively — a future caller could pass
// agent identity through a different path.
func (h *Handler) isAgentRunningOnIssue(r *http.Request, actorType string, issue db.Issue) bool {
	if actorType != "agent" {
		return false
	}
	taskIDStr := r.Header.Get("X-Task-ID")
	if taskIDStr == "" {
		return false
	}
	taskUUID, err := util.ParseUUID(taskIDStr)
	if err != nil {
		return false
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskUUID)
	if err != nil {
		return false
	}
	if !task.IssueID.Valid {
		return false
	}
	return uuidToString(task.IssueID) == uuidToString(issue.ID)
}

// isAgentAssigneeReady checks if an issue is assigned to an active agent
// with a valid runtime.
func (h *Handler) isAgentAssigneeReady(ctx context.Context, issue db.Issue) bool {
	if !issue.AssigneeType.Valid || issue.AssigneeType.String != "agent" || !issue.AssigneeID.Valid {
		return false
	}

	agent, err := h.Queries.GetAgent(ctx, issue.AssigneeID)
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return false
	}

	return true
}

func (h *Handler) DeleteIssue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	issue, ok := h.loadIssueForUser(w, r, id)
	if !ok {
		return
	}
	queries := h.Queries
	// Assistant deletion is narrower than the human UI. Hold the parent row
	// lock until deletion commits: FK inserts/reparents cannot add a child
	// between the final safety check and DELETE.
	var deleteTx pgx.Tx
	if exec := assistantExecutionFrom(r.Context()); exec != nil && exec.tool == assistant.ToolDeleteIssue {
		if !exec.authorized {
			writeError(w, http.StatusForbidden, "this action needs confirmation")
			return
		}
		var err error
		deleteTx, err = h.TxStarter.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not check deletion safety")
			return
		}
		defer deleteTx.Rollback(r.Context())
		var lockedID pgtype.UUID
		if err := deleteTx.QueryRow(r.Context(), `SELECT id FROM issue WHERE id=$1 AND workspace_id=$2 FOR UPDATE`, issue.ID, issue.WorkspaceID).Scan(&lockedID); err != nil {
			writeError(w, http.StatusConflict, "issue is no longer available")
			return
		}
		if err := checkAssistantIssueDeletion(r.Context(), deleteTx, requestUserID(r), issue.ID, issue.WorkspaceID); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		queries = h.Queries.WithTx(deleteTx)
	}

	h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)
	// Fail any linked autopilot runs before delete (ON DELETE SET NULL clears issue_id).
	queries.FailAutopilotRunsByIssue(r.Context(), issue.ID)

	// Collect all attachment URLs (issue-level + comment-level) before CASCADE delete.
	attachmentURLs, _ := queries.ListAttachmentURLsByIssueOrComments(r.Context(), issue.ID)

	err := queries.DeleteIssue(r.Context(), db.DeleteIssueParams{
		ID:          issue.ID,
		WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete issue")
		return
	}
	if deleteTx != nil {
		if err := deleteTx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit issue deletion")
			return
		}
	}

	h.deleteS3Objects(r.Context(), attachmentURLs)
	userID := requestUserID(r)
	actorType, actorID := h.resolveActor(r, userID, uuidToString(issue.WorkspaceID))
	// Always emit the resolved UUID — frontend caches key by UUID, so an
	// identifier-style payload ("MUL-123") would leave stale entries on
	// other clients after an identifier-path delete.
	resolvedID := uuidToString(issue.ID)
	h.publish(protocol.EventIssueDeleted, uuidToString(issue.WorkspaceID), actorType, actorID, map[string]any{"issue_id": resolvedID})
	slog.Info("issue deleted", append(logger.RequestAttrs(r), "issue_id", resolvedID, "workspace_id", uuidToString(issue.WorkspaceID))...)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Batch operations
// ---------------------------------------------------------------------------

type BatchUpdateIssuesRequest struct {
	IssueIDs []string           `json:"issue_ids"`
	Updates  UpdateIssueRequest `json:"updates"`
}

func (h *Handler) BatchUpdateIssues(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var req BatchUpdateIssuesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if len(req.IssueIDs) == 0 {
		writeError(w, http.StatusBadRequest, "issue_ids is required")
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	// Detect which fields in "updates" were explicitly set (including null).
	var rawTop map[string]json.RawMessage
	json.Unmarshal(bodyBytes, &rawTop)
	var rawUpdates map[string]json.RawMessage
	if raw, exists := rawTop["updates"]; exists {
		json.Unmarshal(raw, &rawUpdates)
	}

	// Short-circuit when no mutation field is present in `updates`. Without
	// this, the loop below runs N no-op UPDATEs (every if-guard skips, every
	// COALESCE preserves the existing value) and reports `{"updated": N}` —
	// the response cheerfully claims success while nothing changed. Most
	// real-world cases that hit this path are caller mistakes (status placed
	// at the top level, "update" misspelled as singular). Telling the truth
	// here — `{"updated": 0}` — keeps the wire shape stable while making the
	// count match reality. See jamshidtulaganov/agora#1660.
	hasMutation := req.Updates.Title != nil ||
		req.Updates.Description != nil ||
		req.Updates.Status != nil ||
		req.Updates.Priority != nil ||
		req.Updates.Position != nil
	if !hasMutation {
		for _, k := range []string{"assignee_type", "assignee_id", "start_date", "due_date", "parent_issue_id", "project_id"} {
			if _, ok := rawUpdates[k]; ok {
				hasMutation = true
				break
			}
		}
	}
	if !hasMutation {
		writeJSON(w, http.StatusOK, map[string]any{"updated": 0})
		return
	}

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	updated := 0
	// Resolve the actor once for the batch (used by the risk-tier sign-off gate).
	batchActorType, _ := h.resolveActor(r, userID, workspaceID)
	// Same write-side visibility gate as UpdateIssue: a restricted member's
	// batch silently skips issues they cannot see, exactly like an unknown id.
	batchRestrict := h.issueVisibilityRestriction(r)
	for _, issueID := range req.IssueIDs {
		issueUUID, err := util.ParseUUID(issueID)
		if err != nil {
			continue
		}
		prevIssue, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
			ID:          issueUUID,
			WorkspaceID: wsUUID,
		})
		if err != nil {
			continue
		}
		if h.issueAccessDeniedFor(r.Context(), batchRestrict, prevIssue) {
			continue
		}

		params := db.UpdateIssueParams{
			ID:            prevIssue.ID,
			AssigneeType:  prevIssue.AssigneeType,
			AssigneeID:    prevIssue.AssigneeID,
			StartDate:     prevIssue.StartDate,
			DueDate:       prevIssue.DueDate,
			ParentIssueID: prevIssue.ParentIssueID,
			ProjectID:     prevIssue.ProjectID,
		}

		if req.Updates.Title != nil {
			params.Title = pgtype.Text{String: *req.Updates.Title, Valid: true}
		}
		if req.Updates.Description != nil {
			params.Description = pgtype.Text{String: *req.Updates.Description, Valid: true}
		}
		if req.Updates.Status != nil {
			// Structural QA gate (batch-path mirror of UpdateIssue): a
			// squad-orchestrated issue can't skip in_review to done without qa:pass.
			target := *req.Updates.Status
			if newStatus, redirected := h.enforceQAGateBeforeDone(r.Context(), prevIssue, batchActorType, prevIssue.Status, target); redirected {
				target = newStatus
				slog.Info("qa-gate: redirected direct →done to →in_review (batch)",
					"issue_id", uuidToString(prevIssue.ID), "requested", *req.Updates.Status)
			}
			// Sprint-PR merge gate (batch-path mirror): hold done while the PR
			// into the sprint branch is unmerged.
			if newStatus, held := h.enforceSprintPRMergedBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); held {
				target = newStatus
			}
			// Design gate (batch-path mirror): a design-decomposed issue can't
			// reach done without a passing/skipped design verdict. Opt-in, dark.
			if newStatus, redirected := h.enforceDesignGateBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); redirected {
				target = newStatus
				slog.Info("design-gate: redirected direct →done to →in_review (batch)",
					"issue_id", uuidToString(prevIssue.ID), "requested", *req.Updates.Status)
			}
			if newStatus, redirected := h.enforceDesignLintGateBeforeDone(r.Context(), prevIssue, prevIssue.Status, target); redirected {
				target = newStatus
				slog.Info("design-lint-gate: redirected direct →done to →in_review (batch)",
					"issue_id", uuidToString(prevIssue.ID), "requested", *req.Updates.Status)
			}
			params.Status = pgtype.Text{String: target, Valid: true}
		}
		if req.Updates.Priority != nil {
			params.Priority = pgtype.Text{String: *req.Updates.Priority, Valid: true}
		}
		if req.Updates.Position != nil {
			params.Position = pgtype.Float8{Float64: *req.Updates.Position, Valid: true}
		}
		if _, ok := rawUpdates["assignee_type"]; ok {
			if req.Updates.AssigneeType != nil {
				params.AssigneeType = pgtype.Text{String: *req.Updates.AssigneeType, Valid: true}
			} else {
				params.AssigneeType = pgtype.Text{Valid: false}
			}
		}
		if _, ok := rawUpdates["assignee_id"]; ok {
			if req.Updates.AssigneeID != nil {
				assigneeUUID, err := util.ParseUUID(*req.Updates.AssigneeID)
				if err != nil {
					continue
				}
				params.AssigneeID = assigneeUUID
			} else {
				params.AssigneeID = pgtype.UUID{Valid: false}
			}
		}
		if _, ok := rawUpdates["start_date"]; ok {
			if req.Updates.StartDate != nil && *req.Updates.StartDate != "" {
				d, err := util.ParseCalendarDate(*req.Updates.StartDate)
				if err != nil {
					continue
				}
				params.StartDate = d
			} else {
				params.StartDate = pgtype.Date{Valid: false}
			}
		}
		if _, ok := rawUpdates["due_date"]; ok {
			if req.Updates.DueDate != nil && *req.Updates.DueDate != "" {
				d, err := util.ParseCalendarDate(*req.Updates.DueDate)
				if err != nil {
					continue
				}
				params.DueDate = d
			} else {
				params.DueDate = pgtype.Date{Valid: false}
			}
		}

		if _, ok := rawUpdates["parent_issue_id"]; ok {
			if req.Updates.ParentIssueID != nil {
				newParentID, err := util.ParseUUID(*req.Updates.ParentIssueID)
				if err != nil {
					continue
				}
				// Cannot set self as parent.
				if newParentID == prevIssue.ID {
					continue
				}
				// Validate parent exists in the same workspace.
				if _, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
					ID:          newParentID,
					WorkspaceID: prevIssue.WorkspaceID,
				}); err != nil {
					continue
				}
				// Cycle detection: walk up from the new parent to ensure we don't reach this issue.
				cycleDetected := false
				cursor := newParentID
				for depth := 0; depth < 10; depth++ {
					ancestor, err := h.Queries.GetIssue(r.Context(), cursor)
					if err != nil || !ancestor.ParentIssueID.Valid {
						break
					}
					if ancestor.ParentIssueID == prevIssue.ID {
						cycleDetected = true
						break
					}
					cursor = ancestor.ParentIssueID
				}
				if cycleDetected {
					continue
				}
				params.ParentIssueID = newParentID
			} else {
				params.ParentIssueID = pgtype.UUID{Valid: false}
			}
		}
		if _, ok := rawUpdates["project_id"]; ok {
			if req.Updates.ProjectID != nil {
				projectUUID, err := util.ParseUUID(*req.Updates.ProjectID)
				if err != nil {
					continue
				}
				// Same-workspace guard as UpdateIssue: skip this issue if the
				// project belongs to another tenant, else a batch could
				// re-point issues at a foreign project (cross-workspace stats
				// fold + qa_smoke_url leak via /qa-preview-url).
				if _, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{
					ID:          projectUUID,
					WorkspaceID: prevIssue.WorkspaceID,
				}); err != nil {
					continue
				}
				params.ProjectID = projectUUID
			} else {
				params.ProjectID = pgtype.UUID{Valid: false}
			}
		}

		// Validate the resulting assignee pair when this batch update touches
		// either assignee field. Skip the issue silently on failure.
		_, batchTouchedType := rawUpdates["assignee_type"]
		_, batchTouchedID := rawUpdates["assignee_id"]
		_, batchTouchedProject := rawUpdates["project_id"]
		if batchTouchedType || batchTouchedID {
			if status, _ := h.validateAssigneePair(r.Context(), r, workspaceID, params.AssigneeType, params.AssigneeID); status != 0 {
				continue
			}
		}
		// Project↔squad binding: skip the issue if the resulting assignee is not
		// allowed on a squad-bound project (assignee or project changed).
		if batchTouchedType || batchTouchedID || batchTouchedProject {
			if wsUUID, werr := util.ParseUUID(workspaceID); werr == nil {
				if status, _ := h.enforceProjectSquadAssignee(r.Context(), params.ProjectID, wsUUID, params.AssigneeType, params.AssigneeID); status != 0 {
					continue
				}
			}
		}

		// Same write path as UpdateIssue: lock, re-check visibility under the
		// lock, keep fields this batch does not set from the locked row, and
		// reconcile co-assignees in the same transaction.
		_, batchSetStart := rawUpdates["start_date"]
		_, batchSetDue := rawUpdates["due_date"]
		_, batchSetParent := rawUpdates["parent_issue_id"]
		txRes, _, err := h.updateIssueTx(r.Context(), prevIssue, params, batchRestrict, issueWriteFields{
			AssigneeType: batchTouchedType, AssigneeID: batchTouchedID, StartDate: batchSetStart, DueDate: batchSetDue,
			ParentIssueID: batchSetParent, ProjectID: batchTouchedProject,
		}, nil)
		if err != nil {
			slog.Warn("batch update issue failed", "issue_id", issueID, "error", err)
			continue
		}
		prevIssue = txRes.Prev
		issue := txRes.Issue

		prefix := h.getIssuePrefix(r.Context(), issue.WorkspaceID)
		resp := issueToResponse(issue, prefix)
		actorType, actorID := h.resolveActor(r, userID, workspaceID)
		orchestrationOwned := h.orchestrationOwnsIssuePipeline(r.Context(), issue.ID)

		assigneeChanged := (req.Updates.AssigneeType != nil || req.Updates.AssigneeID != nil) &&
			(prevIssue.AssigneeType.String != issue.AssigneeType.String || uuidToString(prevIssue.AssigneeID) != uuidToString(issue.AssigneeID))
		statusChanged := req.Updates.Status != nil && prevIssue.Status != issue.Status
		priorityChanged := req.Updates.Priority != nil && prevIssue.Priority != issue.Priority

		resp.AdditionalAssigneeIDs = &txRes.Final
		// prev_assignee_* and assignees_removed let the subscriber cleanup
		// and the realtime fanout find people this batch took off the issue.
		h.publish(protocol.EventIssueUpdated, workspaceID, actorType, actorID, map[string]any{
			"issue":              resp,
			"assignee_changed":   assigneeChanged,
			"status_changed":     statusChanged,
			"priority_changed":   priorityChanged,
			"prev_assignee_type": textToPtr(prevIssue.AssigneeType),
			"prev_assignee_id":   uuidToPtr(prevIssue.AssigneeID),
			"prev_status":        prevIssue.Status,
			"prev_priority":      prevIssue.Priority,
			"assignees_added":    txRes.Added,
			"assignees_removed":  txRes.Removed,
			"creator_type":       prevIssue.CreatorType,
			"creator_id":         uuidToString(prevIssue.CreatorID),
		})

		if assigneeChanged && !orchestrationOwned {
			h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)
			if h.shouldEnqueueAgentTask(r.Context(), issue) {
				h.TaskService.EnqueueTaskForIssue(r.Context(), issue)
			}
			if h.shouldEnqueueSquadLeaderOnAssign(r.Context(), issue) {
				h.enqueueSquadLeaderTask(r.Context(), issue, pgtype.UUID{}, actorType, actorID)
			}
		}

		// Trigger agent when moving out of backlog (batch). Mirrors the
		// single-update path above — agent actors are allowed so serial
		// sub-task chains work, and the same task-issue self-loop guard
		// prevents an agent from re-triggering itself on the same issue.
		if statusChanged && !assigneeChanged &&
			prevIssue.Status == "backlog" && issue.Status != "done" && issue.Status != "cancelled" &&
			!orchestrationOwned &&
			!h.isAgentRunningOnIssue(r, actorType, issue) {
			if h.isAgentAssigneeReady(r.Context(), issue) {
				h.TaskService.EnqueueTaskForIssue(r.Context(), issue)
			}
			if h.isSquadLeaderReady(r.Context(), issue) {
				h.enqueueSquadLeaderTask(r.Context(), issue, pgtype.UUID{}, actorType, actorID)
			}
		}

		// Auto knowledge-capture on completion (batch-path mirror of UpdateIssue).
		if statusChanged && issue.Status == "done" && prevIssue.Status != "done" {
			h.maybeEnqueueKnowledgeCapture(r.Context(), issue)
			h.maybePromoteTestCasesOnDone(r.Context(), issue)
		}

		// Fresh review cycle + opt-in QA gate (batch-path mirror of UpdateIssue).
		// See the single-update path for why the fan-out is gone.
		if statusChanged && issue.Status == "in_review" && prevIssue.Status != "in_review" && !orchestrationOwned {
			issueCopy := issue
			safeGo("freshReviewCycle:in_review:batch", func() {
				h.clearStaleQAGateLabels(context.Background(), issueCopy)
				h.maybeRunQAOnInReview(context.Background(), issueCopy, actorType, actorID)
			})
		}

		// Shift-left QA prep on dev start (batch-path mirror of UpdateIssue).
		if statusChanged && issue.Status == "in_progress" && prevIssue.Status != "in_progress" && !orchestrationOwned {
			issueCopy := issue
			safeGo("autoGenTests:in_progress:batch", func() {
				h.maybeGenTests(context.Background(), issueCopy, actorType, actorID, true)
			})
		}

		// Cancel active tasks when the issue is cancelled by a user.
		if statusChanged && issue.Status == "cancelled" {
			h.cancelActiveOrchestrationForIssue(r.Context(), issue.ID, actorType, parseUUID(actorID))
			h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)
		}

		// Platform-driven parent notification, mirrored from UpdateIssue
		// (MUL-2538). Best-effort; failure does not abort the batch.
		if statusChanged {
			h.notifyParentOfChildDone(r.Context(), prevIssue, issue, actorType, actorID)
		}

		updated++
	}

	slog.Info("batch update issues", append(logger.RequestAttrs(r), "count", updated)...)
	writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
}

type BatchDeleteIssuesRequest struct {
	IssueIDs []string `json:"issue_ids"`
}

func (h *Handler) BatchDeleteIssues(w http.ResponseWriter, r *http.Request) {
	var req BatchDeleteIssuesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if len(req.IssueIDs) == 0 {
		writeError(w, http.StatusBadRequest, "issue_ids is required")
		return
	}

	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	deleted := 0
	deleteRestrict := h.issueVisibilityRestriction(r)
	for _, issueID := range req.IssueIDs {
		issueUUID, err := util.ParseUUID(issueID)
		if err != nil {
			continue
		}
		issue, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
			ID:          issueUUID,
			WorkspaceID: wsUUID,
		})
		if err != nil {
			continue
		}
		// Same visibility gate as single delete: skip hidden issues exactly
		// like unknown ids.
		if h.issueAccessDeniedFor(r.Context(), deleteRestrict, issue) {
			continue
		}

		h.TaskService.CancelTasksForIssue(r.Context(), issue.ID)
		h.Queries.FailAutopilotRunsByIssue(r.Context(), issue.ID)

		// Collect attachment URLs before CASCADE delete to clean up S3 objects.
		attachmentURLs, _ := h.Queries.ListAttachmentURLsByIssueOrComments(r.Context(), issue.ID)

		if err := h.Queries.DeleteIssue(r.Context(), db.DeleteIssueParams{
			ID:          issue.ID,
			WorkspaceID: issue.WorkspaceID,
		}); err != nil {
			slog.Warn("batch delete issue failed", "issue_id", issueID, "error", err)
			continue
		}

		h.deleteS3Objects(r.Context(), attachmentURLs)

		// Always emit the resolved UUID — frontend caches key by UUID.
		actorType, actorID := h.resolveActor(r, userID, workspaceID)
		h.publish(protocol.EventIssueDeleted, workspaceID, actorType, actorID, map[string]any{"issue_id": uuidToString(issue.ID)})
		deleted++
	}

	slog.Info("batch delete issues", append(logger.RequestAttrs(r), "count", deleted)...)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}
