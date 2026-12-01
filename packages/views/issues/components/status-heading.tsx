import type { IssueStatus } from "@agora/core/types";
import { StatusIcon } from "./status-icon";
import { useT } from "../../i18n";

export function StatusHeading({
  status,
  count,
  label,
}: {
  status: IssueStatus;
  count: number;
  /** Overrides the built-in name (a project's custom status). */
  label?: string;
}) {
  const { t } = useT("issues");
  return (
    <div className="flex items-center gap-2">
      <span className="inline-flex items-center gap-1.5 text-xs font-semibold">
        <StatusIcon status={status} className="h-3 w-3" />
        {label ?? t(($) => $.status[status])}
      </span>
      <span className="text-xs text-muted-foreground">{count}</span>
    </div>
  );
}
