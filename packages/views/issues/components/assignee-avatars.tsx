"use client";

import type { IssueAssigneeType } from "@agora/core/types";
import { cn } from "@agora/ui/lib/utils";
import { ActorAvatar } from "../../common/actor-avatar";

/**
 * Overlapping avatars for everyone on an issue: the primary assignee first
 * (member, agent or squad), then the additional members. Collapses the tail
 * into a `+N` chip past `max`. Renders nothing when nobody is assigned.
 */
export function AssigneeAvatars({
  assigneeType,
  assigneeId,
  additionalAssigneeIds,
  size = 18,
  max = 3,
  className,
}: {
  assigneeType: IssueAssigneeType | null;
  assigneeId: string | null;
  additionalAssigneeIds?: readonly string[] | null;
  size?: number;
  max?: number;
  className?: string;
}) {
  const heads: { type: IssueAssigneeType; id: string }[] = [];
  if (assigneeType && assigneeId) heads.push({ type: assigneeType, id: assigneeId });
  for (const id of additionalAssigneeIds ?? []) {
    if (!(assigneeType === "member" && id === assigneeId)) heads.push({ type: "member", id });
  }
  if (heads.length === 0) return null;

  const visible = heads.slice(0, max);
  const overflow = heads.length - visible.length;
  const overlap = Math.round(size * 0.3);

  return (
    <span className={cn("inline-flex shrink-0 items-center", className)}>
      {visible.map((h, i) => (
        <span
          key={`${h.type}:${h.id}`}
          className="inline-flex rounded-full ring-2 ring-background"
          style={{ marginLeft: i === 0 ? 0 : -overlap, zIndex: visible.length - i }}
        >
          <ActorAvatar actorType={h.type} actorId={h.id} size={size} />
        </span>
      ))}
      {overflow > 0 && (
        <span
          className="inline-flex items-center justify-center rounded-full bg-muted text-[10px] font-medium text-muted-foreground ring-2 ring-background"
          style={{ width: size, height: size, marginLeft: -overlap }}
        >
          +{overflow}
        </span>
      )}
    </span>
  );
}
