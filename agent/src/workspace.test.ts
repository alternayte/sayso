import { execFileSync, spawn } from "node:child_process";
import {
  existsSync,
  mkdtempSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { afterEach, describe, expect, test } from "vitest";
import type { NewEvent } from "./api.js";
import type { Spec } from "./protocol/index.js";
import {
  addTree,
  isLocalCloneUrl,
  prepare,
  resetTree,
  submoduleGitConfig,
} from "./workspace.js";

const tempDirs: string[] = [];

function makeTempDir(prefix: string): string {
  const dir = mkdtempSync(join(tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop()!;
    rmSync(dir, { recursive: true, force: true });
  }
});

function gitRun(cwd: string, args: string[]): string {
  return execFileSync("git", args, {
    cwd,
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "Test Author",
      GIT_AUTHOR_EMAIL: "author@acme.test",
      GIT_COMMITTER_NAME: "Test Author",
      GIT_COMMITTER_EMAIL: "author@acme.test",
      GIT_CONFIG_COUNT: "1",
      GIT_CONFIG_KEY_0: "protocol.file.allow",
      GIT_CONFIG_VALUE_0: "always",
    },
    stdio: ["ignore", "pipe", "pipe"],
  })
    .toString()
    .trim();
}

function createBareRepo(
  gitRoot: string,
  fullName: string,
  files: Record<string, string>,
): { bare: string; work: string; sha: string } {
  const bare = join(gitRoot, `${fullName}.git`);
  mkdirSync(bare, { recursive: true });
  gitRun(bare, ["init", "--bare", "--quiet"]);
  gitRun(bare, ["config", "uploadpack.allowReachableSHA1InWant", "true"]);
  gitRun(bare, ["config", "uploadpack.allowAnySHA1InWant", "true"]);
  gitRun(bare, ["config", "uploadpack.allowFilter", "true"]);
  const work = makeTempDir("sayso-work-");
  gitRun(work, ["init", "--quiet"]);
  gitRun(work, ["checkout", "-q", "-b", "main"]);
  gitRun(work, ["remote", "add", "origin", bare]);
  for (const [rel, content] of Object.entries(files)) {
    mkdirSync(dirname(join(work, rel)), { recursive: true });
    writeFileSync(join(work, rel), content);
  }
  gitRun(work, ["add", "."]);
  gitRun(work, ["commit", "-q", "-m", "initial"]);
  gitRun(work, ["push", "-q", "origin", "main"]);
  return { bare, work, sha: gitRun(work, ["rev-parse", "HEAD"]) };
}

interface GitHttpServer {
  url: string;
  requests: { path: string; auth: string }[];
  close: () => Promise<void>;
}

