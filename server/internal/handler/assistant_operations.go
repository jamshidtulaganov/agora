package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/jamshidtulaganov/agora/server/internal/assistant"
	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
	"github.com/jamshidtulaganov/agora/server/pkg/protocol"
)

// CONFIRMATION BINDING — the authorization half of the assistant's write path.
//
// The rule this file exists to enforce (docs/agora-assistant-final-plan.md §3):
// a model-supplied `confirm: true` is NOT a human confirmation. It is a token
// the same model that wants the deletion also writes, so it proves nothing
// about a person having read what is about to happen. The only thing that does
// is an out-of-band gesture the model cannot produce: an authenticated HTTP
// request from the session's owner, arriving from a button in the transcript.
//
// The shape:
//
//	model calls delete_issue
//	  → the tool resolves its target under the usual read gate
//	  → assistantAwaitConfirmation persists a PENDING OPERATION with a summary
//	    built from that resolved data, and answers needs_confirmation
//	  → NOTHING has mutated; the run continues and the model relays the ask
//	  → the user presses Confirm
//	  → POST /operations/{id}/confirm re-checks ownership, expiry, single-use,
//	    then replays the STORED tool call through the same executor — which
//	    re-resolves the target, re-runs membership and the router's role
//	    middleware, and compares the target against the one that was confirmed
//	  → a role="tool" receipt message lands on the transcript and the normal
//	    assistant:message event fires
//
// Two records, two jobs — they are deliberately not one table:
//
//   - assistant_pending_operation (migration 198) is the PRE-AUTHORIZATION.
//     Written before anything happens, it holds intent, the exact arguments a
//     confirmation would authorize, the resolved target, and the state of the
//     human decision (pending / confirmed / rejected / expired). It is
//     single-use: the CAS in ResolveAssistantPendingOperation is what makes a
//     double-click execute once.
//   - assistant_operation (migration 197) is the EXECUTION RECEIPT. The run
//     loop writes one per mutating tool call with the outcome
//     (succeeded / failed / uncertain). A confirmed operation produces rows in
//     BOTH, and that is correct rather than duplicated: the first call is
//     recorded there as an attempt that was parked (its stored result is the
//     needs_confirmation payload), and the confirmed execution is recorded as a
//     second row, keyed to the run that asked, under tool_call_id "op_<id>".
//
// Nothing here trusts the model with anything: the tool name and arguments come
// from the stored row, never from the confirm request body.

// assistantPendingOperationTTL mirrors the DEFAULT on
// assistant_pending_operation.expires_at. A confirmation the user comes back to
// half an hour later is one they no longer remember the wording of, and the
// world it described has moved on.
const assistantPendingOperationTTL = 30 * time.Minute

// assistantReceiptTag prefixes the synthetic tool_call_id of a receipt message.
//
// A receipt is a role="tool" transcript row with no model tool_use behind it —
// the model asked once, hours ago, and a human answered with a button. The
// prefix guarantees the id can never collide with a provider-generated call id,
// and repairToolHistory (assistant/history.go) drops tool rows whose requesting
// turn is absent, so an unmatched receipt can never be sent to a provider as a
// dangling tool_result.
const assistantReceiptTag = "op_"

// ---------------------------------------------------------------------------
// The wire contract
// ---------------------------------------------------------------------------

// assistantOperationTarget is what the confirmation is ABOUT. It is pinned in
// the pending row and re-derived at execution time; a mismatch invalidates the
// confirmation rather than redirecting it at whatever now answers to the name.
type assistantOperationTarget struct {
	Type       string `json:"type"`
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
}

// assistantOperationPayload is the `operation` object of the needs_confirmation
// tool result, and the body of the confirm/reject/read endpoints.
//
// Kind and Items are the PLAN extension (see assistant_plans.go) and are
// present only on a plan operation: a single operation's payload is byte-for-
// byte what it always was, so nothing built against it has to learn about
// plans to keep working.
type assistantOperationPayload struct {
	ID            string                     `json:"id"`
	ToolName      string                     `json:"tool_name"`
	Summary       string                     `json:"summary"`
	WorkspaceSlug string                     `json:"workspace_slug"`
	Target        assistantOperationTarget   `json:"target"`
	Kind          string                     `json:"kind,omitempty"`
	Items         []assistantPlanItemPayload `json:"items,omitempty"`
	Status        string                     `json:"status,omitempty"`
	Outcome       *string                    `json:"outcome,omitempty"`
	CreatedAt     string                     `json:"created_at,omitempty"`
	ExpiresAt     string                     `json:"expires_at,omitempty"`
}

// assistantOperationPlan is what a destructive tool hands the seam once it has
// resolved its target and BEFORE it mutates anything.
type assistantOperationPlan struct {
	Tool      string
	Summary   string
	Workspace db.Workspace
	Target    assistantOperationTarget
}

// ---------------------------------------------------------------------------
// Per-execution state
// ---------------------------------------------------------------------------

type assistantExecutionKey struct{}
type assistantConfirmationKey struct{}

// assistantConfirmation is a consumed human authorization, carried into the
// executor by the confirm endpoint. It is created in exactly one place and
// never from anything a model or a request body said.
type assistantConfirmation struct {
	OperationID string
	ToolName    string
	UserID      string
	Target      assistantOperationTarget
}

