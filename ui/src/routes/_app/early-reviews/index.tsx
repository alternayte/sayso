import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute, Link } from "@tanstack/react-router";
import { cancelEarlyReviewMutation, listEarlyReviewsOptions, listEarlyReviewsQueryKey } from "@/client/@tanstack/react-query.gen";
import type { EarlyItem } from "@/client/types.gen";
import { Button, ErrorAlert, PageHead } from "@/components/app-ui";
import { Card } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/lib/copy";
import { liveStatus, RoundStatus, sha7, Verdict } from "@/lib/review";
import { atLeast, type Me } from "@/lib/session";

export const Route = createFileRoute("/_app/early-reviews/")({ component: EarlyReviews });

/** httpLink keeps only an http or https link from outside. */
function httpLink(s: string | undefined) {
  if (!s) return undefined;
  try {
    const u = new URL(s);
    return u.protocol === "http:" || u.protocol === "https:" ? u.toString() : undefined;
  } catch {
    return undefined;
  }
}

function EarlyReviews() {
  const { me } = Route.useRouteContext();
  const list = useQuery({
    ...listEarlyReviewsOptions(),
    placeholderData: keepPreviousData,
    refetchInterval: (q) => (q.state.data?.some((e) => liveStatus(e.status)) ? 2000 : false),
  });
  return (
    <>
      <PageHead title={t("early.title")} hint={t("early.hint")} />
      {list.isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : list.error ? (
        <ErrorAlert error={list.error} onRetry={() => list.refetch()} />
      ) : list.data.length === 0 ? (
        <Card className="p-6">
          <p className="t-hint">{t("early.empty")}</p>
        </Card>
      ) : (
        <Card className="relative overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("early.change")}</TableHead>
                <TableHead>{t("early.status")}</TableHead>
                <TableHead>{t("early.verdict")}</TableHead>
                <TableHead>{t("early.posted")}</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {list.data.map((e) => (
                <EarlyRow key={e.id} e={e} me={me} />
              ))}
            </TableBody>
          </Table>
        </Card>
      )}
    </>
  );
}

function EarlyRow({ e, me }: { e: EarlyItem; me: Me }) {
  const qc = useQueryClient();
  const cancel = useMutation({
    ...cancelEarlyReviewMutation(),
    onSuccess: () => qc.invalidateQueries({ queryKey: listEarlyReviewsQueryKey() }),
  });
  const run = httpLink(e.run_url);
  const [owner = "", name = ""] = e.repository.split("/");
  return (
    <TableRow>
      <TableCell className="min-w-[18rem]">
        <Link to="/rounds/$id" params={{ id: e.round_id }} className="link block">
          {e.title}
        </Link>
        <span className="mt-0.5 flex flex-wrap gap-x-2">
          <span className="t-value t-hint">{e.repository}</span>
          <span className="t-hint">{t("early.by", { who: e.requested_by })}</span>
          {run ? (
            <a href={run} className="link t-hint" target="_blank" rel="noreferrer noopener">
              {t("early.run")}
            </a>
          ) : null}
        </span>
      </TableCell>
      <TableCell>
        <span className="grid max-w-[32rem] justify-items-start gap-0.5">
          <RoundStatus status={e.status} />
          {e.reason ? <span className="t-hint break-all">{e.reason}</span> : null}
        </span>
      </TableCell>
      <TableCell>
        <Verdict verdict={e.verdict} />
      </TableCell>
      <TableCell>
        {e.posted ? (
          <Link to="/reviews/$owner/$name/$number" params={{ owner, name, number: String(e.posted.pull_request) }} className="link t-value">
            #{e.posted.pull_request} · {sha7(e.posted.head_sha)}
          </Link>
        ) : (
          <span className="t-hint">{e.pull_request ? t("early.for", { number: e.pull_request }) : "—"}</span>
        )}
      </TableCell>
      <TableCell className="text-right">
        {atLeast(me.role, "maintainer") && (e.status === "queued" || e.status === "running") ? (
          <Button size="sm" variant="ghost" mutation={cancel} onClick={() => cancel.mutate({ path: { id: e.id } })}>
            {t("early.cancel")}
          </Button>
        ) : null}
        <ErrorAlert error={cancel.error} />
      </TableCell>
    </TableRow>
  );
}
