"use client";

import type { Issue } from "@agora/core/types";
import { useWorkspaceId } from "@agora/core/hooks";
import { issueCustomStatus, useProjectStatusSet } from "@agora/core/projects/statuses";
import { cn } from "@agora/ui/lib/utils";

/**
 * The issue's project custom status as a small chip ("Waiting for client").
 * Renders nothing for issues in a plain built-in status. Mount it only when
 * `issue.custom_status_id` is set so rows without one never fetch the
 * project's status set.
 */
export function CustomStatusChip({
  issue,
  className,
}: {
  issue: Pick<Issue, "status" | "custom_status_id" | "project_id">;
  className?: string;
}) {
  const wsId = useWorkspaceId();
  const set = useProjectStatusSet(wsId, issue.project_id);
  const cs = issueCustomStatus(issue, set);
  if (!cs) return null;
  return (
    <span
      className={cn(
        "inline-flex max-w-40 shrink-0 items-center truncate rounded-full border border-border px-1.5 py-0.5 text-[11px] text-muted-foreground",
        className,
      )}
      title={cs.name}
    >
      {cs.name}
    </span>
  );
}