// assistantExecution is the mutable state of one Execute call. It is a pointer
// in the context because two things deep in the call stack have to report
// upward through code that has no return path for them: the invoke helper
// noticing a dispatched request whose outcome is unknown, and the confirmation
// seam recording that this execution is authorized.
type assistantExecution struct {
	tool        string
	sessionID   string
	destructive bool
	confirmed   *assistantConfirmation
	// authorized flips only after assistantAwaitConfirmation has checked the
	// confirmation against THIS tool, THIS caller and THIS target.
	authorized bool
	// uncertain is non-empty when a mutation was dispatched and its outcome
	// could not be established. It names what to go and look at.
	uncertain string
	// dispatched is set at the one gateway into a real HTTP handler. Errors
	// after this point require checking the handler's response before deciding
	// whether an effect may have landed.
	dispatched     bool
	responseStatus int
}

func withAssistantConfirmation(ctx context.Context, c *assistantConfirmation) context.Context {
	return context.WithValue(ctx, assistantConfirmationKey{}, c)
}

func assistantConfirmationFrom(ctx context.Context) *assistantConfirmation {
	c, _ := ctx.Value(assistantConfirmationKey{}).(*assistantConfirmation)
	return c
}

func withAssistantExecution(ctx context.Context, e *assistantExecution) context.Context {
	return context.WithValue(ctx, assistantExecutionKey{}, e)
}

func assistantExecutionFrom(ctx context.Context) *assistantExecution {
	e, _ := ctx.Value(assistantExecutionKey{}).(*assistantExecution)
	return e
}

// ---------------------------------------------------------------------------
// The seam every destructive tool calls
// ---------------------------------------------------------------------------

// assistantAwaitConfirmation is the one gate between a resolved destructive
// intent and the mutation that carries it out.
//
// Contract for callers: invoke it AFTER resolving the target (so the summary
// names the real thing) and BEFORE the first write. Then
//
//	out, err := h.assistantAwaitConfirmation(ctx, caller, raw, plan)
//	if out != nil || err != nil {
//	    return out, err
//	}
//
// A nil/nil answer means a human authorization is bound to exactly this call
// and the tool may proceed. Anything else is the tool's answer: the
// needs_confirmation payload, or a refusal.
//
// Forgetting the call is not a silent hole: assistantInvokeAs refuses to
// dispatch any handler for a destructive tool that has not passed through here
// (see the backstop there), and the meta-test over DestructiveTools fails.
func (h *Handler) assistantAwaitConfirmation(
	ctx context.Context,
	caller assistantCaller,
	args json.RawMessage,
	plan assistantOperationPlan,
) (json.RawMessage, error) {
	exec := assistantExecutionFrom(ctx)
	if exec == nil {
		// Execute always installs one. Reaching this means a tool was called
		// around the executor, which must never be allowed to mutate.
		return nil, errors.New("this action cannot run outside the assistant executor")
	}

	if confirmed := exec.confirmed; confirmed != nil {
		if confirmed.ToolName != plan.Tool || confirmed.UserID != caller.ID {
			return nil, errors.New("that confirmation does not authorize this action")
		}
		if confirmed.Target != plan.Target {
			// §3: "Changed targets or material argument changes invalidate old
			// confirmation." The user read a card naming one thing; executing
			// against another is exactly the failure this whole file exists to
			// make impossible.
			return nil, fmt.Errorf(
				"the %s changed since this was confirmed (it now reads %q, the confirmation was for %q) — ask again",
				plan.Target.Type, assistantTargetLabel(plan.Target), assistantTargetLabel(confirmed.Target))
		}
		exec.authorized = true
		return nil, nil
	}

	sessionUUID, err := util.ParseUUID(exec.sessionID)
	if err != nil {
		// No conversation means no transcript to render a card in, so there is
		// nowhere for the user to authorize this. Refusing is the only honest
		// answer; executing would be the unconfirmed delete this replaces.
		return nil, errors.New(plan.Tool + " needs a conversation to ask for confirmation in")
	}

	arguments := args
	if len(arguments) == 0 || !json.Valid(arguments) {
		arguments = json.RawMessage(`{}`)
	}
	target, err := json.Marshal(plan.Target)
	if err != nil {
		return nil, errors.New("could not describe what would be changed")
	}

	op, err := h.Queries.CreateAssistantPendingOperation(ctx, db.CreateAssistantPendingOperationParams{
		RunID:       h.assistantActiveRun(ctx, sessionUUID),
		SessionID:   sessionUUID,
		UserID:      caller.UUID,
		ToolName:    plan.Tool,
		Arguments:   arguments,
		Summary:     plan.Summary,
		WorkspaceID: plan.Workspace.ID,
		Target:      target,
	})
	if err != nil {
		slog.Warn("assistant: persist pending operation failed", "tool", plan.Tool, "error", err)
		return nil, errors.New("could not prepare that action for confirmation")
	}

	return json.Marshal(map[string]any{
		"status":    assistant.StatusNeedsConfirmation,
		"operation": assistantOperationPayloadFor(op, plan.Workspace.Slug),
	})
}

// assistantTargetLabel is how a target reads in a sentence.
func assistantTargetLabel(t assistantOperationTarget) string {
	switch {
	case t.Identifier != "" && t.Title != "":
		return t.Identifier + " " + t.Title
	case t.Title != "":
		return t.Title
	default:
		return t.Identifier
	}
}

// assistantOperationOutcomeTTL is how long a claimed operation may sit without
// an outcome before a reader is told the truth: nobody knows what it did.
//
// It has to clear the executor's own ceiling — one tool call is bounded at
// assistant.ToolCallTimeout — so a confirm that is merely SLOW is never
// reported as uncertain. Past that, the only honest answer is "inspect it".
const assistantOperationOutcomeTTL = assistant.ToolCallTimeout + 45*time.Second

