import { Badge } from "@/components/ui/badge";
import { t, type CopyKey } from "@/lib/copy";
import { useChanged } from "@/motion";

const statusTone: Record<string, "success" | "accent" | "warning" | "danger" | undefined> = {
  done: "success",
  running: "accent",
  publishing: "accent",
  queued: "warning",
  failed: "danger",
  budget_exceeded: "danger",
  cancelled: undefined,
  skipped: undefined,
};

/** RoundStatus cross-fades on a change and its dot pulses once; a running dot breathes. */
export function RoundStatus({ status }: { status: string }) {
  const changed = useChanged(status);
  const live = liveStatus(status);
  return (
    <Badge
      key={status}
      dot
      tone={statusTone[status]}
      data-status={status}
      className={`${changed ? "fade-swap ring-pulse" : ""} ${live ? "dot-breathe" : ""}`}
    >
      {t(`round.status.${status}` as CopyKey)}
    </Badge>
  );
}

const verdictTone: Record<string, "success" | "warning" | "danger"> = {
  looks_good: "success",
  changes_suggested: "warning",
  blocking: "danger",
};

export function Verdict({ verdict }: { verdict?: string }) {
  if (!verdict) return <span className="t-hint">—</span>;
  return <Badge tone={verdictTone[verdict]}>{t(`verdict.${verdict}` as CopyKey)}</Badge>;
}

/** liveStatus reports whether a round or fix status can still change. */
export function liveStatus(status?: string) {
  return status === "queued" || status === "running" || status === "publishing";
}

export function sha7(sha: string) {
  return sha.slice(0, 7);
}
