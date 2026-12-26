import { useMutation } from "@tanstack/react-query";
import { createFileRoute, Link } from "@tanstack/react-router";
import { useState } from "react";
import { authorizeCliMutation } from "@/client/@tanstack/react-query.gen";
import { Button, ErrorAlert, PageHead } from "@/components/app-ui";
import { Alert } from "@/components/ui/alert";
import { Card } from "@/components/ui/card";
import { t } from "@/lib/copy";

type Search = { port?: number; state?: string; challenge?: string; name?: string };

export const Route = createFileRoute("/_app/cli/authorize")({
  validateSearch: (s: Record<string, unknown>): Search => {
    const port = Number(s.port);
    return {
      ...(Number.isInteger(port) && port >= 1024 && port <= 65535 ? { port } : {}),
      ...(typeof s.state === "string" && /^[A-Za-z0-9_-]{20,128}$/.test(s.state) ? { state: s.state } : {}),
      ...(typeof s.challenge === "string" && /^[A-Za-z0-9_-]{43}$/.test(s.challenge) ? { challenge: s.challenge } : {}),
      ...(typeof s.name === "string" && s.name.trim() !== "" ? { name: s.name.trim().slice(0, 100) } : {}),
    };
  },
  component: Authorize,
});

function Authorize() {
  const { port, state, challenge, name } = Route.useSearch();
  const { me } = Route.useRouteContext();
  const [outcome, setOutcome] = useState<"done" | "denied" | null>(null);
  const approve = useMutation({
    ...authorizeCliMutation(),
    onSuccess: ({ code }) => {
      setOutcome("done");
      // The CLI listens only on the loopback address of this machine.
      window.location.assign(`http://127.0.0.1:${port}/callback?${new URLSearchParams({ code, state: state ?? "" })}`);
    },
  });
  const valid = port !== undefined && state !== undefined && challenge !== undefined && name !== undefined;
  return (
    <>
      <PageHead title={t("cli.title")} />
      <Card className="max-w-[560px] p-5">
        {!valid ? (
          <Alert tone="danger">{t("cli.bad")}</Alert>
        ) : outcome === "done" ? (
          <Alert tone="success">{t("cli.done")}</Alert>
        ) : outcome === "denied" ? (
          <Alert>{t("cli.denied")}</Alert>
        ) : (
          <div className="grid gap-4">
            <p>{t("cli.body", { name, login: me.login })}</p>
            <p className="t-hint">{t("cli.check")}</p>
            <ErrorAlert error={approve.error} />
            <div className="flex gap-2">
              <Button variant="primary" mutation={approve} onClick={() => approve.mutate({ body: { name, challenge } })}>
                {t("cli.approve")}
              </Button>
              <Button variant="ghost" onClick={() => setOutcome("denied")}>
                {t("cli.deny")}
              </Button>
            </div>
          </div>
        )}
        {outcome === "denied" || !valid ? (
          <Link to="/" className="link t-hint mt-4 inline-block">
            {t("nav.home")}
          </Link>
        ) : null}
      </Card>
    </>
  );
}
