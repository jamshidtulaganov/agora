import { beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { fireEvent, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import type { UpdateIssueRequest } from "@agora/core/types";
import { workspaceKeys } from "@agora/core/workspace/queries";
import { renderWithI18n } from "../../../test/i18n";
import { AssigneePicker } from "./assignee-picker";

vi.mock("@agora/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));

vi.mock("@agora/core/auth", () => ({
  useAuthStore: (sel: (s: { user: { id: string } }) => unknown) => sel({ user: { id: "u-alice" } }),
}));

vi.mock("../../../common/actor-avatar", () => ({
  ActorAvatar: ({ actorId }: { actorId: string }) => <span data-testid={`avatar-${actorId}`} />,
}));

const members = [
  { user_id: "u-alice", name: "Alice", role: "owner" },
  { user_id: "u-bob", name: "Bob", role: "member" },
  { user_id: "u-cara", name: "Cara", role: "member" },
];

function renderPicker(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  qc.setQueryData(workspaceKeys.members("ws-1"), members);
  qc.setQueryData(workspaceKeys.agents("ws-1"), []);
  qc.setQueryData(workspaceKeys.squads("ws-1"), []);
  qc.setQueryData(workspaceKeys.assigneeFrequency("ws-1"), []);
  qc.setQueryData(workspaceKeys.actorDirectory("ws-1"), []);
  return renderWithI18n(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

describe("AssigneePicker multi-assign", () => {
  let onUpdate: Mock<(updates: Partial<UpdateIssueRequest>) => void>;
  let onOpenChange: Mock<(v: boolean) => void>;

  beforeEach(() => {
    onUpdate = vi.fn<(updates: Partial<UpdateIssueRequest>) => void>();
    onOpenChange = vi.fn<(v: boolean) => void>();
  });

  it("adds a member as an additional assignee and stays open", () => {
    renderPicker(
      <AssigneePicker
        assigneeType="member"
        assigneeId="u-alice"
        additionalAssigneeIds={[]}
        onUpdate={onUpdate}
        open
        onOpenChange={onOpenChange}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Bob" }));
    expect(onUpdate).toHaveBeenCalledWith({ additional_assignee_ids: ["u-bob"] });
    expect(onOpenChange).not.toHaveBeenCalledWith(false);
  });

  it("removes the primary by promoting the next member", () => {
    renderPicker(
      <AssigneePicker
        assigneeType="member"
        assigneeId="u-alice"
        additionalAssigneeIds={["u-bob", "u-cara"]}
        onUpdate={onUpdate}
        open
        onOpenChange={onOpenChange}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Alice" }));
    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: "member",
      assignee_id: "u-bob",
      additional_assignee_ids: ["u-cara"],
    });
  });

  it("clears everyone on Unassigned", () => {
    renderPicker(
      <AssigneePicker
        assigneeType="member"
        assigneeId="u-alice"
        additionalAssigneeIds={["u-bob"]}
        onUpdate={onUpdate}
        open
        onOpenChange={onOpenChange}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: /Unassigned/ }));
    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: null,
      assignee_id: null,
      additional_assignee_ids: [],
    });
  });

  it("keeps the classic single-select behavior without additionalAssigneeIds", () => {
    renderPicker(
      <AssigneePicker
        assigneeType="member"
        assigneeId="u-alice"
        onUpdate={onUpdate}
        open
        onOpenChange={onOpenChange}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Bob" }));
    expect(onUpdate).toHaveBeenCalledWith({ assignee_type: "member", assignee_id: "u-bob" });
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });
});