// assistantOperationOutcomeWindow is the same ceiling, widened for a PLAN: a
// plan is a sequence of up to MaxPlanItems tool calls, so the single-call
// budget above would report a plan that is merely still running as uncertain —
// a lie in the other direction.
func assistantOperationOutcomeWindow(op db.AssistantPendingOperation) time.Duration {
	if op.ToolName == assistant.ToolProposePlan {
		return assistantPlanTotalTimeout + 45*time.Second
	}
	return assistantOperationOutcomeTTL
}

// assistantOperationDisplayStatus is the status a READER is entitled to, which
// is not always the one in the status column.
//
// Two states are evaluated at read time rather than by a sweeper, for the same
// reason: the row only has to stop lying when somebody actually looks.
//
//   - pending past expires_at            → "expired"
//   - confirmed, claimed, still no
//     outcome, and older than the TTL    → "uncertain"
//
// The second is the crash window. `status` records the HUMAN DECISION and is
// claimed before dispatch, so it says "confirmed" the instant a person clicks —
// it can never say whether the work happened. `outcome` is what says that, and
// its absence past the TTL means the answer was lost. The operation is NOT
// replayed on the strength of this: the row is out of 'pending', so a second
// confirm still matches no row and still 409s.
func assistantOperationDisplayStatus(op db.AssistantPendingOperation, now time.Time) string {
	if op.Status == "pending" && op.ExpiresAt.Valid && !op.ExpiresAt.Time.After(now) {
		return "expired"
	}
	if op.Status != "confirmed" {
		return op.Status
	}
	if op.Outcome.Valid {
		if op.Outcome.String == "uncertain" {
			return "uncertain"
		}
		return op.Status
	}
	if op.ExecutingAt.Valid && now.Sub(op.ExecutingAt.Time) > assistantOperationOutcomeWindow(op) {
		return "uncertain"
	}
	return op.Status
}

func assistantOperationPayloadFor(op db.AssistantPendingOperation, workspaceSlug string) assistantOperationPayload {
	payload := assistantOperationPayload{
		ID:            uuidToString(op.ID),
		ToolName:      op.ToolName,
		Summary:       op.Summary,
		WorkspaceSlug: workspaceSlug,
		Status:        assistantOperationDisplayStatus(op, time.Now()),
		CreatedAt:     timestampToString(op.CreatedAt),
		ExpiresAt:     timestampToString(op.ExpiresAt),
	}
	if op.Outcome.Valid {
		payload.Outcome = &op.Outcome.String
	}
	// A target that no longer parses renders as an empty one rather than
	// failing the read: the summary still says what the operation was.
	_ = json.Unmarshal(op.Target, &payload.Target)
	// A plan carries its rows, so a transcript reloaded hours later renders the
	// same checklist the user was looking at when they walked away.
	if op.ToolName == assistant.ToolProposePlan {
		payload.Kind = assistantPlanKind
		payload.Items = assistantPlanCardItems(op)
	}
	return payload
}

// assistantActiveRun links a pending operation to the run that proposed it, so
// the execution receipt can be filed against that run. Best-effort: a tool
// executed outside a run (a test, a future non-conversational caller) simply
// gets a NULL run_id.
func (h *Handler) assistantActiveRun(ctx context.Context, sessionUUID pgtype.UUID) pgtype.UUID {
	if h.DB == nil {
		return pgtype.UUID{}
	}
	var runID string
	err := h.DB.QueryRow(ctx,
		`SELECT id::text FROM assistant_run WHERE session_id=$1 AND status IN ('queued','running') ORDER BY created_at DESC LIMIT 1`,
		sessionUUID).Scan(&runID)
	if err != nil {
		return pgtype.UUID{}
	}
	parsed, err := util.ParseUUID(runID)
	if err != nil {
		return pgtype.UUID{}
	}
	return parsed
}

// ---------------------------------------------------------------------------
// Endpoints
// ---------------------------------------------------------------------------

// loadAssistantPendingOperation resolves an operation the caller owns.
//
// Someone else's operation is reported as NOT FOUND rather than forbidden, for
// the same reason a session is: these rows are user-private, and acknowledging
// one exists would already leak that a teammate was about to delete something.
func (h *Handler) loadAssistantPendingOperation(w http.ResponseWriter, r *http.Request, userID string) (db.AssistantPendingOperation, bool) {
	opUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "assistant operation id")
	if !ok {
		return db.AssistantPendingOperation{}, false
	}
	op, err := h.Queries.GetAssistantPendingOperation(r.Context(), opUUID)
	if err != nil {
		writeError(w, http.StatusNotFound, "assistant operation not found")
		return db.AssistantPendingOperation{}, false
	}
	if uuidToString(op.UserID) != userID {
		writeError(w, http.StatusNotFound, "assistant operation not found")
		return db.AssistantPendingOperation{}, false
	}
	// Read-time expiry. There is no sweeper: an operation nobody looks at
	// again never needs a status, and the CAS in ResolveAssistantPendingOperation
	// refuses an expired row anyway. Recording it here just stops the row from
	// reporting "pending" forever once somebody has asked.
	if op.Status == "pending" && op.ExpiresAt.Valid && !op.ExpiresAt.Time.After(time.Now()) {
		if err := h.Queries.ExpireAssistantPendingOperation(r.Context(), op.ID); err != nil {
			slog.Warn("assistant: expire pending operation failed", "operation_id", uuidToString(op.ID), "error", err)
		}
		op.Status = "expired"
	}
	return op, true
}

