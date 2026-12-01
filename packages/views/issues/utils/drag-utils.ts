import {
  pointerWithin,
  closestCenter,
  type CollisionDetection,
} from "@dnd-kit/core";
import type { Issue, IssueAssigneeType, IssueStatus, UpdateIssueRequest } from "@agora/core/types";
import type { IssueGrouping } from "@agora/core/issues/stores/view-store";
import type { BoardColumnGroup } from "../components/board-column";

export type DragMoveUpdates = Pick<
  UpdateIssueRequest,
  "status" | "custom_status_id" | "assignee_type" | "assignee_id" | "position"
>;

const UNASSIGNED_GROUP_ID = "assignee:unassigned";

export function makeKanbanCollision(groupIds: Set<string>): CollisionDetection {
  return (args) => {
    const pointer = pointerWithin(args);
    if (pointer.length > 0) {
      const items = pointer.filter((c) => !groupIds.has(c.id as string));
      if (items.length > 0) return items;
      return pointer;
    }
    return closestCenter(args);
  };
}

export function statusGroupId(status: IssueStatus): string {
  return `status:${status}`;
}

export function customStatusGroupId(customStatusId: string): string {
  return `status:custom:${customStatusId}`;
}

/** Custom status ids that have their own column on this board. */
export function boardCustomStatusIds(groups: BoardColumnGroup[]): Set<string> {
  const ids = new Set<string>();
  for (const g of groups) if (g.customStatus) ids.add(g.customStatus.id);
  return ids;
}

/** The issue's custom status if it has a column on this board. */
function boardCustomStatus(issue: Issue, customIds: Set<string>): string | null {
  return issue.custom_status_id && customIds.has(issue.custom_status_id) ? issue.custom_status_id : null;
}

export function assigneeGroupId(
  type: IssueAssigneeType | null,
  id: string | null,
): string {
  return type && id ? `assignee:${type}:${id}` : UNASSIGNED_GROUP_ID;
}

export function getIssueGroupId(
  issue: Issue,
  grouping: IssueGrouping,
  customIds: Set<string> = new Set(),
): string {
  if (grouping === "status") {
    const custom = boardCustomStatus(issue, customIds);
    return custom ? customStatusGroupId(custom) : statusGroupId(issue.status);
  }
  return assigneeGroupId(issue.assignee_type, issue.assignee_id);
}

export function buildColumns(
  issues: Issue[],
  groups: BoardColumnGroup[],
  grouping: IssueGrouping,
): Record<string, string[]> {
  const cols: Record<string, string[]> = {};
  for (const group of groups) cols[group.id] = [];
  const customIds = boardCustomStatusIds(groups);
  for (const issue of issues) {
    const gid = getIssueGroupId(issue, grouping, customIds);
    if (cols[gid]) cols[gid].push(issue.id);
  }
  return cols;
}

export function computePosition(ids: string[], activeId: string, issueMap: Map<string, Issue>): number {
  const idx = ids.indexOf(activeId);
  if (idx === -1) return 0;
  const getPos = (id: string) => issueMap.get(id)?.position ?? 0;
  if (ids.length === 1) return issueMap.get(activeId)?.position ?? 0;
  if (idx === 0) return getPos(ids[1]!) - 1;
  if (idx === ids.length - 1) return getPos(ids[idx - 1]!) + 1;
  return (getPos(ids[idx - 1]!) + getPos(ids[idx + 1]!)) / 2;
}

export function findColumn(
  columns: Record<string, string[]>,
  id: string,
  columnIds: Set<string>,
): string | null {
  if (columnIds.has(id)) return id;
  for (const [columnId, ids] of Object.entries(columns)) {
    if (ids.includes(id)) return columnId;
  }
  return null;
}

export function issueMatchesGroup(
  issue: Issue,
  group: BoardColumnGroup,
  customIds: Set<string> = new Set(),
): boolean {
  if (group.customStatus) return issue.custom_status_id === group.customStatus.id;
  if (group.status) return issue.status === group.status && !boardCustomStatus(issue, customIds);
  return (
    (issue.assignee_type ?? null) === (group.assigneeType ?? null) &&
    (issue.assignee_id ?? null) === (group.assigneeId ?? null)
  );
}

export function getMoveUpdates(
  group: BoardColumnGroup,
  position: number,
  issue?: Issue,
  customIds: Set<string> = new Set(),
): DragMoveUpdates {
  if (group.customStatus && group.status) {
    return { status: group.status, custom_status_id: group.customStatus.id, position };
  }
  if (group.status) {
    // Leaving a custom-status column for the plain built-in clears it.
    return issue && boardCustomStatus(issue, customIds)
      ? { status: group.status, custom_status_id: null, position }
      : { status: group.status, position };
  }
  return {
    assignee_type: group.assigneeType ?? null,
    assignee_id: group.assigneeId ?? null,
    position,
  };
}
