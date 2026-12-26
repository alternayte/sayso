import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";
import { useState } from "react";
import {
  createPersonalTokenMutation,
  listPersonalTokensOptions,
  listPersonalTokensQueryKey,
  revokePersonalTokenMutation,
} from "@/client/@tanstack/react-query.gen";
import type { NewPersonalTokenBody, PersonalTokenBody } from "@/client/types.gen";
import { Button, ErrorAlert, PageHead } from "@/components/app-ui";
import { Alert } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Card, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/lib/copy";

export const Route = createFileRoute("/_app/settings/tokens")({ component: Tokens });

function Tokens() {
  const qc = useQueryClient();
  const list = useQuery(listPersonalTokensOptions());
  const refresh = () => qc.invalidateQueries({ queryKey: listPersonalTokensQueryKey() });
  const [name, setName] = useState("");
  const [created, setCreated] = useState<NewPersonalTokenBody | null>(null);
  const create = useMutation({
    ...createPersonalTokenMutation(),
    onSuccess: async (k) => {
      setCreated(k);
      setName("");
      await refresh();
    },
  });
  return (
    <>
      <PageHead title={t("tokens.title")} hint={t("tokens.hint")} />
      <div className="grid gap-5">
        <Card>
          <CardHeader>
            <CardTitle>{t("tokens.create")}</CardTitle>
          </CardHeader>
          <form
            className="flex flex-wrap items-end gap-2 p-4"
            onSubmit={(e) => {
              e.preventDefault();
              create.mutate({ body: { name } });
            }}
          >
            <label className="min-w-[180px] flex-1">
              <span className="t-label">{t("tokens.name")}</span>
              <Input className="mt-1.5" value={name} onChange={(e) => setName(e.target.value)} placeholder={t("tokens.name.placeholder")} />
            </label>
            <Button type="submit" mutation={create} disabled={name.trim() === ""}>
              {t("tokens.create")}
            </Button>
          </form>
          <ErrorAlert error={create.error} className="mx-4 mb-4" />
          {created ? (
            <div className="mx-4 mb-4 grid gap-2">
              <Alert>{t("tokens.once")}</Alert>
              <code
                className="t-value block min-w-0 break-all rounded border border-hairline bg-raised p-3 text-ink"
                aria-label={t("tokens.value")}
              >
                {created.token}
              </code>
              <div>
                <Button size="sm" variant="ghost" onClick={() => void navigator.clipboard?.writeText(created.token)}>
                  {t("tokens.copy")}
                </Button>
              </div>
            </div>
          ) : null}
        </Card>
        <Card className="overflow-x-auto">
          <CardHeader>
            <CardTitle>{t("tokens.tokens")}</CardTitle>
          </CardHeader>
          {list.isPending ? (
            <Skeleton className="m-4 h-20" />
          ) : list.error ? (
            <ErrorAlert error={list.error} className="m-4" onRetry={() => list.refetch()} />
          ) : list.data.length === 0 ? (
            <p className="t-hint p-4">{t("tokens.empty")}</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("tokens.name")}</TableHead>
                  <TableHead>{t("tokens.prefix")}</TableHead>
                  <TableHead>{t("tokens.created")}</TableHead>
                  <TableHead>{t("tokens.expires")}</TableHead>
                  <TableHead>{t("tokens.last_used")}</TableHead>
                  <TableHead>{t("tokens.state")}</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {list.data.map((k) => (
                  <TokenRow key={k.id} k={k} onChange={refresh} />
                ))}
              </TableBody>
            </Table>
          )}
        </Card>
      </div>
    </>
  );
}

function TokenRow({ k, onChange }: { k: PersonalTokenBody; onChange: () => void }) {
  const revoke = useMutation({ ...revokePersonalTokenMutation(), onSuccess: onChange });
  const expired = k.expired;
  return (
    <TableRow>
      <TableCell className="t-value text-ink">{k.name}</TableCell>
      <TableCell className="t-value">{k.prefix}…</TableCell>
      <TableCell className="t-hint">{new Date(k.created_at).toLocaleString()}</TableCell>
      <TableCell className="t-hint">{new Date(k.expires_at).toLocaleDateString()}</TableCell>
      <TableCell className="t-hint">{k.last_used_at ? new Date(k.last_used_at).toLocaleString() : t("tokens.never")}</TableCell>
      <TableCell>
        {k.revoked_at ? (
          <Badge dot tone="danger">
            {t("tokens.revoked")}
          </Badge>
        ) : expired ? (
          <Badge dot tone="neutral">
            {t("tokens.expired")}
          </Badge>
        ) : (
          <Badge dot tone="success">
            {t("tokens.active")}
          </Badge>
        )}
      </TableCell>
      <TableCell className="text-right">
        {k.revoked_at || expired ? null : (
          <Button size="sm" variant="ghost" mutation={revoke} onClick={() => revoke.mutate({ path: { id: k.id } })}>
            {t("tokens.revoke")}
          </Button>
        )}
        <ErrorAlert error={revoke.error} />
      </TableCell>
    </TableRow>
  );
}