// assistantOperationWorkspaceSlug resolves the slug for the card. An empty
// string is a fine answer — the summary is what the user reads.
func (h *Handler) assistantOperationWorkspaceSlug(ctx context.Context, op db.AssistantPendingOperation) string {
	if !op.WorkspaceID.Valid {
		return ""
	}
	ws, err := h.Queries.GetWorkspace(ctx, op.WorkspaceID)
	if err != nil {
		return ""
	}
	return ws.Slug
}

// GetAssistantOperation reports the current state of one pending operation, so
// a transcript reloaded hours later renders a live card as live and a spent one
// as spent.
func (h *Handler) GetAssistantOperation(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	op, ok := h.loadAssistantPendingOperation(w, r, userID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, assistantOperationPayloadFor(op, h.assistantOperationWorkspaceSlug(r.Context(), op)))
}

// ListAssistantSessionOperations lists the confirmation cards of one session.
func (h *Handler) ListAssistantSessionOperations(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	session, ok := h.loadAssistantSessionForUser(w, r, userID)
	if !ok {
		return
	}
	ops, err := h.Queries.ListAssistantPendingOperations(r.Context(), db.ListAssistantPendingOperationsParams{
		SessionID: session.ID,
		Limit:     assistantSessionListLimit,
	})
	if err != nil {
		slog.Warn("assistant: list pending operations failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list assistant operations")
		return
	}
	resp := make([]assistantOperationPayload, 0, len(ops))
	for _, op := range ops {
		// Expiry and the lost-outcome window are both evaluated by
		// assistantOperationPayloadFor, so the list cannot drift from the card.
		resp = append(resp, assistantOperationPayloadFor(op, h.assistantOperationWorkspaceSlug(r.Context(), op)))
	}
	writeJSON(w, http.StatusOK, resp)
}

// AssistantOperationResponse is what confirm answers with: the operation in its
// new state plus the receipt message that landed on the transcript.
//
// Status and Items are the PLAN half of the contract — the per-row outcomes, in
// the order they were proposed. They are absent for a single operation, whose
// answer is unchanged.
type AssistantOperationResponse struct {
	Operation assistantOperationPayload `json:"operation"`
	Message   AssistantMessageResponse  `json:"message"`
	Status    string                    `json:"status,omitempty"`
	Items     []assistantPlanItemResult `json:"items,omitempty"`
}

// ConfirmAssistantOperation is the human authorization, and the only path that
// executes a destructive assistant tool.
//
// The claim happens BEFORE the execution, and deliberately: the status column
// records the HUMAN DECISION, not the outcome. Claiming first is what makes a
// double-click, a retried request or two open tabs execute exactly once; the
// outcome of the execution lives in the receipt message and in the durable
// assistant_operation row. A confirmation that was consumed by a failed
// execution is spent — the user asks again and gets a fresh card, which is the
// correct behaviour for an authorization that must never be replayable.
func (h *Handler) ConfirmAssistantOperation(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	op, ok := h.loadAssistantPendingOperation(w, r, userID)
	if !ok {
		return
	}
	if op.Status != "pending" {
		// The DISPLAY status, so an operation whose first execution lost its
		// answer says so instead of a flat "already confirmed" — the user has
		// to be told to inspect, not told it is done.
		writeError(w, http.StatusConflict, assistantOperationStateMessage(assistantOperationDisplayStatus(op, time.Now())))
		return
	}
	// A stored review run cannot be turned into a write by clicking an old or
	// malformed card. Apply the origin run's policy BEFORE claiming any action.
	if op.RunID.Valid {
		var mode assistant.RunMode
		if err := h.DB.QueryRow(r.Context(), `SELECT COALESCE(context_snapshot->>'mode','assist') FROM assistant_run WHERE id=$1 AND user_id=$2 AND session_id=$3`, op.RunID, userID, op.SessionID).Scan(&mode); err != nil {
			writeError(w, http.StatusConflict, "could not verify this action's originating run")
			return
		}
		if err := assistant.CheckRunTool(assistant.WithRunMode(r.Context(), mode), op.ToolName); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
	}

	// STEP 0 — the OPTIONAL body, read before the claim so a request the server
	// cannot make sense of never spends the authorization. An absent or empty
	// body is what every existing client sends and means "run everything".
	body, ok := assistantConfirmBody(w, r)
	if !ok {
		return
	}
	if op.ToolName == assistant.ToolProposePlan {
		h.confirmAssistantPlan(w, r, userID, op, body)
		return
	}
	if len(body.SkippedItems) > 0 {
		writeError(w, http.StatusBadRequest, "skipped_items applies to a plan; this operation is a single action")
		return
	}

	// STEP 1 — claim. Single-use, and it stamps executing_at in the same
	// statement, so "a human authorized this and it was handed to the executor"
	// is durable BEFORE anything is dispatched.
	claimed, err := h.claimAssistantOperation(r.Context(), op.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusConflict, "this action is no longer waiting for confirmation")
			return
		}
		slog.Error("assistant: claim confirmed operation failed", "operation_id", uuidToString(op.ID), "error", err)
		writeError(w, http.StatusInternalServerError, "could not prepare this action for execution")
		return
	}

	var target assistantOperationTarget
	_ = json.Unmarshal(claimed.Target, &target)
	execution := &assistantExecution{}
	execCtx, cancelExec := context.WithTimeout(r.Context(), assistant.ToolCallTimeout)
	defer cancelExec()
	ctx := withAssistantExecution(withAssistantConfirmation(execCtx, &assistantConfirmation{
		OperationID: uuidToString(claimed.ID),
		ToolName:    claimed.ToolName,
		UserID:      userID,
		Target:      target,
	}), execution)

	// STEP 3 — execute, through the SAME executor the run loop uses:
	// membership, the non-owner visibility gate and the router's role
	// middleware all run again, against the roles the caller holds NOW. A
	// member demoted between the ask and the click is refused here, by the
	// product's own refusal.
	result, execErr := h.Execute(ctx, userID, uuidToString(claimed.SessionID), claimed.ToolName, claimed.Arguments)
	// Start the detached receipt budget after execution, so a slow but bounded
	// tool cannot consume it. A closed browser request cannot cancel this write.
	persist, cancelPersist := assistantReceiptContext(r.Context())
	defer cancelPersist()

	slug := h.assistantOperationWorkspaceSlug(persist, claimed)
	possiblyAffected := execution.dispatched && (execution.responseStatus < http.StatusBadRequest || execution.responseStatus >= http.StatusInternalServerError)
	toolResult := result
	if execErr != nil {
		if possiblyAffected {
			toolResult = assistantUncertainResult(claimed.ToolName + " was dispatched but returned an error; inspect the target before trying again")
		} else {
			toolResult = assistantOperationRefusal(claimed, slug, execErr)
		}
	}

	// STEP 4 — the outcome, in the order a reader needs it: the durable
	// receipt and the pending row's own outcome first (they are what a later
	// GET reads), then the transcript message. An outcome that stays NULL past
	// the TTL is reported as uncertain, which is exactly right if this process
	// dies here.
	outcome := assistantExecutionOutcome(toolResult, execErr, possiblyAffected)
	h.recordAssistantExecutionReceipt(persist, claimed, toolResult, execErr, outcome)
	if _, oerr := h.Queries.RecordAssistantPendingOperationOutcome(persist, db.RecordAssistantPendingOperationOutcomeParams{
		ID:      claimed.ID,
		Outcome: strToText(outcome),
	}); oerr != nil {
		slog.Error("assistant: persist operation outcome failed",
			"operation_id", uuidToString(claimed.ID), "error", oerr)
	} else {
		claimed.Outcome = strToText(outcome)
	}

	message, ok := h.recordAssistantOperationMessage(persist, claimed, toolResult)
	if !ok {
		writeError(w, http.StatusInternalServerError, "the action ran but its receipt could not be saved")
		return
	}

	if execErr != nil {
		if outcome == "uncertain" {
			writeError(w, http.StatusConflict, "the action may have taken effect; inspect the target before trying again")
			return
		}
		writeError(w, http.StatusConflict, execErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, AssistantOperationResponse{
		Operation: assistantOperationPayloadFor(claimed, slug),
		Message:   message,
	})
}

