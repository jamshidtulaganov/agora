import { describe, expect, it } from "vitest";
import type { Issue } from "@agora/core/types";
import type { BoardColumnGroup } from "../components/board-column";
import {
  boardCustomStatusIds,
  buildColumns,
  customStatusGroupId,
  getMoveUpdates,
  issueMatchesGroup,
  statusGroupId,
} from "./drag-utils";

const issue = (id: string, status: Issue["status"], custom: string | null = null): Issue =>
  ({
    id,
    status,
    custom_status_id: custom,
    position: 1,
    assignee_type: null,
    assignee_id: null,
  }) as Issue;

const groups: BoardColumnGroup[] = [
  { id: statusGroupId("in_progress"), title: "in_progress", status: "in_progress" },
  {
    id: customStatusGroupId("waiting"),
    title: "Waiting for client",
    status: "in_progress",
    customStatus: { id: "waiting", name: "Waiting for client" },
  },
  { id: statusGroupId("done"), title: "done", status: "done" },
];

describe("drag-utils with project custom statuses", () => {
  const customIds = boardCustomStatusIds(groups);

  it("puts an issue in its custom status column, others in the base column", () => {
    const cols = buildColumns(
      [issue("a", "in_progress", "waiting"), issue("b", "in_progress"), issue("c", "in_progress", "elsewhere")],
      groups,
      "status",
    );
    expect(cols[customStatusGroupId("waiting")]).toEqual(["a"]);
    // A custom status without a column on this board stays in its base.
    expect(cols[statusGroupId("in_progress")]).toEqual(["b", "c"]);
  });

  it("matches groups by custom status first", () => {
    expect(issueMatchesGroup(issue("a", "in_progress", "waiting"), groups[1]!, customIds)).toBe(true);
    expect(issueMatchesGroup(issue("a", "in_progress", "waiting"), groups[0]!, customIds)).toBe(false);
    expect(issueMatchesGroup(issue("b", "in_progress"), groups[0]!, customIds)).toBe(true);
  });

  it("dropping on a custom column sets it together with its base status", () => {
    expect(getMoveUpdates(groups[1]!, 5, issue("b", "in_progress"), customIds)).toEqual({
      status: "in_progress",
      custom_status_id: "waiting",
      position: 5,
    });
  });

  it("dropping a custom-status issue on a built-in column clears the custom status", () => {
    expect(getMoveUpdates(groups[0]!, 2, issue("a", "in_progress", "waiting"), customIds)).toEqual({
      status: "in_progress",
      custom_status_id: null,
      position: 2,
    });
    expect(getMoveUpdates(groups[2]!, 3, issue("b", "in_progress"), customIds)).toEqual({ status: "done", position: 3 });
  });
});
