import { queryOptions } from "@tanstack/react-query";
import { api } from "../api";

export const projectKeys = {
  all: (wsId: string) => ["projects", wsId] as const,
  list: (wsId: string) => [...projectKeys.all(wsId), "list"] as const,
  detail: (wsId: string, id: string) =>
    [...projectKeys.all(wsId), "detail", id] as const,
  config: (wsId: string, id: string) =>
    [...projectKeys.detail(wsId, id), "config"] as const,
  statuses: (wsId: string, id: string) =>
    [...projectKeys.detail(wsId, id), "statuses"] as const,
};

export function projectListOptions(wsId: string) {
  return queryOptions({
    queryKey: projectKeys.list(wsId),
    queryFn: () => api.listProjects(),
    select: (data) => data.projects,
  });
}

export function projectDetailOptions(wsId: string, id: string) {
  return queryOptions({
    queryKey: projectKeys.detail(wsId, id),
    queryFn: () => api.getProject(id),
  });
}

/**
 * The project's statuses (built-ins + custom). Pass a null/empty id for
 * issues without a project: the query stays disabled and callers fall back to
 * DEFAULT_PROJECT_STATUS_SET via effectiveStatusSet.
 */
export function projectStatusesOptions(wsId: string, id: string | null | undefined) {
  return queryOptions({
    queryKey: projectKeys.statuses(wsId, id ?? ""),
    queryFn: () => api.getProjectStatuses(id!),
    enabled: !!id,
    staleTime: 60_000,
  });
}

export function projectConfigOptions(wsId: string, id: string) {
  return queryOptions({
    queryKey: projectKeys.config(wsId, id),
    queryFn: () => api.getProjectConfig(id),
  });
}