// assistantReceiptPersistTimeout bounds the post-dispatch writes. They run on a
// context detached from the request, so they need a ceiling of their own.
const assistantReceiptPersistTimeout = 5 * time.Second

func assistantReceiptContext(request context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(request), assistantReceiptPersistTimeout)
}

// assistantExecutionOutcome is the three-way verdict both receipt records use.
func assistantExecutionOutcome(result json.RawMessage, execErr error, dispatched bool) string {
	switch {
	case assistantResultStatus(result) == assistant.StatusUncertain:
		return "uncertain"
	case execErr != nil && dispatched:
		return "uncertain"
	case execErr != nil:
		return "failed"
	}
	return "succeeded"
}

// claimAssistantOperation commits the single-use authorization and durable
// execution intent together. An intent write failure rolls back the claim, so
// nothing can dispatch without an inspectable record. The pending row itself
// remains the independent recovery record when the proposing run is terminal
// or absent; a run-linked receipt is additional evidence, never its only home.
func (h *Handler) claimAssistantOperation(ctx context.Context, id pgtype.UUID) (db.AssistantPendingOperation, error) {
	if h.TxStarter == nil {
		return db.AssistantPendingOperation{}, errors.New("assistant transaction unavailable")
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return db.AssistantPendingOperation{}, err
	}
	defer tx.Rollback(ctx)
	claimed, err := db.New(tx).ResolveAssistantPendingOperation(ctx, db.ResolveAssistantPendingOperationParams{ID: id, Status: "confirmed"})
	if err != nil {
		return db.AssistantPendingOperation{}, err
	}
	if claimed.RunID.Valid {
		tag, err := tx.Exec(ctx, `INSERT INTO assistant_operation (run_id,tool_call_id,tool_name,arguments,status) VALUES ($1,$2,$3,$4,'pending') ON CONFLICT (run_id,tool_call_id) DO NOTHING`, claimed.RunID, assistantReceiptTag+uuidToString(claimed.ID), claimed.ToolName, claimed.Arguments)
		if err != nil {
			return db.AssistantPendingOperation{}, err
		}
		if tag.RowsAffected() != 1 {
			return db.AssistantPendingOperation{}, errors.New("assistant execution intent already exists")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return db.AssistantPendingOperation{}, err
	}
	return claimed, nil
}

// RejectAssistantOperation is Cancel. Nothing ran, and the transcript says so
// in the same place the card is, so a conversation reread later cannot be
// mistaken for one where the deletion went ahead.
func (h *Handler) RejectAssistantOperation(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	op, ok := h.loadAssistantPendingOperation(w, r, userID)
	if !ok {
		return
	}
	if op.Status != "pending" {
		// The DISPLAY status, so an operation whose first execution lost its
		// answer says so instead of a flat "already confirmed" — the user has
		// to be told to inspect, not told it is done.
		writeError(w, http.StatusConflict, assistantOperationStateMessage(assistantOperationDisplayStatus(op, time.Now())))
		return
	}
	rejected, err := h.Queries.ResolveAssistantPendingOperation(r.Context(), db.ResolveAssistantPendingOperationParams{
		ID:     op.ID,
		Status: "rejected",
	})
	if err != nil {
		writeError(w, http.StatusConflict, "this action is no longer waiting for confirmation")
		return
	}

	slug := h.assistantOperationWorkspaceSlug(r.Context(), rejected)
	cancelled, merr := json.Marshal(map[string]any{
		"status":    "cancelled",
		"cancelled": true,
		"operation": assistantOperationPayloadFor(rejected, slug),
		"note":      "The user cancelled this action. Nothing was changed. Do not call the tool again unless they ask.",
	})
	if merr != nil {
		writeError(w, http.StatusInternalServerError, "failed to cancel the action")
		return
	}
	if _, ok := h.recordAssistantOperationMessage(r.Context(), rejected, cancelled); !ok {
		writeError(w, http.StatusInternalServerError, "failed to cancel the action")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func assistantOperationStateMessage(status string) string {
	switch status {
	case "confirmed":
		return "this action was already confirmed"
	case "rejected":
		return "this action was already cancelled"
	case "expired":
		return "this confirmation has expired — ask the assistant again"
	case "uncertain":
		return "this action was already confirmed and its outcome was never recorded — check whether it took effect before asking again"
	default:
		return "this action is no longer waiting for confirmation"
	}
}

// assistantOperationRefusal is the transcript row for a confirmed operation the
// executor then refused. It carries no receipt: nothing happened.
func assistantOperationRefusal(op db.AssistantPendingOperation, slug string, execErr error) json.RawMessage {
	out, err := json.Marshal(map[string]any{
		"error":     execErr.Error(),
		"confirmed": true,
		"operation": assistantOperationPayloadFor(op, slug),
	})
	if err != nil {
		return json.RawMessage(`{"error":"the confirmed action could not be carried out"}`)
	}
	return out
}

// recordAssistantOperationMessage persists the role="tool" receipt and fires
// the same assistant:message event a tool answer inside a run fires, so every
// open client renders it without knowing this path exists.
func (h *Handler) recordAssistantOperationMessage(ctx context.Context, op db.AssistantPendingOperation, toolResult json.RawMessage) (AssistantMessageResponse, bool) {
	if len(toolResult) == 0 {
		toolResult = json.RawMessage(`{}`)
	}
	message, err := h.Queries.CreateAssistantMessage(ctx, db.CreateAssistantMessageParams{
		SessionID:  op.SessionID,
		Role:       "tool",
		Content:    string(toolResult),
		ToolCallID: strToText(assistantReceiptTag + uuidToString(op.ID)),
		ToolName:   strToText(op.ToolName),
		ToolResult: toolResult,
	})
	if err != nil {
		slog.Error("assistant: persist operation receipt failed",
			"operation_id", uuidToString(op.ID), "tool", op.ToolName, "error", err)
		return AssistantMessageResponse{}, false
	}
	resp := assistantMessageToResponse(message)
	if h.Bus != nil {
		h.Bus.Publish(events.Event{
			Type:      protocol.EventAssistantMessage,
			ActorType: "member",
			ActorID:   uuidToString(op.UserID),
			Payload: protocol.AssistantMessagePayload{
				UserID:    uuidToString(op.UserID),
				SessionID: uuidToString(op.SessionID),
				RunID:     uuidToString(op.RunID),
				MessageID: resp.ID,
				Role:      "tool",
				ToolName:  op.ToolName,
				CreatedAt: resp.CreatedAt,
			},
		})
	}
	return resp, true
}

// recordAssistantExecutionReceipt files the outcome on assistant_operation —
// the DURABLE receipt table from migration 197 — against the run that proposed
// the operation. Best-effort and never fatal: the transcript message above is
// the user-visible record, this row is the recovery one.
//
// It is a SECOND row, not an edit of the one the run loop wrote when the model
// first called the tool. That first row's stored result is the
// needs_confirmation payload — an attempt that was parked — and overwriting it
// would erase the fact that the model asked before a human answered.
func (h *Handler) recordAssistantExecutionReceipt(ctx context.Context, op db.AssistantPendingOperation, result json.RawMessage, execErr error, outcome string) {
	if h.DB == nil || !op.RunID.Valid {
		return
	}
	var errText any
	if execErr != nil {
		errText = execErr.Error()
	}
	if _, err := h.DB.Exec(ctx, `
		INSERT INTO assistant_operation (run_id, tool_call_id, tool_name, arguments, status, result, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (run_id, tool_call_id) DO UPDATE
		SET status = EXCLUDED.status, result = EXCLUDED.result, error = EXCLUDED.error, updated_at = now()
	`, op.RunID, assistantReceiptTag+uuidToString(op.ID), op.ToolName, op.Arguments, outcome, result, errText); err != nil {
		slog.Warn("assistant: persist execution receipt failed",
			"operation_id", uuidToString(op.ID), "error", err)
	}
}

// assistantResultStatus reads the top-level "status" of a tool result, if any.
func assistantResultStatus(result json.RawMessage) string {
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		return ""
	}
	return out.Status
}

// ---------------------------------------------------------------------------
// Receipts on ordinary mutations
// ---------------------------------------------------------------------------

// assistantToolTargets names the kind of thing each mutating tool acts on.
//
// It is the only per-tool knowledge the receipt builder has; everything else is
// read out of the answer the tool already returns, so a tool that changes its
// response shape degrades to a thinner receipt rather than a wrong one.
var assistantToolTargets = map[string]string{
	assistant.ToolCreateIssue:                   "issue",
	assistant.ToolUpdateIssue:                   "issue",
	assistant.ToolCommentIssue:                  "issue",
	assistant.ToolArchiveIssue:                  "issue",
	assistant.ToolAddIssueLabel:                 "issue",
	assistant.ToolRemoveIssueLabel:              "issue",
	assistant.ToolMoveIssueToSprint:             "issue",
	assistant.ToolSubscribeIssue:                "issue",
	assistant.ToolDeleteIssue:                   "issue",
	assistant.ToolCreateProject:                 "project",
	assistant.ToolUpdateProject:                 "project",
	assistant.ToolDeleteProject:                 "project",
	assistant.ToolCreateProjectStatus:           "project",
	assistant.ToolRenameProjectStatus:           "project",
	assistant.ToolSetProjectStatusVisibility:    "project",
	assistant.ToolDeleteProjectStatus:           "project",
	assistant.ToolCreateSprint:                  "sprint",
	assistant.ToolDeleteSprint:                  "sprint",
	assistant.ToolUpdateSprint:                  "sprint",
	assistant.ToolCreateSquad:                   "squad",
	assistant.ToolUpdateSquad:                   "squad",
	assistant.ToolDeleteSquad:                   "squad",
	assistant.ToolUpdateAutomation:              "automation",
	assistant.ToolCreateKnowledge:               "knowledge document",
	assistant.ToolUpdateKnowledge:               "knowledge document",
	assistant.ToolReprocessKnowledge:            "knowledge document",
	assistant.ToolDeleteKnowledge:               "knowledge document",
	assistant.ToolCreateLabel:                   "label",
	assistant.ToolDeleteLabel:                   "label",
	assistant.ToolUpdateComment:                 "comment",
	assistant.ToolResolveComment:                "comment",
	assistant.ToolDeleteComment:                 "comment",
	assistant.ToolCreateAgent:                   "agent",
	assistant.ToolUpdateAgent:                   "agent",
	assistant.ToolAttachSkillToAgent:            "agent",
	assistant.ToolAddSkill:                      "skill",
	assistant.ToolInviteMember:                  "member",
	assistant.ToolUpdateMemberRole:              "member",
	assistant.ToolRemoveMember:                  "member",
	assistant.ToolCreateWorkspace:               "workspace",
	assistant.ToolUpdateWorkspace:               "workspace",
	assistant.ToolLeaveWorkspace:                "workspace",
	assistant.ToolDeleteWorkspace:               "workspace",
	assistant.ToolCreateAutopilot:               "autopilot",
	assistant.ToolUpdateAutopilot:               "autopilot",
	assistant.ToolRunAutopilotNow:               "autopilot",
	assistant.ToolCreateAutomation:              "automation",
	assistant.ToolSetAutomationEnabled:          "automation",
	assistant.ToolDeleteAutomation:              "automation",
	assistant.ToolMarkInboxRead:                 "inbox",
	assistant.ToolUpdateMySettings:              "settings",
	assistant.ToolUpdateSidebar:                 "sidebar",
	assistant.ToolUpdateNotificationPreferences: "notifications",
	assistant.ToolPinItem:                       "item",
	assistant.ToolCreateArtifact:                "artifact",
	assistant.ToolUpdateArtifact:                "artifact",
}

// assistantAttachReceipt answers the user's second question — "what did you
// change?" — in the tool result itself, so the UI and the model both read the
// same record instead of re-deriving it from prose.
//
// It runs at the Execute seam rather than in forty tools, and it invents
// nothing: the action is the tool name, the target and links come out of the
// fields the tool already returned, and effects are only the state flips the
// response actually encodes.
func assistantAttachReceipt(tool string, result json.RawMessage) json.RawMessage {
	var out map[string]any
	if err := json.Unmarshal(result, &out); err != nil || out == nil {
		return result
	}
	// Nothing happened yet (or may not have happened): a receipt would be a lie.
	switch assistantResultStatus(result) {
	case assistant.StatusNeedsConfirmation, assistant.StatusUncertain:
		return result
	}
	if _, failed := out["error"]; failed {
		return result
	}
	if _, already := out["receipt"]; already {
		return result
	}

	targetType := assistantToolTargets[tool]
	target := assistantOperationTarget{Type: targetType}
	links := []string{}

	if nested, ok := out[targetType].(map[string]any); ok {
		target.Identifier = assistantFirstString(nested, "identifier", "slug", "id")
		target.Title = assistantFirstString(nested, "title", "name")
		if link := assistantFirstString(nested, "url_path"); link != "" {
			links = append(links, link)
		}
	} else if name := assistantFirstString(out, targetType); name != "" {
		// Tools that name their target inline: {"deleted":true,"project":"X"}.
		target.Title = name
	}
	if target.Identifier == "" {
		target.Identifier = assistantFirstString(out,
			"issue_identifier", "identifier", targetType+"_id",
			"comment_id", "item_id", "user_id", "artifact_id", "invitation_id",
			"workspace_slug", "id")
	}
	if target.Title == "" {
		target.Title = assistantFirstString(out, "title", "name", "email", "workspace_name", "item")
	}
	if link := assistantFirstString(out, "url_path"); link != "" {
		links = append(links, link)
	}

	out["receipt"] = map[string]any{
		"action":  tool,
		"target":  target,
		"links":   links,
		"effects": assistantReceiptEffects(tool, out),
	}
	decorated, err := json.Marshal(out)
	if err != nil {
		return result
	}
	return decorated
}

// assistantStringList reads a []string the tool already put in its answer.
// Anything that is not a list of strings reads as empty — a receipt never
// guesses at a shape the response did not produce.
func assistantStringList(out map[string]any, key string) []string {
	raw, ok := out[key].([]any)
	if !ok {
		return nil
	}
	values := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			values = append(values, s)
		}
	}
	return values
}

