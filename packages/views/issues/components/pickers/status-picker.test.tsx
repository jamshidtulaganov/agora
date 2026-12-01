import { beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { fireEvent, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import type { ProjectStatusSet, UpdateIssueRequest } from "@agora/core/types";
import { projectKeys } from "@agora/core/projects/queries";
import { renderWithI18n } from "../../../test/i18n";
import { StatusPicker } from "./status-picker";

vi.mock("@agora/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));

const set: ProjectStatusSet = {
  builtin: [
    { status: "backlog", visible: true, optional: false },
    { status: "todo", visible: true, optional: false },
    { status: "in_progress", visible: true, optional: false },
    { status: "in_review", visible: true, optional: false },
    { status: "done", visible: true, optional: false },
    { status: "blocked", visible: false, optional: true },
    { status: "cancelled", visible: false, optional: true },
  ],
  custom: [{ id: "cs-wait", project_id: "p1", name: "Waiting for client", base_status: "in_progress", position: 1 }],
  can_manage: false,
};

function renderPicker(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  qc.setQueryData(projectKeys.statuses("ws-1", "p1"), set);
  return renderWithI18n(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

describe("StatusPicker with project statuses", () => {
  let onUpdate: Mock<(u: Partial<UpdateIssueRequest>) => void>;
  beforeEach(() => {
    onUpdate = vi.fn<(u: Partial<UpdateIssueRequest>) => void>();
  });

  it("lists the project's custom status and hides Blocked/Cancelled", () => {
    renderPicker(<StatusPicker status="todo" projectId="p1" onUpdate={onUpdate} open onOpenChange={() => {}} />);
    expect(screen.getByRole("button", { name: "Waiting for client" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Blocked" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Cancelled" })).toBeNull();
  });

  it("choosing a custom status sends it with its base status", () => {
    renderPicker(<StatusPicker status="todo" projectId="p1" onUpdate={onUpdate} open onOpenChange={() => {}} />);
    fireEvent.click(screen.getByRole("button", { name: "Waiting for client" }));
    expect(onUpdate).toHaveBeenCalledWith({ custom_status_id: "cs-wait", status: "in_progress" });
  });

  it("choosing a built-in while in a custom status clears it", () => {
    renderPicker(
      <StatusPicker status="in_progress" customStatusId="cs-wait" projectId="p1" onUpdate={onUpdate} open onOpenChange={() => {}} />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(onUpdate).toHaveBeenCalledWith({ status: "done", custom_status_id: null });
  });

  it("keeps a hidden built-in listed when the issue is in it", () => {
    renderPicker(<StatusPicker status="blocked" projectId="p1" onUpdate={onUpdate} open onOpenChange={() => {}} />);
    expect(screen.getAllByRole("button", { name: "Blocked" }).length).toBeGreaterThan(0);
  });

  it("without a project lists every built-in and sends plain status", () => {
    renderPicker(<StatusPicker status="todo" onUpdate={onUpdate} open onOpenChange={() => {}} />);
    expect(screen.getByRole("button", { name: "Cancelled" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(onUpdate).toHaveBeenCalledWith({ status: "done" });
  });
});
