import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { projectKeys } from "./queries";
import { useWorkspaceId } from "../hooks";
import { useRecentContextStore } from "../chat/recent-context-store";
import type { Project, CreateProjectRequest, UpdateProjectRequest, ListProjectsResponse, IssueStatus, ProjectStatusSet } from "../types";
import { issueKeys } from "../issues/queries";

export function useCreateProject() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationFn: (data: CreateProjectRequest) => api.createProject(data),
    onSuccess: (newProject) => {
      qc.setQueryData<ListProjectsResponse>(projectKeys.list(wsId), (old) =>
        old && !old.projects.some((p) => p.id === newProject.id)
          ? { ...old, projects: [...old.projects, newProject], total: old.total + 1 }
          : old,
      );
    },
    onSettled: () => {
      qc.invalidateQueries({ queryKey: projectKeys.list(wsId) });
    },
  });
}

export function useUpdateProject() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationFn: ({ id, ...data }: { id: string } & UpdateProjectRequest) =>
      api.updateProject(id, data),
    onMutate: ({ id, ...data }) => {
      qc.cancelQueries({ queryKey: projectKeys.list(wsId) });
      const prevList = qc.getQueryData<ListProjectsResponse>(projectKeys.list(wsId));
      const prevDetail = qc.getQueryData<Project>(projectKeys.detail(wsId, id));
      qc.setQueryData<ListProjectsResponse>(projectKeys.list(wsId), (old) =>
        old ? { ...old, projects: old.projects.map((p) => (p.id === id ? { ...p, ...data } : p)) } : old,
      );
      qc.setQueryData<Project>(projectKeys.detail(wsId, id), (old) =>
        old ? { ...old, ...data } : old,
      );
      return { prevList, prevDetail, id };
    },
    onError: (_err, _vars, ctx) => {
      if (ctx?.prevList) qc.setQueryData(projectKeys.list(wsId), ctx.prevList);
      if (ctx?.prevDetail) qc.setQueryData(projectKeys.detail(wsId, ctx.id), ctx.prevDetail);
    },
    onSettled: (_data, _err, vars) => {
      qc.invalidateQueries({ queryKey: projectKeys.detail(wsId, vars.id) });
      qc.invalidateQueries({ queryKey: projectKeys.list(wsId) });
    },
  });
}

export function useDeleteProject() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationFn: (id: string) => api.deleteProject(id),
    onMutate: async (id) => {
      await qc.cancelQueries({ queryKey: projectKeys.list(wsId) });
      const prevList = qc.getQueryData<ListProjectsResponse>(projectKeys.list(wsId));
      qc.setQueryData<ListProjectsResponse>(projectKeys.list(wsId), (old) =>
        old ? { ...old, projects: old.projects.filter((p) => p.id !== id), total: old.total - 1 } : old,
      );
      qc.removeQueries({ queryKey: projectKeys.detail(wsId, id) });
      return { prevList };
    },
    onError: (_err, _id, ctx) => {
      if (ctx?.prevList) qc.setQueryData(projectKeys.list(wsId), ctx.prevList);
    },
    onSuccess: (_data, id) => {
      useRecentContextStore.getState().forgetContext(wsId, { type: "project", id });
    },
    onSettled: () => {
      qc.invalidateQueries({ queryKey: projectKeys.list(wsId) });
    },
  });
}

// Per-project pipeline config — set or clear one ProjectScoped override. Both
// invalidate the project's config query so the section re-renders the effective
// value + source.
export function useSetProjectConfig(projectId: string) {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationFn: ({ key, value }: { key: string; value: string }) =>
      api.setProjectConfig(projectId, key, value),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: projectKeys.config(wsId, projectId) });
    },
  });
}

export function useResetProjectConfig(projectId: string) {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationFn: (key: string) => api.resetProjectConfig(projectId, key),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: projectKeys.config(wsId, projectId) });
    },
  });
}

// ---------------------------------------------------------------------------
// Per-project statuses (owner/admin). Rename / delete / visibility apply
// optimistically; every mutation re-syncs the set on settle.
// ---------------------------------------------------------------------------

function useStatusSetCache(projectId: string) {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  const key = projectKeys.statuses(wsId, projectId);
  const patch = (fn: (set: ProjectStatusSet) => ProjectStatusSet) => {
    const prev = qc.getQueryData<ProjectStatusSet>(key);
    if (prev) qc.setQueryData<ProjectStatusSet>(key, fn(prev));
    return prev;
  };
  const restore = (prev: ProjectStatusSet | undefined) => {
    if (prev) qc.setQueryData(key, prev);
  };
  const settle = () => qc.invalidateQueries({ queryKey: key });
  return { qc, wsId, key, patch, restore, settle };
}

export function useCreateProjectStatus(projectId: string) {
  const { qc, key, settle } = useStatusSetCache(projectId);
  return useMutation({
    mutationFn: (data: { name: string; base_status: IssueStatus }) =>
      api.createProjectStatus(projectId, data),
    onSuccess: (created) => {
      qc.setQueryData<ProjectStatusSet>(key, (old) =>
        old && !old.custom.some((c) => c.id === created.id)
          ? { ...old, custom: [...old.custom, created] }
          : old,
      );
    },
    onSettled: settle,
  });
}

export function useRenameProjectStatus(projectId: string) {
  const { patch, restore, settle } = useStatusSetCache(projectId);
  return useMutation({
    mutationFn: ({ id, name }: { id: string; name: string }) =>
      api.updateProjectStatus(projectId, id, { name }),
    onMutate: ({ id, name }) =>
      patch((set) => ({ ...set, custom: set.custom.map((c) => (c.id === id ? { ...c, name } : c)) })),
    onError: (_e, _v, prev) => restore(prev),
    onSettled: settle,
  });
}

export function useDeleteProjectStatus(projectId: string) {
  const { qc, wsId, patch, restore, settle } = useStatusSetCache(projectId);
  return useMutation({
    mutationFn: (id: string) => api.deleteProjectStatus(projectId, id),
    onMutate: (id) => patch((set) => ({ ...set, custom: set.custom.filter((c) => c.id !== id) })),
    onError: (_e, _v, prev) => restore(prev),
    onSettled: () => {
      settle();
      // Issues in the deleted status fell back to its base server-side.
      qc.invalidateQueries({ queryKey: issueKeys.all(wsId) });
    },
  });
}

export function useSetProjectStatusVisibility(projectId: string) {
  const { patch, restore, settle } = useStatusSetCache(projectId);
  return useMutation({
    mutationFn: ({ status, visible }: { status: "blocked" | "cancelled"; visible: boolean }) =>
      api.setProjectStatusVisibility(projectId, status, visible),
    onMutate: ({ status, visible }) =>
      patch((set) => ({
        ...set,
        builtin: set.builtin.map((b) => (b.status === status ? { ...b, visible } : b)),
      })),
    onError: (_e, _v, prev) => restore(prev),
    onSettled: settle,
  });
}
