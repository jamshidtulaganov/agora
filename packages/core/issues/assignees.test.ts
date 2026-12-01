import { describe, expect, it } from "vitest";
import { isMemberAssignee, memberAssigneeIds, setPrimaryAssignee, toggleMemberAssignee } from "./assignees";

describe("memberAssigneeIds", () => {
  it("lists the primary member first, then additional members", () => {
    expect(
      memberAssigneeIds({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: ["b", "c"] }),
    ).toEqual(["a", "b", "c"]);
  });

  it("skips an agent primary and tolerates a missing list", () => {
    expect(memberAssigneeIds({ assignee_type: "agent", assignee_id: "x" })).toEqual([]);
    expect(
      memberAssigneeIds({ assignee_type: "agent", assignee_id: "x", additional_assignee_ids: ["b"] }),
    ).toEqual(["b"]);
  });

  it("does not list the primary twice", () => {
    expect(
      memberAssigneeIds({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: ["a", "b"] }),
    ).toEqual(["a", "b"]);
  });

  it("isMemberAssignee covers primary and additional", () => {
    const s = { assignee_type: "member" as const, assignee_id: "a", additional_assignee_ids: ["b"] };
    expect(isMemberAssignee(s, "a")).toBe(true);
    expect(isMemberAssignee(s, "b")).toBe(true);
    expect(isMemberAssignee(s, "c")).toBe(false);
  });
});

describe("toggleMemberAssignee", () => {
  it("makes the first member primary on an unassigned issue", () => {
    expect(toggleMemberAssignee({ assignee_type: null, assignee_id: null }, "a")).toEqual({
      assignee_type: "member",
      assignee_id: "a",
    });
  });

  it("adds a second member as additional without touching the primary", () => {
    expect(
      toggleMemberAssignee({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: [] }, "b"),
    ).toEqual({ additional_assignee_ids: ["b"] });
  });

  it("adds a member beside an agent primary", () => {
    expect(toggleMemberAssignee({ assignee_type: "agent", assignee_id: "x" }, "b")).toEqual({
      additional_assignee_ids: ["b"],
    });
  });

  it("removes an additional member", () => {
    expect(
      toggleMemberAssignee({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: ["b", "c"] }, "b"),
    ).toEqual({ additional_assignee_ids: ["c"] });
  });

  it("promotes the next member when the primary is removed", () => {
    expect(
      toggleMemberAssignee({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: ["b", "c"] }, "a"),
    ).toEqual({ assignee_type: "member", assignee_id: "b", additional_assignee_ids: ["c"] });
  });

  it("unassigns when the only member is removed", () => {
    expect(
      toggleMemberAssignee({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: [] }, "a"),
    ).toEqual({ assignee_type: null, assignee_id: null });
  });
});

describe("setPrimaryAssignee", () => {
  it("keeps a member primary on the task as an additional assignee", () => {
    expect(
      setPrimaryAssignee({ assignee_type: "member", assignee_id: "a", additional_assignee_ids: ["b"] }, "agent", "x"),
    ).toEqual({ assignee_type: "agent", assignee_id: "x", additional_assignee_ids: ["a", "b"] });
  });

  it("only swaps the primary when it was not a member", () => {
    expect(setPrimaryAssignee({ assignee_type: "agent", assignee_id: "y" }, "squad", "s")).toEqual({
      assignee_type: "squad",
      assignee_id: "s",
    });
  });
});
