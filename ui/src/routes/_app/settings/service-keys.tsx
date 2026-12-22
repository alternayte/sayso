import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";
import { useState } from "react";
import {
  createServiceKeyMutation,
  listRepositoriesOptions,
  listServiceKeysOptions,
  listServiceKeysQueryKey,
  revokeServiceKeyMutation,
} from "@/client/@tanstack/react-query.gen";
import type { NewServiceKeyBody, ServiceKeyBody } from "@/client/types.gen";
import { Button, ErrorAlert, PageHead } from "@/components/app-ui";
import { Alert } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Card, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/lib/copy";
import { requireRole } from "@/lib/guard";

export const Route = createFileRoute("/_app/settings/service-keys")({ beforeLoad: requireRole("admin"), component: ServiceKeys });

function ServiceKeys() {
  const qc = useQueryClient();
  const list = useQuery(listServiceKeysOptions());
  const refresh = () => qc.invalidateQueries({ queryKey: listServiceKeysQueryKey() });
  const [name, setName] = useState("");
  const [repos, setRepos] = useState<string[]>([]);
  const known = useQuery(listRepositoriesOptions());
  const [created, setCreated] = useState<NewServiceKeyBody | null>(null);
  const create = useMutation({
    ...createServiceKeyMutation(),
    onSuccess: async (k) => {
      setCreated(k);
      setName("");
      setRepos([]);
      await refresh();
    },
  });
  return (
    <>
      <PageHead title={t("servicekeys.title")} hint={t("servicekeys.hint")} />
      <div className="grid gap-5">
        <Card>
          <CardHeader>
            <CardTitle>{t("servicekeys.create")}</CardTitle>
          </CardHeader>
          <form
            className="flex flex-wrap items-end gap-2 p-4"
            onSubmit={(e) => {
              e.preventDefault();
              create.mutate({ body: { name, repositories: repos } });
            }}
          >
            <label className="min-w-[180px] flex-1">
              <span className="t-label">{t("servicekeys.name")}</span>
              <Input
                className="mt-1.5"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={t("servicekeys.name.placeholder")}
              />
            </label>
            <fieldset className="grid w-full gap-1.5">
              <legend className="t-label">{t("servicekeys.repositories")}</legend>
              <p className="t-hint">{t("servicekeys.repositories.hint")}</p>
              <ErrorAlert error={known.error} onRetry={() => known.refetch()} />
              <div className="flex flex-wrap gap-x-4 gap-y-1.5">
                {(known.data ?? []).map((r) => (
                  <label key={r.id} className="t-value flex items-center gap-2">
                    <Switch
                      checked={repos.includes(r.full_name)}
                      onCheckedChange={(on) => setRepos(on ? [...repos, r.full_name] : repos.filter((x) => x !== r.full_name))}
                    />
                    {r.full_name}
                  </label>
                ))}
              </div>
            </fieldset>
            {/* An empty list covers every repository: wait for the list, so a load error never gives a wider key. */}
            <Button type="submit" mutation={create} disabled={name.trim() === "" || !known.isSuccess}>
              {t("servicekeys.create")}
            </Button>
          </form>
          <ErrorAlert error={create.error} className="mx-4 mb-4" />
          {created ? (
            <div className="mx-4 mb-4 grid gap-2">
              <Alert>{t("servicekeys.once")}</Alert>
              <code
                className="t-value block min-w-0 break-all rounded border border-hairline bg-raised p-3 text-ink"
                aria-label={t("servicekeys.value")}
              >
                {created.key}
              </code>
              <div>
                <Button size="sm" variant="ghost" onClick={() => void navigator.clipboard?.writeText(created.key)}>
                  {t("servicekeys.copy")}
                </Button>
              </div>
            </div>
          ) : null}
        </Card>
        <Card className="overflow-x-auto">
          <CardHeader>
            <CardTitle>{t("servicekeys.keys")}</CardTitle>
          </CardHeader>
          {list.isPending ? (
            <Skeleton className="m-4 h-20" />
          ) : list.error ? (
            <ErrorAlert error={list.error} className="m-4" onRetry={() => list.refetch()} />
          ) : list.data.length === 0 ? (
            <p className="t-hint p-4">{t("servicekeys.empty")}</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("servicekeys.name")}</TableHead>
                  <TableHead>{t("servicekeys.prefix")}</TableHead>
                  <TableHead>{t("servicekeys.repositories")}</TableHead>
                  <TableHead>{t("servicekeys.created")}</TableHead>
                  <TableHead>{t("servicekeys.last_used")}</TableHead>
                  <TableHead>{t("servicekeys.state")}</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {list.data.map((k) => (
                  <KeyRow key={k.id} k={k} onChange={refresh} />
                ))}
              </TableBody>
            </Table>
          )}
        </Card>
      </div>
    </>
  );
}

function KeyRow({ k, onChange }: { k: ServiceKeyBody; onChange: () => void }) {
  const revoke = useMutation({ ...revokeServiceKeyMutation(), onSuccess: onChange });
  return (
    <TableRow>
      <TableCell className="t-value text-ink">{k.name}</TableCell>
      <TableCell className="t-value">{k.prefix}…</TableCell>
      <TableCell className="t-value">{k.repositories.length ? k.repositories.join(", ") : t("servicekeys.all")}</TableCell>
      <TableCell className="t-hint">
        {new Date(k.created_at).toLocaleString()} · {k.created_by}
      </TableCell>
      <TableCell className="t-hint">{k.last_used_at ? new Date(k.last_used_at).toLocaleString() : t("servicekeys.never")}</TableCell>
      <TableCell>
        {k.revoked_at ? (
          <Badge dot tone="danger">
            {t("servicekeys.revoked")} · {k.revoked_by}
          </Badge>
        ) : (
          <Badge dot tone="success">
            {t("servicekeys.active")}
          </Badge>
        )}
      </TableCell>
      <TableCell className="text-right">
        {k.revoked_at ? null : (
          <Button size="sm" variant="ghost" mutation={revoke} onClick={() => revoke.mutate({ path: { id: k.id } })}>
            {t("servicekeys.revoke")}
          </Button>
        )}
        <ErrorAlert error={revoke.error} />
      </TableCell>
    </TableRow>
  );
}
