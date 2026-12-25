import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { createFileRoute, Link } from "@tanstack/react-router";
import { cancelRoundMutation, getRoundOptions, getRoundQueryKey, saveSteeringReviewMutation } from "@/client/@tanstack/react-query.gen";
import type { Annotation, Finding, Hypothesis, SignalBody, StageTime, SteeringNote } from "@/client/types.gen";
import { Input } from "@/components/ui/input";
import { atLeast } from "@/lib/session";
import { Button, ErrorAlert, PageHead } from "@/components/app-ui";
import { SafeMarkdown } from "@/components/markdown";
import { Alert } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Card, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/lib/copy";
import { liveStatus, RoundStatus, sha7, Verdict } from "@/lib/review";
import { FindingRow } from "../reviews/$owner.$name.$number";

export const Route = createFileRoute("/_app/rounds/$id")({
  loader: ({ context, params }) => void context.queryClient.prefetchQuery(getRoundOptions({ path: { id: params.id } })),
  component: Round,
});

function SteeringCard({ id, signals, saved, canEdit }: { id: string; signals: SignalBody[]; saved?: SteeringNote; canEdit: boolean }) {
  const qc = useQueryClient();
  const [tags, setTags] = useState((saved?.tags ?? []).join(", "));
  const [note, setNote] = useState(saved?.note ?? "");
  const save = useMutation({
    ...saveSteeringReviewMutation(),
    onSuccess: () => qc.invalidateQueries({ queryKey: getRoundQueryKey({ path: { id } }) }),
  });
  if (signals.length === 0 && !saved) return null;
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("round.steering")}</CardTitle>
      </CardHeader>
      <div className="grid gap-4 p-4">
        <ul aria-label={t("review.signals")} className="grid gap-1 text-[13px]">
          {signals.map((s) => (
            <li key={`${s.type}-${s.at}`} className="flex flex-wrap gap-3">
              <span className="t-value text-ink">{s.type}</span>
              {s.finding ? <span className="t-value">{s.finding}</span> : null}
              <span className="t-hint">{s.actor}</span>
            </li>
          ))}
        </ul>
        {saved ? <p className="t-hint">{t("round.steering.saved", { author: saved.author })}</p> : null}
        {canEdit ? (
          <form
            className="grid max-w-[640px] gap-3"
            onSubmit={(e) => {
              e.preventDefault();
              save.mutate({
                path: { id },
                body: {
                  tags: tags
                    .split(",")
                    .map((x) => x.trim())
                    .filter(Boolean),
                  note,
                },
              });
            }}
          >
            <div className="grid gap-1.5">
              <label className="t-label" htmlFor="steer-tags">
                {t("round.steering.tags")}
              </label>
              <Input mono id="steer-tags" value={tags} onChange={(e) => setTags(e.target.value)} />
            </div>
            <div className="grid gap-1.5">
              <label className="t-label" htmlFor="steer-note">
                {t("round.steering.note")}
              </label>
              <textarea id="steer-note" className="control min-h-20" value={note} onChange={(e) => setNote(e.target.value)} />
            </div>
            <ErrorAlert error={save.error} />
            <div>
              <Button type="submit" variant="primary" mutation={save}>
                {t("round.steering.save")}
              </Button>
            </div>
          </form>
        ) : null}
      </div>
    </Card>
  );
}

const noTarget = /^no_model_target: stage (\S+), profile (.+)$/;

/** Reason shows why a round failed. A stage profile without a model target links to the model settings. */
function Reason({ reason }: { reason: string }) {
  if (!reason.startsWith("no_model_target")) return <p className="text-ink">{reason}</p>;
  const m = noTarget.exec(reason);
  return (
    <Alert tone="danger" className="flex-wrap items-center gap-x-3">
      <span>{m ? t("profile.no_target", { stage: m[1] ?? "", profile: m[2] ?? "" }) : reason}</span>
      <Link to="/settings/models" className="link">
        {t("profile.no_target.link")}
      </Link>
    </Alert>
  );
}

