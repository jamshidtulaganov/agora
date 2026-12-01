import { describe, expect, it } from "vitest";
import type { Issue, ListIssuesCache } from "../types";
import { addIssueToBuckets, findIssueLocation, patchIssueInBuckets } from "./cache-helpers";
import { flattenIssueBuckets } from "./queries";

const issue = (id: string, status: Issue["status"]): Issue => ({ id, status }) as Issue;

const boardCache = (): ListIssuesCache => ({
  byStatus: {
    todo: { issues: [issue("a", "todo")], total: 1 },
    done: { issues: [], total: 0 },
  },
});

describe("issue bucket cache helpers", () => {
  it("drops an issue moved into a status the cache does not load", () => {
    const next = patchIssueInBuckets(boardCache(), "a", { status: "cancelled" });
    expect(next.byStatus.cancelled).toBeUndefined();
    expect(findIssueLocation(next, "a")).toBeNull();
    expect(next.byStatus.todo?.total).toBe(0);
  });

  it("moves an issue into a loaded Cancelled bucket (project showing Cancelled)", () => {
    const cache = boardCache();
    cache.byStatus.cancelled = { issues: [], total: 0 };
    const next = patchIssueInBuckets(cache, "a", { status: "cancelled" });
    expect(next.byStatus.cancelled?.issues.map((i) => i.id)).toEqual(["a"]);
    expect(findIssueLocation(next, "a")?.status).toBe("cancelled");
  });

  it("does not create a bucket when adding an issue in an unloaded status", () => {
    const next = addIssueToBuckets(boardCache(), issue("b", "cancelled"));
    expect(next.byStatus.cancelled).toBeUndefined();
  });

  it("flattens every loaded bucket, Cancelled included, in status order", () => {
    const cache = boardCache();
    cache.byStatus.cancelled = { issues: [issue("c", "cancelled")], total: 1 };
    expect(flattenIssueBuckets(cache).map((i) => i.id)).toEqual(["a", "c"]);
  });
});