// assistantReceiptEffects lists the downstream consequences the RESPONSE
// already encodes. Anything the response does not say is not listed — a receipt
// that guesses is worse than a short one.
func assistantReceiptEffects(tool string, out map[string]any) []string {
	effects := []string{}
	add := func(s string) { effects = append(effects, s) }
	flag := func(key string) (bool, bool) {
		v, ok := out[key].(bool)
		return v, ok
	}

	switch tool {
	case assistant.ToolArchiveIssue:
		if archived, ok := flag("archived"); ok {
			if archived {
				add("moved to the archive")
			} else {
				add("restored from the archive")
			}
		}
	case assistant.ToolResolveComment:
		if resolved, ok := flag("resolved"); ok {
			if resolved {
				add("thread marked resolved")
			} else {
				add("thread reopened")
			}
		}
	case assistant.ToolSubscribeIssue:
		if subscribed, ok := flag("subscribed"); ok {
			if subscribed {
				add("you now get updates on this issue")
			} else {
				add("you no longer get updates on this issue")
			}
		}
	case assistant.ToolPinItem:
		if pinned, ok := flag("pinned"); ok {
			if pinned {
				add("pinned to the sidebar")
			} else {
				add("unpinned from the sidebar")
			}
		}
	case assistant.ToolAddIssueLabel, assistant.ToolRemoveIssueLabel:
		if label := assistantFirstString(out, "label"); label != "" {
			if _, added := out["label_added"]; added {
				add("label " + label + " added")
			} else {
				add("label " + label + " removed")
			}
		}
	case assistant.ToolMoveIssueToSprint:
		if _, removed := out["removed_from_sprint"]; removed {
			add("taken out of its sprint")
		} else if sprint := assistantFirstString(out, "sprint"); sprint != "" {
			add("now in sprint " + sprint)
		}
	// A preference change renders nothing in the transcript, so the receipt is
	// the only place the user can read back what moved.
	case assistant.ToolUpdateSidebar:
		if hidden := assistantStringList(out, "hidden"); len(hidden) > 0 {
			add("hidden from the sidebar: " + strings.Join(hidden, ", "))
		}
		if shown := assistantStringList(out, "shown"); len(shown) > 0 {
			add("restored to the sidebar: " + strings.Join(shown, ", "))
		}
	case assistant.ToolUpdateMySettings:
		if updated := assistantStringList(out, "updated"); len(updated) > 0 {
			add("changed: " + strings.Join(updated, ", "))
		}
	case assistant.ToolUpdateNotificationPreferences:
		if changed, ok := out["changed"].(map[string]any); ok && len(changed) > 0 {
			groups := make([]string, 0, len(changed))
			for group := range changed {
				groups = append(groups, group)
			}
			sort.Strings(groups)
			add("notification groups changed: " + strings.Join(groups, ", "))
		}
	case assistant.ToolUpdateMemberRole:
		if previous := assistantFirstString(out, "previous_role"); previous != "" {
			add("role changed from " + previous + " to " + assistantFirstString(out, "role"))
		}
	case assistant.ToolInviteMember:
		if email := assistantFirstString(out, "email"); email != "" {
			add("invitation email sent to " + email)
		}
	case assistant.ToolSetAutomationEnabled:
		if enabled, ok := flag("enabled"); ok {
			if enabled {
				add("the rule now fires on its own")
			} else {
				add("the rule no longer fires")
			}
		}
	case assistant.ToolCreateAutomation:
		add("the rule now fires on its own")
	case assistant.ToolMarkInboxRead:
		if count, ok := out["items_marked"].(float64); ok {
			add(fmt.Sprintf("%d inbox items marked read", int(count)))
		}
	case assistant.ToolAttachSkillToAgent:
		if skill := assistantFirstString(out, "skill"); skill != "" {
			add("skill " + skill + " is now available to the agent")
		}
	}
	return effects
}