const levelTone = { failure: "danger", warning: "warning", notice: undefined } as const;

/** Annotations lists the check run annotations of the round. A preview stored before annotations existed has none. */
function Annotations({ items }: { items?: Annotation[] | null }) {
  if (!items?.length) return null;
  return (
    <section aria-label={t("round.annotations")} className="grid min-w-0 grid-cols-1 gap-2 border-t border-hairline pt-4">
      <h3 className="t-label">{t("round.annotations")}</h3>
      <ul className="grid gap-1.5 text-[13px]">
        {items.map((a) => (
          <li key={`${a.finding_id}-${a.path}-${a.start_line}`} className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <Badge tone={levelTone[a.level]}>{t(`annotation.${a.level}`)}</Badge>
            <span className="t-value">
              {a.path}:{a.start_line}
              {a.end_line > a.start_line ? `-${a.end_line}` : ""}
            </span>
            <span className="text-ink">{a.title}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}

/** Unchallenged lists the findings of the review stage of a round that failed before the challenge stage. */
function Unchallenged({ findings }: { findings: Finding[] }) {
  return (
    <Card className="overflow-x-auto">
      <CardHeader>
        <CardTitle>{t("round.unchallenged")}</CardTitle>
      </CardHeader>
      <p className="t-hint px-4 pt-3">{t("round.unchallenged.note")}</p>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("finding.severity")}</TableHead>
            <TableHead>{t("finding.title")}</TableHead>
            <TableHead>{t("finding.location")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {findings.map((f) => (
            <TableRow key={f.candidate_id}>
              <TableCell>
                <span className="flex flex-wrap items-center gap-2">
                  {f.severity}
                  {f.pre_existing ? <Badge>{t("finding.pre_existing")}</Badge> : null}
                </span>
              </TableCell>
              <TableCell className="min-w-[16rem]">{f.title}</TableCell>
              <TableCell className="t-value">
                {f.path}:{f.start_line}
                {f.end_line > f.start_line ? `-${f.end_line}` : ""}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </Card>
  );
}

const outcomeTone: Record<string, "warning" | "danger" | undefined> = { finding: "warning", dismissed: undefined, incomplete: "danger" };

/** Plan lists the hypotheses of the plan stage with the outcome of each probe (fast review spec). */
function Plan({ hypotheses }: { hypotheses: Hypothesis[] }) {
  return (
    <Card className="overflow-x-auto">
      <CardHeader>
        <CardTitle>{t("round.plan")}</CardTitle>
      </CardHeader>
      <p className="t-hint px-4 pt-3">{hypotheses.length ? t("round.plan.note") : t("round.plan.none")}</p>
      {hypotheses.length ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("round.plan.id")}</TableHead>
              <TableHead>{t("round.plan.title")}</TableHead>
              <TableHead>{t("round.plan.outcome")}</TableHead>
              <TableHead>{t("round.plan.detail")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {hypotheses.map((h) => (
              <TableRow key={h.id}>
                <TableCell className="t-value">{h.id}</TableCell>
                <TableCell className="min-w-[16rem]">
                  <span className="grid gap-1">
                    <span className="text-ink">{h.title}</span>
                    <span className="t-hint">{h.files.join(", ")}</span>
                  </span>
                </TableCell>
                <TableCell>
                  <Badge tone={outcomeTone[h.outcome]}>{t(`round.plan.outcome.${h.outcome}`)}</Badge>
                </TableCell>
                <TableCell className="min-w-[16rem] t-hint">
                  {h.outcome === "finding" && h.candidate_ids?.length
                    ? t("round.plan.candidates", { ids: h.candidate_ids.join(", ") })
                    : (h.detail ?? "")}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
    </Card>
  );
}

function seconds(ms: number): string {
  return ms < 10000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.round(ms / 1000)} s`;
}

/** StageTimes shows when each stage of the agent run started and how long it ran, on one time axis. */
function StageTimes({ stages }: { stages: StageTime[] }) {
  const start = Math.min(...stages.map((s) => Date.parse(s.start)));
  const end = Math.max(...stages.map((s) => Date.parse(s.end)));
  const span = Math.max(1, end - start);
  return (
    <Card className="grid gap-3 p-4">
      <h2 className="t-section">{t("round.stages")}</h2>
      <ol aria-label={t("round.stages.label")} className="grid gap-2 text-[13px]">
        {stages.map((s) => (
          <li key={s.stage} className="grid grid-cols-[7rem_1fr_4rem] items-center gap-3">
            <span className="t-value truncate text-ink">{s.stage}</span>
            <span className="relative h-2 rounded-full bg-raised">
              <span
                className="absolute inset-y-0 rounded-full bg-mute"
                ref={(el) => {
                  if (!el) return;
                  el.style.setProperty("left", `${((Date.parse(s.start) - start) / span) * 100}%`);
                  el.style.setProperty("width", `${Math.max(1, (s.duration_ms / span) * 100)}%`);
                }}
              />
            </span>
            <span className="t-hint tabular text-right">{seconds(s.duration_ms)}</span>
          </li>
        ))}
      </ol>
    </Card>
  );
}

function Round() {
  const { id } = Route.useParams();
  const { me } = Route.useRouteContext();
  const qc = useQueryClient();
  const q = useQuery({
    ...getRoundOptions({ path: { id } }),
    refetchInterval: (query) => (liveStatus(query.state.data?.status) ? 2000 : false),
  });
  const cancel = useMutation({
    ...cancelRoundMutation(),
    onSettled: () => qc.invalidateQueries({ queryKey: getRoundQueryKey({ path: { id } }) }),
  });
  const r = q.data;
  const [owner = "", name = ""] = (r?.repository ?? "/").split("/");
  return (
    <>
      {r && r.number === 0 ? (
        <p className="t-crumb mb-2">
          <Link to="/early-reviews" className="link">
            {t("round.early.crumb", { repository: r.repository })}
          </Link>
        </p>
      ) : r ? (
        <p className="t-crumb mb-2">
          <Link to="/reviews/$owner/$name/$number" params={{ owner, name, number: String(r.number) }} className="link">
            {r.repository}#{r.number}
          </Link>
        </p>
      ) : null}
      <PageHead
        title={
          r
            ? r.number === 0
              ? t("round.early.title", { title: r.early_title ?? "" })
              : t("round.title", { sha: sha7(r.head_sha) })
            : t("round.loading")
        }
        actions={
          r ? (
            <div className="flex items-center gap-3">
              {r.agent_run_id ? (
                <Link to="/runs/$id" params={{ id: r.agent_run_id }} className="link">
                  {t("round.run")}
                </Link>
              ) : null}
              <a className="link" href={`/api/v1/rounds/${id}/case`} download>
                {t("round.export")}
              </a>
              {r.temporal_url ? (
                <a className="link" href={r.temporal_url}>
                  {t("temporal.link")}
                </a>
              ) : null}
              {r.can_cancel ? (
                <Button size="sm" variant="ghost" mutation={cancel} onClick={() => cancel.mutate({ path: { id } })}>
                  {t("round.cancel")}
                </Button>
              ) : null}
            </div>
          ) : null
        }
      />
      {q.isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : q.error ? (
        <ErrorAlert error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <div className="grid gap-5">
          <ErrorAlert error={cancel.error} />
          <Card className="grid gap-3 p-4">
            <div className="flex flex-wrap items-center gap-3">
              <RoundStatus status={q.data.status} />
              <Verdict verdict={q.data.verdict} />
              {q.data.risk ? <span className="t-hint">{t("round.risk", { risk: q.data.risk })}</span> : null}
              <span className="t-hint">{t("round.trigger", { trigger: q.data.trigger })}</span>
            </div>
            {q.data.status === "queued" && q.data.waits_for ? <p className="text-ink">{q.data.waits_for}</p> : null}
            {q.data.reason ? <Reason reason={q.data.reason} /> : null}
            {q.data.mode === "shadow" ? <Alert>{t("round.shadow")}</Alert> : null}
            {q.data.unchecked?.length ? <Alert>{t("round.unchecked", { ids: q.data.unchecked.join(", ") })}</Alert> : null}
          </Card>
          {q.data.early_description ? (
            <Card className="grid gap-3 p-4">
              <h2 className="t-section">{t("round.description")}</h2>
              <p className="text-ink text-[13px] wrap-anywhere whitespace-pre-wrap">{q.data.early_description}</p>
            </Card>
          ) : null}
          {q.data.assessment ? (
            <Card className="grid gap-3 p-4">
              <h2 className="t-section">{t("round.assessment")}</h2>
              <p className="text-ink">{q.data.assessment.tldr}</p>
              {q.data.assessment.impact.length > 0 ? (
                <ul className="grid gap-1 text-[13px]">
                  {q.data.assessment.impact.map((i) => (
                    <li key={i.area}>
                      <span className="t-value text-ink">{i.area}</span> <span className="t-hint">{i.why}</span>
                    </li>
                  ))}
                </ul>
              ) : null}
            </Card>
          ) : null}
          {q.data.findings.length > 0 ? (
            <Card className="overflow-x-auto">
              <CardHeader>
                <CardTitle>{t("round.findings")}</CardTitle>
              </CardHeader>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t("finding.id")}</TableHead>
                    <TableHead>{t("finding.severity")}</TableHead>
                    <TableHead>{t("finding.title")}</TableHead>
                    <TableHead>{t("finding.location")}</TableHead>
                    <TableHead>{t("finding.status")}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {q.data.findings.map((f) => (
                    <FindingRow key={f.id} f={f} />
                  ))}
                </TableBody>
              </Table>
            </Card>
          ) : null}
          {q.data.agent_run_id && !liveStatus(q.data.status) && q.data.stage_times.some((s) => s.stage === "plan") ? (
            <Plan hypotheses={q.data.hypotheses} />
          ) : null}
          {q.data.stage_times.length ? <StageTimes stages={q.data.stage_times} /> : null}
          <SteeringCard id={id} signals={q.data.signals} saved={q.data.steering_review} canEdit={atLeast(me.role, "maintainer")} />
          {q.data.preview ? (
            <Card>
              <CardHeader>
                <CardTitle>{t("round.output")}</CardTitle>
              </CardHeader>
              <div className="grid gap-4 p-4">
                <section aria-label={t("round.output.summary")} className="grid min-w-0 grid-cols-1 gap-2">
                  <h3 className="t-label">{t("round.output.summary")}</h3>
                  <SafeMarkdown text={q.data.preview.summary} />
                </section>
                <Annotations items={q.data.preview.annotations} />
                {q.data.preview.comments.map((c) => (
                  <section
                    key={c.finding_id}
                    aria-label={`${c.path}:${c.line}`}
                    className="grid min-w-0 grid-cols-1 gap-2 border-t border-hairline pt-4"
                  >
                    <h3 className="t-value text-ink">
                      {c.path}:{c.line}
                    </h3>
                    <SafeMarkdown text={c.body} />
                  </section>
                ))}
              </div>
            </Card>
          ) : null}
          {q.data.preview?.unchallenged?.length ? <Unchallenged findings={q.data.preview.unchallenged} /> : null}
          {q.data.config ? (
            <Card>
              <CardHeader>
                <CardTitle>{t("round.config")}</CardTitle>
              </CardHeader>
              <pre
                tabIndex={0}
                aria-label={t("round.config")}
                className="control control-mono m-4 max-h-96 overflow-auto whitespace-pre-wrap"
              >
                {JSON.stringify(q.data.config, null, 2)}
              </pre>
            </Card>
          ) : null}
        </div>
      )}
    </>
  );
}
