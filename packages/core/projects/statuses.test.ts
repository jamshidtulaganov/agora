import { describe, expect, it } from "vitest";
import {
  DEFAULT_PROJECT_STATUS_SET,
  customStatusesByBase,
  effectiveStatusSet,
  issueCustomStatus,
  visibleBuiltinStatuses,
} from "./statuses";
import type { ProjectStatusSet } from "../types";

const set: ProjectStatusSet = {
  builtin: [
    { status: "backlog", visible: true, optional: false },
    { status: "todo", visible: true, optional: false },
    { status: "in_progress", visible: true, optional: false },
    { status: "in_review", visible: true, optional: false },
    { status: "done", visible: true, optional: false },
    { status: "blocked", visible: true, optional: true },
    { status: "cancelled", visible: false, optional: true },
  ],
  custom: [
    { id: "c2", project_id: "p", name: "Client approval", base_status: "in_review", position: 2 },
    { id: "c1", project_id: "p", name: "Waiting for client", base_status: "in_progress", position: 1 },
    { id: "c3", project_id: "p", name: "Design review", base_status: "in_review", position: 1 },
  ],
  can_manage: true,
};

describe("project statuses", () => {
  it("defaults to the five core built-ins, Blocked and Cancelled hidden", () => {
    expect(visibleBuiltinStatuses(DEFAULT_PROJECT_STATUS_SET)).toEqual([
      "backlog", "todo", "in_progress", "in_review", "done",
    ]);
  });

  it("falls back to defaults when the server sent no built-ins", () => {
    expect(visibleBuiltinStatuses(effectiveStatusSet(undefined))).toHaveLength(5);
    expect(visibleBuiltinStatuses(effectiveStatusSet({ builtin: [], custom: [], can_manage: false }))).toHaveLength(5);
  });

  it("honors per-project visibility in display order", () => {
    expect(visibleBuiltinStatuses(set)).toEqual(["backlog", "todo", "in_progress", "in_review", "done", "blocked"]);
  });

  it("groups custom statuses under their base, ordered by position", () => {
    const byBase = customStatusesByBase(set);
    expect(byBase.get("in_review")?.map((c) => c.name)).toEqual(["Design review", "Client approval"]);
    expect(byBase.get("in_progress")?.map((c) => c.id)).toEqual(["c1"]);
  });

  it("resolves an issue's custom status only while the base still matches", () => {
    expect(issueCustomStatus({ status: "in_progress", custom_status_id: "c1" }, set)?.name).toBe("Waiting for client");
    expect(issueCustomStatus({ status: "done", custom_status_id: "c1" }, set)).toBeNull();
    expect(issueCustomStatus({ status: "in_progress", custom_status_id: "gone" }, set)).toBeNull();
    expect(issueCustomStatus({ status: "in_progress", custom_status_id: null }, set)).toBeNull();
  });
});
