import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ProjectStatusSet } from "@agora/core/types";
import { projectKeys } from "@agora/core/projects/queries";
import { renderWithI18n } from "../../test/i18n";
import { ProjectStatusesSection } from "./project-statuses-section";

vi.mock("@agora/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));

const mutations = vi.hoisted(() => ({
  create: vi.fn(),
  rename: vi.fn(),
  remove: vi.fn(),
  visibility: vi.fn(),
}));
vi.mock("@agora/core/projects/mutations", () => ({
  useCreateProjectStatus: () => ({ mutate: mutations.create, isPending: false }),
  useRenameProjectStatus: () => ({ mutate: mutations.rename }),
  useDeleteProjectStatus: () => ({ mutate: mutations.remove }),
  useSetProjectStatusVisibility: () => ({ mutate: mutations.visibility }),
}));

const baseSet = (canManage: boolean): ProjectStatusSet => ({
  builtin: [
    { status: "backlog", visible: true, optional: false },
    { status: "todo", visible: true, optional: false },
    { status: "in_progress", visible: true, optional: false },
    { status: "in_review", visible: true, optional: false },
    { status: "done", visible: true, optional: false },
    { status: "blocked", visible: false, optional: true },
    { status: "cancelled", visible: false, optional: true },
  ],
  custom: [{ id: "cs-1", project_id: "p1", name: "Waiting for client", base_status: "in_progress", position: 1 }],
  can_manage: canManage,
});

function renderSection(set: ProjectStatusSet) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  qc.setQueryData(projectKeys.statuses("ws-1", "p1"), set);
  renderWithI18n(
    <QueryClientProvider client={qc}>
      <ProjectStatusesSection projectId="p1" />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: /Statuses/ }));
}

describe("ProjectStatusesSection", () => {
  beforeEach(() => {
    for (const fn of Object.values(mutations)) fn.mockReset();
  });

  it("is read-only for members who cannot manage statuses", () => {
    renderSection(baseSet(false));
    expect(screen.getByText("Waiting for client")).toBeInTheDocument();
    expect(screen.queryByPlaceholderText("e.g. Waiting for client")).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete Waiting for client" })).toBeNull();
  });

  it("lets an admin add a status on a chosen stage", () => {
    renderSection(baseSet(true));
    fireEvent.change(screen.getByPlaceholderText("e.g. Waiting for client"), { target: { value: "Client approval" } });
    fireEvent.change(screen.getByRole("combobox", { name: "Works like" }), { target: { value: "in_review" } });
    fireEvent.click(screen.getByRole("button", { name: "Add" }));
    expect(mutations.create).toHaveBeenCalledWith(
      { name: "Client approval", base_status: "in_review" },
      expect.any(Object),
    );
  });

  it("lets an admin show Blocked and delete a custom status", () => {
    renderSection(baseSet(true));
    fireEvent.click(screen.getByRole("switch", { name: "Show Blocked" }));
    expect(mutations.visibility).toHaveBeenCalledWith({ status: "blocked", visible: true }, expect.any(Object));
    fireEvent.click(screen.getByRole("button", { name: "Delete Waiting for client" }));
    expect(mutations.remove).toHaveBeenCalledWith("cs-1", expect.any(Object));
  });
});