// assistantFirstString returns the first of `keys` whose value is a non-empty
// string.
func assistantFirstString(out map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := out[key].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Uncertain outcomes
// ---------------------------------------------------------------------------

// assistantUncertainResult is what a dispatched-but-unresolved mutation answers
// with. Deliberately NOT an error: an error reads to the model as "that did not
// work", and the correction to "that did not work" is a retry — which is
// exactly the one thing that must not happen to a write that may already have
// landed (the plan's "do not automatically replay it without reconciliation").
func assistantUncertainResult(inspect string) json.RawMessage {
	out, err := json.Marshal(map[string]any{
		"status":  assistant.StatusUncertain,
		"inspect": inspect,
	})
	if err != nil {
		return json.RawMessage(`{"status":"uncertain","inspect":"check whether the change landed before trying again"}`)
	}
	return out
}

// assistantMarkUncertain records that a request was dispatched and its outcome
// is unknown. Called from assistantInvokeAs, which is the only place in the
// assistant write path where a request crosses into a real handler.
func assistantMarkUncertain(ctx context.Context, tool, reason string) {
	exec := assistantExecutionFrom(ctx)
	if exec == nil || exec.uncertain != "" {
		return
	}
	if tool == "" {
		tool = "the action"
	}
	exec.uncertain = tool + " was sent to the server but was interrupted before its result came back (" +
		reason + "). It MAY have taken effect. Open the item in Agora and check whether the change is there " +
		"before trying it again."
}
