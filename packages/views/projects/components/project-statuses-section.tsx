"use client";

import { useEffect, useState } from "react";
import { ChevronRight, ListChecks, Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";
import type { IssueStatus, ProjectCustomStatus } from "@agora/core/types";
import { useWorkspaceId } from "@agora/core/hooks";
import {
  PROJECT_BUILTIN_ORDER,
  customStatusesByBase,
  useProjectStatusSet,
} from "@agora/core/projects/statuses";
import {
  useCreateProjectStatus,
  useDeleteProjectStatus,
  useRenameProjectStatus,
  useSetProjectStatusVisibility,
} from "@agora/core/projects/mutations";
import { Switch } from "@agora/ui/components/ui/switch";
import { NativeSelect, NativeSelectOption } from "@agora/ui/components/ui/native-select";
import { StatusIcon } from "../../issues/components/status-icon";
import { useT } from "../../i18n";

// Per-project statuses. Every project has the built-in stages; owners and
// admins can show the optional Blocked / Cancelled and add custom statuses
// on top of a built-in stage ("Waiting for client" on In progress). A custom
// status behaves exactly like its stage for agents, QA and automations.
export function ProjectStatusesSection({ projectId }: { projectId: string }) {
  const { t } = useT("projects");
  const { t: tIssues } = useT("issues");
  const wsId = useWorkspaceId();
  const [open, setOpen] = useState(false);
  const set = useProjectStatusSet(wsId, open ? projectId : null);
  const byBase = customStatusesByBase(set);
  const canManage = set.can_manage;

  const createStatus = useCreateProjectStatus(projectId);
  const renameStatus = useRenameProjectStatus(projectId);
  const deleteStatus = useDeleteProjectStatus(projectId);
  const setVisibility = useSetProjectStatusVisibility(projectId);

  const [newName, setNewName] = useState("");
  const [newBase, setNewBase] = useState<IssueStatus>("in_progress");

  const fail = (err: unknown) =>
    toast.error(err instanceof Error && err.message ? err.message : t(($) => $.statuses.toast_failed));

  const add = () => {
    const name = newName.trim();
    if (!name) return;
    createStatus.mutate(
      { name, base_status: newBase },
      {
        onSuccess: () => setNewName(""),
        onError: fail,
      },
    );
  };

  const statusName = (s: IssueStatus) => tIssues(($) => $.status[s]);

  return (
    <div>
      <button
        type="button"
        className={`flex w-full items-center gap-1 rounded-md px-2 py-1 text-xs font-medium transition-colors mb-2 hover:bg-accent/70 ${open ? "" : "text-muted-foreground hover:text-foreground"}`}
        onClick={() => setOpen(!open)}
      >
        <ListChecks className="!size-3 shrink-0 text-muted-foreground" />
        {t(($) => $.statuses.section_header)}
        <ChevronRight
          className={`!size-3 shrink-0 stroke-[2.5] text-muted-foreground transition-transform ${open ? "rotate-90" : ""}`}
        />
      </button>
      {open && (
        <div className="space-y-2 pl-2">
          <p className="text-[10px] text-muted-foreground">{t(($) => $.statuses.description)}</p>

          <ul className="space-y-0.5">
            {PROJECT_BUILTIN_ORDER.map((s) => {
              const builtin = set.builtin.find((b) => b.status === s);
              const customs = byBase.get(s) ?? [];
              return (
                <li key={s}>
                  <div className="flex h-7 items-center gap-2 text-xs">
                    <StatusIcon status={s} className="h-3.5 w-3.5 shrink-0" />
                    <span className={`flex-1 truncate ${builtin?.visible === false ? "text-muted-foreground" : ""}`}>
                      {statusName(s)}
                    </span>
                    {builtin?.optional && (
                      <Switch
                        size="sm"
                        checked={builtin.visible}
                        disabled={!canManage}
                        aria-label={t(($) => $.statuses.show_optional, { status: statusName(s) })}
                        onCheckedChange={(visible: boolean) =>
                          setVisibility.mutate(
                            { status: s as "blocked" | "cancelled", visible },
                            { onError: fail },
                          )
                        }
                      />
                    )}
                  </div>
                  {customs.map((cs) => (
                    <CustomStatusRow
                      key={cs.id}
                      status={cs}
                      canManage={canManage}
                      onRename={(name) => renameStatus.mutate({ id: cs.id, name }, { onError: fail })}
                      onDelete={() =>
                        deleteStatus.mutate(cs.id, {
                          onSuccess: () =>
                            toast.success(t(($) => $.statuses.toast_deleted, { name: cs.name, base: statusName(s) })),
                          onError: fail,
                        })
                      }
                    />
                  ))}
                </li>
              );
            })}
          </ul>

          {canManage && (
            <div className="space-y-1.5 border-t pt-2">
              <span className="text-[10px] font-medium text-muted-foreground">{t(($) => $.statuses.add_label)}</span>
              <input
                type="text"
                value={newName}
                maxLength={40}
                onChange={(e) => setNewName(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") add();
                }}
                placeholder={t(($) => $.statuses.add_placeholder)}
                className="h-7 w-full rounded-md border bg-transparent px-2 text-xs outline-none placeholder:text-muted-foreground focus-visible:ring-1 focus-visible:ring-ring"
              />
              <div className="flex items-center gap-1.5">
                <span className="shrink-0 text-[10px] text-muted-foreground">{t(($) => $.statuses.behaves_like)}</span>
                <NativeSelect
                  size="sm"
                  className="min-w-0 flex-1"
                  value={newBase}
                  aria-label={t(($) => $.statuses.behaves_like)}
                  onChange={(e) => setNewBase(e.target.value as IssueStatus)}
                >
                  {PROJECT_BUILTIN_ORDER.map((s) => (
                    <NativeSelectOption key={s} value={s}>
                      {statusName(s)}
                    </NativeSelectOption>
                  ))}
                </NativeSelect>
                <button
                  type="button"
                  disabled={!newName.trim() || createStatus.isPending}
                  onClick={add}
                  className="inline-flex h-7 shrink-0 items-center gap-1 rounded-md border px-2 text-xs hover:bg-accent disabled:opacity-50"
                >
                  <Plus className="size-3" />
                  {t(($) => $.statuses.add_button)}
                </button>
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function CustomStatusRow({
  status,
  canManage,
  onRename,
  onDelete,
}: {
  status: ProjectCustomStatus;
  canManage: boolean;
  onRename: (name: string) => void;
  onDelete: () => void;
}) {
  const { t } = useT("projects");
  const [draft, setDraft] = useState(status.name);
  useEffect(() => setDraft(status.name), [status.name]);

  const commit = () => {
    const name = draft.trim();
    if (!name || name === status.name) {
      setDraft(status.name);
      return;
    }
    onRename(name);
  };

  return (
    <div className="flex h-7 items-center gap-2 pl-5 text-xs">
      <StatusIcon status={status.base_status} className="h-3 w-3 shrink-0" />
      {canManage ? (
        <input
          type="text"
          value={draft}
          maxLength={40}
          aria-label={t(($) => $.statuses.rename_label)}
          onChange={(e) => setDraft(e.target.value)}
          onBlur={commit}
          onKeyDown={(e) => {
            if (e.key === "Enter") (e.target as HTMLInputElement).blur();
            if (e.key === "Escape") setDraft(status.name);
          }}
          className="h-6 min-w-0 flex-1 rounded border border-transparent bg-transparent px-1 outline-none hover:border-border focus-visible:border-border"
        />
      ) : (
        <span className="flex-1 truncate">{status.name}</span>
      )}
      {canManage && (
        <button
          type="button"
          aria-label={t(($) => $.statuses.delete_label, { name: status.name })}
          onClick={onDelete}
          className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
        >
          <Trash2 className="size-3" />
        </button>
      )}
    </div>
  );
}
