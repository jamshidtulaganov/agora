import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { projectStatusesOptions } from "./queries";
import type {
  Issue,
  IssueStatus,
  ProjectCustomStatus,
  ProjectStatusSet,
} from "../types";

/** Built-in display order. */
export const PROJECT_BUILTIN_ORDER: IssueStatus[] = [
  "backlog",
  "todo",
  "in_progress",
  "in_review",
  "done",
  "blocked",
  "cancelled",
];

const OPTIONAL_BUILTINS = new Set<IssueStatus>(["blocked", "cancelled"]);

/**
 * What a project shows before anything is configured — and what the UI falls
 * back to when the statuses endpoint is missing (older backend) or failed:
 * the five core built-ins, Blocked and Cancelled hidden, no custom statuses.
 */
export const DEFAULT_PROJECT_STATUS_SET: ProjectStatusSet = {
  builtin: PROJECT_BUILTIN_ORDER.map((status) => ({
    status,
    visible: !OPTIONAL_BUILTINS.has(status),
    optional: OPTIONAL_BUILTINS.has(status),
  })),
  custom: [],
  can_manage: false,
};

/** The set to render: the server's, or the defaults when it gave none. */
export function effectiveStatusSet(set: ProjectStatusSet | undefined | null): ProjectStatusSet {
  if (!set || set.builtin.length === 0) {
    return { ...DEFAULT_PROJECT_STATUS_SET, custom: set?.custom ?? [], can_manage: set?.can_manage ?? false };
  }
  return set;
}

/** Visible built-ins in display order. */
export function visibleBuiltinStatuses(set: ProjectStatusSet): IssueStatus[] {
  const visible = new Set(set.builtin.filter((b) => b.visible).map((b) => b.status));
  return PROJECT_BUILTIN_ORDER.filter((s) => visible.has(s));
}

/** Custom statuses grouped under their base, each group sorted by position. */
export function customStatusesByBase(set: ProjectStatusSet): Map<IssueStatus, ProjectCustomStatus[]> {
  const out = new Map<IssueStatus, ProjectCustomStatus[]>();
  for (const cs of set.custom) {
    const list = out.get(cs.base_status) ?? [];
    list.push(cs);
    out.set(cs.base_status, list);
  }
  for (const list of out.values()) {
    list.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name));
  }
  return out;
}

/**
 * The custom status an issue is in, if it is one of this set's and still
 * matches the issue's status. A stale id (status deleted, or a write that
 * moved the issue off the base before the cache caught up) reads as none.
 */
export function issueCustomStatus(
  issue: Pick<Issue, "status" | "custom_status_id">,
  set: ProjectStatusSet | undefined | null,
): ProjectCustomStatus | null {
  if (!issue.custom_status_id || !set) return null;
  const cs = set.custom.find((c) => c.id === issue.custom_status_id);
  return cs && cs.base_status === issue.status ? cs : null;
}

/**
 * The status set for a project — the server's when loaded, otherwise the
 * defaults (also for issues with no project). Never undefined, so callers
 * render a usable picker/board immediately.
 */
export function useProjectStatusSet(wsId: string, projectId: string | null | undefined): ProjectStatusSet {
  const { data } = useQuery(projectStatusesOptions(wsId, projectId));
  return useMemo(() => effectiveStatusSet(data), [data]);
}