async function startGitHttpServer(
  gitRoot: string,
  authorize: (path: string, authHeader: string) => boolean,
  rewritePath: (path: string) => string = (p) => p,
): Promise<GitHttpServer> {
  const requests: { path: string; auth: string }[] = [];
  const server: Server = createServer((req, res) => {
    const rawUrl = new URL(req.url ?? "/", "http://127.0.0.1");
    const auth = req.headers.authorization ?? "";
    requests.push({ path: rawUrl.pathname, auth });
    if (!authorize(rawUrl.pathname, auth)) {
      res.writeHead(403, { "Content-Type": "text/plain" });
      res.end("forbidden");
      return;
    }
    let pathInfo = rewritePath(rawUrl.pathname);
    if (
      !pathInfo.endsWith(".git") &&
      !pathInfo.includes(".git/") &&
      (pathInfo.endsWith("/info/refs") || pathInfo.endsWith("/git-upload-pack"))
    ) {
      pathInfo = pathInfo.replace(/\/(info\/refs|git-upload-pack)$/, ".git/$1");
    }
    const proc = spawn("git", ["http-backend"], {
      env: {
        ...process.env,
        GIT_PROJECT_ROOT: gitRoot,
        GIT_HTTP_EXPORT_ALL: "1",
        PATH_INFO: pathInfo,
        QUERY_STRING: rawUrl.search.slice(1),
        REQUEST_METHOD: req.method ?? "GET",
        CONTENT_TYPE: req.headers["content-type"] ?? "",
        CONTENT_LENGTH: req.headers["content-length"] ?? "",
        HTTP_GIT_PROTOCOL: String(req.headers["git-protocol"] ?? ""),
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    req.pipe(proc.stdin);
    let raw = Buffer.alloc(0);
    proc.stdout.on("data", (chunk: Buffer) => {
      raw = Buffer.concat([raw, chunk]);
    });
    proc.on("close", () => {
      const split = raw.indexOf("\r\n\r\n");
      const sepLen = split >= 0 ? 4 : 2;
      const idx = split >= 0 ? split : raw.indexOf("\n\n");
      const headerText = idx >= 0 ? raw.subarray(0, idx).toString("utf8") : "";
      const body = idx >= 0 ? raw.subarray(idx + sepLen) : raw;
      let status = 200;
      const headers: Record<string, string> = {};
      for (const line of headerText.split(/\r?\n/)) {
        const colon = line.indexOf(":");
        if (colon < 0) continue;
        const name = line.slice(0, colon).trim();
        const value = line.slice(colon + 1).trim();
        if (name.toLowerCase() === "status") {
          status = Number.parseInt(value, 10) || 200;
        } else {
          headers[name] = value;
        }
      }
      res.writeHead(status, headers);
      res.end(body);
    });
  });
  await new Promise<void>((resolve) =>
    server.listen(0, "127.0.0.1", () => resolve()),
  );
  const addr = server.address();
  if (!addr || typeof addr === "string") throw new Error("unexpected address");
  return {
    url: `http://127.0.0.1:${addr.port}`,
    requests,
    close: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

function basicHeader(user: string, secret: string): string {
  return `Basic ${Buffer.from(`${user}:${secret}`).toString("base64")}`;
}

function makeSpec(overrides: Partial<Spec>): Spec {
  return {
    run_id: "01960000-0000-7000-8000-000000000001",
    kind: "round",
    stages: ["review"],
    repository: {
      full_name: "acme/payments",
      clone_url: "https://github.com/acme/payments.git",
      default_branch: "main",
      token: "repo-install-token",
    },
    base_sha: "",
    head_sha: "",
    pull_request: {
      number: 1,
      title: "Update shared submodule",
      body: "",
      labels: [],
      author: "dev-alice",
      diff_stat: "",
      changed_files: [],
    },
    ledger: [],
    overlay: {
      block: true,
      toolchain: "none",
      restore: "none",
    },
    skill: { source: "builtin", name: "default", files: {} },
    profiles: { review: "review" },
    models: [],
    mcp: [],
    extensions: [],
    feeds: [],
    limits: {
      max_findings: 25,
      max_tool_calls_per_stage: 50,
      timeout_seconds: 60,
      setup_timeout_seconds: 60,
      challenge_min_severity: "minor",
    },
    prompts: {
      global: { version: "1", text: "" },
      repository: { version: "1", text: "" },
      file: { version: "1", text: "" },
    },
    execution: false,
    ...overrides,
  };
}

function walkFiles(dir: string): string[] {
  const out: string[] = [];
  if (!existsSync(dir)) return out;
  for (const name of readdirSync(dir)) {
    const full = join(dir, name);
    const st = statSync(full);
    if (st.isDirectory()) out.push(...walkFiles(full));
    else if (st.isFile()) out.push(full);
  }
  return out;
}

describe("git submodules in workspace preparation", () => {
  test("detects local vs remote clone URLs", () => {
    expect(isLocalCloneUrl("/tmp/acme/payments.git")).toBe(true);
    expect(isLocalCloneUrl("file:///tmp/acme/payments.git")).toBe(true);
    expect(isLocalCloneUrl("https://github.com/acme/payments.git")).toBe(false);
    expect(isLocalCloneUrl("http://127.0.0.1:9000/acme/payments.git")).toBe(
      false,
    );
    expect(isLocalCloneUrl("git@github.com:acme/payments.git")).toBe(false);
    expect(isLocalCloneUrl("ext::sh -c id")).toBe(false);
  });

  test(
    "checks out HTTPS, SSH, relative and nested submodules through the github feed proxy without storing credentials",
    { timeout: 30_000 },
    async () => {
      const gitRoot = makeTempDir("sayso-git-root-");
      const repoToken = "ghs_repo_narrow_secret";
      const runToken = "run_secret_token_99";

      const nested = createBareRepo(gitRoot, "acme/nested-lib", {
        "nested.txt": "nested-v1\n",
      });
      const sharedSsh = createBareRepo(gitRoot, "acme/shared-ssh", {
        "ssh.txt": "ssh-v1\n",
      });
      const sharedRel = createBareRepo(gitRoot, "acme/shared-rel", {
        "rel.txt": "rel-v1\n",
      });

      const sharedHttps = createBareRepo(gitRoot, "acme/shared-go", {
        "money.go": "package shared\nconst Version = 1\n",
      });
      gitRun(sharedHttps.work, [
        "submodule",
        "add",
        "-q",
        nested.bare,
        "vendor/nested",
      ]);
      writeFileSync(
        join(sharedHttps.work, ".gitmodules"),
        `[submodule "vendor/nested"]\n\tpath = vendor/nested\n\turl = https://github.com/acme/nested-lib.git\n`,
      );
      gitRun(sharedHttps.work, ["add", ".gitmodules"]);
      gitRun(sharedHttps.work, ["commit", "-q", "-m", "add nested submodule"]);
      gitRun(sharedHttps.work, ["push", "-q", "origin", "main"]);
      const sharedV1 = gitRun(sharedHttps.work, ["rev-parse", "HEAD"]);

      writeFileSync(
        join(sharedHttps.work, "money.go"),
        "package shared\nconst Version = 2\n",
      );
      gitRun(sharedHttps.work, ["add", "money.go"]);
      gitRun(sharedHttps.work, ["commit", "-q", "-m", "v2"]);
      gitRun(sharedHttps.work, ["push", "-q", "origin", "main"]);
      const sharedV2 = gitRun(sharedHttps.work, ["rev-parse", "HEAD"]);

      const payments = createBareRepo(gitRoot, "acme/payments", {
        "main.go": "package main\n",
      });
      gitRun(payments.work, [
        "submodule",
        "add",
        "-q",
        sharedHttps.bare,
        "sub/https-mod",
      ]);
      execFileSync("git", ["checkout", "-q", sharedV1], {
        cwd: join(payments.work, "sub/https-mod"),
      });
      gitRun(payments.work, [
        "submodule",
        "add",
        "-q",
        sharedSsh.bare,
        "sub/ssh-mod",
      ]);
      gitRun(payments.work, [
        "submodule",
        "add",
        "-q",
        sharedRel.bare,
        "sub/rel-mod",
      ]);
      writeFileSync(
        join(payments.work, ".gitmodules"),
        [
          `[submodule "sub/https-mod"]`,
          `\tpath = sub/https-mod`,
          `\turl = https://github.com/acme/shared-go.git`,
          `[submodule "sub/ssh-mod"]`,
          `\tpath = sub/ssh-mod`,
          `\turl = git@github.com:acme/shared-ssh.git`,
          `[submodule "sub/rel-mod"]`,
          `\tpath = sub/rel-mod`,
          `\turl = ../shared-rel.git`,
          "",
        ].join("\n"),
      );
      gitRun(payments.work, ["add", "."]);
      gitRun(payments.work, ["commit", "-q", "-m", "base with submodules"]);
      gitRun(payments.work, ["push", "-q", "origin", "main"]);
      const baseSha = gitRun(payments.work, ["rev-parse", "HEAD"]);

      execFileSync("git", ["checkout", "-q", sharedV2], {
        cwd: join(payments.work, "sub/https-mod"),
      });
      writeFileSync(join(payments.work, "main.go"), "package main\n// v2\n");
      gitRun(payments.work, ["add", "."]);
      gitRun(payments.work, ["commit", "-q", "-m", "bump submodule to v2"]);
      gitRun(payments.work, ["push", "-q", "origin", "main"]);
      const headSha = gitRun(payments.work, ["rev-parse", "HEAD"]);

      // Origin accepts ONLY acme/payments.git with the narrowed installation token.
      const originSrv = await startGitHttpServer(gitRoot, (path, auth) => {
        return (
          path.startsWith("/acme/payments.git/") &&
          auth === basicHeader("x-access-token", repoToken)
        );
      });
      // Package proxy accepts ONLY the active run token under /pkg/acme-git/*.
      const proxySrv = await startGitHttpServer(
        gitRoot,
        (path, auth) =>
          path.startsWith("/pkg/acme-git/") &&
          auth === basicHeader("x-access-token", runToken),
        (path) => path.replace(/^\/pkg\/acme-git/, ""),
      );

      try {
        const events: NewEvent[] = [];
        const spec = makeSpec({
          repository: {
            full_name: "acme/payments",
            clone_url: `${originSrv.url}/acme/payments.git`,
            default_branch: "main",
            token: repoToken,
          },
          base_sha: baseSha,
          head_sha: headSha,
          execution: false,
          feeds: [
            {
              name: "acme-git",
              kind: "github",
              mode: "proxy",
              url: `${proxySrv.url}/pkg/acme-git`,
              match_urls: [],
              repos: [
                "acme/shared-go",
                "acme/shared-ssh",
                "acme/shared-rel",
                "acme/nested-lib",
              ],
            },
          ],
        });

        const workRoot = makeTempDir("sayso-ws-");
        const ws = await prepare(spec, workRoot, runToken, (e) =>
          events.push(e),
        );

        expect(ws.submoduleNote).toBeUndefined();
        expect(ws.submoduleSteps).toHaveLength(1);
        expect(ws.submoduleSteps[0]?.status).toBe("ok");
        expect(events.some((e) => e.type === "env" && e.status === "ok")).toBe(
          true,
        );

        // Base has v1 and head has v2, plus SSH, relative and nested submodules.
        expect(
          readFileSync(join(ws.base, "sub/https-mod/money.go"), "utf8"),
        ).toContain("Version = 1");
        expect(
          readFileSync(join(ws.head, "sub/https-mod/money.go"), "utf8"),
        ).toContain("Version = 2");
        expect(
          readFileSync(
            join(ws.head, "sub/https-mod/vendor/nested/nested.txt"),
            "utf8",
          ),
        ).toBe("nested-v1\n");
        expect(readFileSync(join(ws.head, "sub/ssh-mod/ssh.txt"), "utf8")).toBe(
          "ssh-v1\n",
        );
        expect(readFileSync(join(ws.head, "sub/rel-mod/rel.txt"), "utf8")).toBe(
          "rel-v1\n",
        );

        // Fix worktrees also receive initialized submodules and clean resets.
        const fixDir = await addTree(ws, "fix", headSha, spec, runToken);
        expect(
          readFileSync(join(fixDir, "sub/https-mod/money.go"), "utf8"),
        ).toContain("Version = 2");
        writeFileSync(join(fixDir, "sub/https-mod/dirty.txt"), "dirty");
        await resetTree(fixDir, headSha, spec, runToken);
        expect(existsSync(join(fixDir, "sub/https-mod/dirty.txt"))).toBe(false);

        // Zero credentials remain anywhere in ws.repo or submodule git configs.
        for (const file of walkFiles(ws.repo)) {
          const text = readFileSync(file, "utf8");
          expect(text).not.toContain(repoToken);
          expect(text).not.toContain(runToken);
        }
      } finally {
        await originSrv.close();
        await proxySrv.close();
      }
    },
  );

  test(
    "blocks file:// submodule URLs on remote repositories and degrades with a redacted note",
    { timeout: 30_000 },
    async () => {
      const gitRoot = makeTempDir("sayso-git-root-");
      const repoToken = "ghs_secret_install_token";
      const runToken = "run_secret_token_blocked";
      const localTarget = createBareRepo(gitRoot, "acme/local-secret", {
        "secret.txt": "do-not-read\n",
      });
      const payments = createBareRepo(gitRoot, "acme/payments", {
        "main.go": "package main\n",
      });
      const baseSha = payments.sha;

      gitRun(payments.work, [
        "submodule",
        "add",
        "-q",
        localTarget.bare,
        "sub/local",
      ]);
      writeFileSync(
        join(payments.work, ".gitmodules"),
        `[submodule "sub/local"]\n\tpath = sub/local\n\turl = file://${localTarget.bare}\n`,
      );
      gitRun(payments.work, ["add", "."]);
      gitRun(payments.work, ["commit", "-q", "-m", "untrusted file submodule"]);
      gitRun(payments.work, ["push", "-q", "origin", "main"]);
      const headSha = gitRun(payments.work, ["rev-parse", "HEAD"]);

      const originSrv = await startGitHttpServer(
        gitRoot,
        (path, auth) =>
          path.startsWith("/acme/payments.git/") &&
          auth === basicHeader("x-access-token", repoToken),
      );
      try {
        const events: NewEvent[] = [];
        const spec = makeSpec({
          repository: {
            full_name: "acme/payments",
            clone_url: `${originSrv.url}/acme/payments.git`,
            default_branch: "main",
            token: repoToken,
          },
          base_sha: baseSha,
          head_sha: headSha,
        });
        const cfg = submoduleGitConfig(spec, runToken);
        expect(cfg).not.toContainEqual(["protocol.file.allow", "always"]);

        const ws = await prepare(
          spec,
          makeTempDir("sayso-ws-"),
          runToken,
          (e) => events.push(e),
        );
        expect(existsSync(join(ws.head, "sub/local/secret.txt"))).toBe(false);
        expect(ws.submoduleSteps[0]?.status).toBe("failed");
        expect(ws.submoduleNote).toContain("Git submodules not available:");
        expect(ws.submoduleNote).not.toContain(repoToken);
        expect(ws.submoduleNote).not.toContain(runToken);
        expect(readFileSync(join(ws.head, "main.go"), "utf8")).toContain(
          "package main",
        );
        expect(
          events.some((e) => e.type === "note" && e.name === "submodules"),
        ).toBe(true);
      } finally {
        await originSrv.close();
      }
    },
  );
});
