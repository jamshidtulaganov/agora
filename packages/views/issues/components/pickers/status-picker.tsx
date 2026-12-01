"use client";

import { useState } from "react";
import type { IssueStatus, ProjectCustomStatus, UpdateIssueRequest } from "@agora/core/types";
import { ALL_STATUSES, STATUS_CONFIG } from "@agora/core/issues/config";
import { useWorkspaceId } from "@agora/core/hooks";
import {
  customStatusesByBase,
  issueCustomStatus,
  useProjectStatusSet,
  visibleBuiltinStatuses,
} from "@agora/core/projects/statuses";
import { StatusIcon } from "../status-icon";
import { PropertyPicker, PickerItem } from "./property-picker";
import { useT } from "../../../i18n";

/**
 * Status picker. With a `projectId` it shows that project's statuses: the
 * visible built-ins, each followed by the custom statuses built on it.
 * Choosing a custom status sends `custom_status_id` (the server moves the
 * issue to its base status); choosing a built-in sends `status` and clears a
 * custom status. Without a project it lists every built-in, as before.
 */
export function StatusPicker({
  status,
  customStatusId,
  projectId,
  onUpdate,
  trigger: customTrigger,
  triggerRender,
  open: controlledOpen,
  onOpenChange: controlledOnOpenChange,
  align,
}: {
  status: IssueStatus;
  customStatusId?: string | null;
  projectId?: string | null;
  onUpdate: (updates: Partial<UpdateIssueRequest>) => void;
  trigger?: React.ReactNode;
  triggerRender?: React.ReactElement;
  open?: boolean;
  onOpenChange?: (v: boolean) => void;
  align?: "start" | "center" | "end";
}) {
  const [internalOpen, setInternalOpen] = useState(false);
  const open = controlledOpen ?? internalOpen;
  const setOpen = controlledOnOpenChange ?? setInternalOpen;
  const { t } = useT("issues");
  const wsId = useWorkspaceId();
  const statusSet = useProjectStatusSet(wsId, projectId);

  const current = projectId
    ? issueCustomStatus({ status, custom_status_id: customStatusId ?? null }, statusSet)
    : null;
  const byBase: Map<IssueStatus, ProjectCustomStatus[]> = projectId ? customStatusesByBase(statusSet) : new Map();
  // A project shows its visible built-ins; the issue's own status always
  // stays listed (e.g. an old issue in a hidden Blocked). Custom statuses on
  // a hidden base are still offered, under no base row.
  const visible = projectId ? visibleBuiltinStatuses(statusSet) : ALL_STATUSES;
  const showBase = (s: IssueStatus) => s === status || visible.includes(s);
  const builtins: IssueStatus[] = ALL_STATUSES.filter((s) => showBase(s) || byBase.has(s));

  const label = current ? current.name : t(($) => $.status[status]);

  return (
    <PropertyPicker
      open={open}
      onOpenChange={setOpen}
      width={byBase.size > 0 ? "w-56" : "w-44"}
      align={align}
      triggerRender={triggerRender}
      trigger={
        customTrigger ?? (
          <>
            <StatusIcon status={status} className="h-3.5 w-3.5 shrink-0" />
            <span className="truncate">{label}</span>
          </>
        )
      }
    >
      {builtins.map((s) => {
        const c = STATUS_CONFIG[s];
        const customs = byBase.get(s) ?? [];
        return (
          <div key={s}>
            {showBase(s) && <PickerItem
              selected={s === status && !current}
              hoverClassName={c.hoverBg}
              onClick={() => {
                onUpdate(current ? { status: s, custom_status_id: null } : { status: s });
                setOpen(false);
              }}
            >
              <StatusIcon status={s} className="h-3.5 w-3.5" />
              <span>{t(($) => $.status[s])}</span>
            </PickerItem>}
            {customs.map((cs) => (
              <PickerItem
                key={cs.id}
                selected={current?.id === cs.id}
                hoverClassName={c.hoverBg}
                onClick={() => {
                  // status rides along so the optimistic cache update lands
                  // the issue on the base status right away.
                  onUpdate({ custom_status_id: cs.id, status: cs.base_status });
                  setOpen(false);
                }}
              >
                <span className="w-3 shrink-0" aria-hidden />
                <StatusIcon status={s} className="h-3.5 w-3.5" />
                <span className="truncate">{cs.name}</span>
              </PickerItem>
            ))}
          </div>
        );
      })}
    </PropertyPicker>
  );
}
