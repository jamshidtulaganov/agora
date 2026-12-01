import type { IssueAssigneeType } from "../types/issue";
import type { UpdateIssueRequest } from "../types/api";

/**
 * An issue's assignees: one primary (member, agent or squad — the one that
 * drives agent dispatch and board grouping) plus any number of additional
 * members who share the task.
 */
export interface IssueAssigneeState {
  assignee_type: IssueAssigneeType | null;
  assignee_id: string | null;
  additional_assignee_ids?: string[] | null;
}

/** Every member (user id) on the issue: the primary member first, then the rest. */
export function memberAssigneeIds(state: IssueAssigneeState): string[] {
  const extra = state.additional_assignee_ids ?? [];
  const primary = state.assignee_type === "member" && state.assignee_id ? [state.assignee_id] : [];
  return [...primary, ...extra.filter((id) => !primary.includes(id))];
}

/** Whether the user is on the issue, as primary member or additional assignee. */
export function isMemberAssignee(state: IssueAssigneeState, userId: string): boolean {
  return memberAssigneeIds(state).includes(userId);
}

/**
 * Toggle a member on or off the issue, returning the minimal update to send.
 *
 * - Removing the primary member promotes the first additional member to
 *   primary, so a shared task never ends up with "nobody in charge" while
 *   people are still on it.
 * - Adding a member when nobody is assigned makes them the primary; otherwise
 *   they join as an additional assignee and the primary is left untouched.
 *
 * Primary fields are only included when the primary actually changes: sending
 * them re-runs the server's assignee validation (e.g. the private-agent gate),
 * which a member who is just adding a teammate must not trip over.
 */
export function toggleMemberAssignee(
  state: IssueAssigneeState,
  userId: string,
): Pick<UpdateIssueRequest, "assignee_type" | "assignee_id" | "additional_assignee_ids"> {
  const extra = (state.additional_assignee_ids ?? []).filter(
    (id) => !(state.assignee_type === "member" && id === state.assignee_id),
  );
  const isPrimary = state.assignee_type === "member" && state.assignee_id === userId;

  if (isPrimary) {
    const [next, ...rest] = extra;
    if (next) {
      return { assignee_type: "member", assignee_id: next, additional_assignee_ids: rest };
    }
    return { assignee_type: null, assignee_id: null };
  }

  if (extra.includes(userId)) {
    return { additional_assignee_ids: extra.filter((id) => id !== userId) };
  }

  if (!state.assignee_type || !state.assignee_id) {
    return { assignee_type: "member", assignee_id: userId };
  }
  return { additional_assignee_ids: [...extra, userId] };
}

/**
 * Set a non-member primary (agent or squad) while keeping the people on the
 * task: a member who was primary moves into the additional list instead of
 * being dropped.
 */
export function setPrimaryAssignee(
  state: IssueAssigneeState,
  type: Exclude<IssueAssigneeType, "member">,
  id: string,
): Pick<UpdateIssueRequest, "assignee_type" | "assignee_id" | "additional_assignee_ids"> {
  if (state.assignee_type === "member" && state.assignee_id) {
    const prev = state.assignee_id;
    const extra = (state.additional_assignee_ids ?? []).filter((x) => x !== prev);
    return { assignee_type: type, assignee_id: id, additional_assignee_ids: [prev, ...extra] };
  }
  return { assignee_type: type, assignee_id: id };
}
