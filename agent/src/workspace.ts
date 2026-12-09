import { execFile } from "node:child_process";
import { existsSync, lstatSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { promisify } from "node:util";
import type { NewEvent } from "./api.js";
import {
  credentialOf,
  feedBase,
  gitHubInsteadOfPrefixes,
  httpOrigin,
} from "./feeds.js";
import type { EnvironmentOk, Spec } from "./protocol/index.js";

const run = promisify(execFile);

export interface Workspace {
  root: string;
  repo: string;
  head: string;
  base: string;
  submoduleSteps: EnvironmentOk[];
  submoduleNote?: string;
}

function basicAuth(user: string, secret: string): string {
  return `Authorization: Basic ${Buffer.from(`${user}:${secret}`).toString("base64")}`;
}

export function isLocalCloneUrl(cloneUrl: string): boolean {
  if (cloneUrl.startsWith("file://")) return true;
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(cloneUrl)) return false;
  if (/^[^/\\]+@[^:/\\]+:/.test(cloneUrl)) return false;
  return true;
}

/**
 * submoduleGitConfig builds transient Git configuration entries for submodule
 * initialization and checkout. Credentials travel only in GIT_CONFIG_*
 * environment variables so no token is written to .git/config or .git/modules.
 */
export function submoduleGitConfig(
  spec: Spec,
  runToken: string,
): [string, string][] {
  const entries: [string, string][] = [
    ["core.hooksPath", "/dev/null"],
    ["protocol.allow", "never"],
    ["protocol.https.allow", "always"],
    ["protocol.http.allow", "always"],
  ];
  if (isLocalCloneUrl(spec.repository.clone_url)) {
    entries.push(["protocol.file.allow", "always"]);
  }
  const clone = httpOrigin(spec.repository.clone_url);
  if (clone) {
    entries.push(
      [`url.${clone.origin}/.insteadOf`, `git@${clone.hostname}:`],
      [`url.${clone.origin}/.insteadOf`, `ssh://git@${clone.hostname}/`],
      [`url.${clone.origin}/.insteadOf`, `ssh://${clone.hostname}/`],
    );
    if (spec.repository.token && spec.repository.full_name) {
      const auth = basicAuth("x-access-token", spec.repository.token);
      const repoUrl = `${clone.origin}/${spec.repository.full_name}`;
      entries.push(
        [`http.${repoUrl}.extraHeader`, auth],
        [`http.${repoUrl}.git.extraHeader`, auth],
      );
    }
  }
  for (const f of spec.feeds) {
    if (f.kind !== "github") continue;
    const base = feedBase(f);
    const { user, secret } = credentialOf(f, runToken);
    if (secret) {
      entries.push([`http.${base}/.extraHeader`, basicAuth(user, secret)]);
    }
    for (const r of f.repos) {
      for (const prefix of gitHubInsteadOfPrefixes(r, clone?.origin)) {
        entries.push([`url.${base}/${r}.insteadOf`, prefix]);
      }
    }
  }
  return entries;
}

export function buildGitConfigEnv(
  entries: [string, string][],
  baseEnv: NodeJS.ProcessEnv = process.env,
): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...baseEnv };
  const start = Number.parseInt(env.GIT_CONFIG_COUNT ?? "0", 10) || 0;
  entries.forEach(([key, value], index) => {
    env[`GIT_CONFIG_KEY_${start + index}`] = key;
    env[`GIT_CONFIG_VALUE_${start + index}`] = value;
  });
  env.GIT_CONFIG_COUNT = String(start + entries.length);
  return env;
}

function redactSecrets(text: string, spec: Spec, runToken: string): string {
  const secrets = [
    runToken,
    spec.repository.token ?? "",
    ...spec.feeds.map((f) => f.credential ?? ""),
  ].filter((s) => s.length >= 4);
  let clean = text;
  for (const secret of secrets) {
    clean = clean.split(secret).join("[redacted]");
    const encoded = encodeURIComponent(secret);
    if (encoded !== secret) clean = clean.split(encoded).join("[redacted]");
    const b64 = Buffer.from(`x-access-token:${secret}`).toString("base64");
    clean = clean.split(b64).join("[redacted]");
  }
  return clean;
}

function hasTrackedGitmodules(dir: string): boolean {
  const gitmodules = join(dir, ".gitmodules");
  if (!existsSync(gitmodules)) return false;
  try {
    return lstatSync(gitmodules).isFile();
  } catch {
    return false;
  }
}

async function git(
  cwd: string,
  args: string[],
  env?: NodeJS.ProcessEnv,
): Promise<string> {
  const { stdout } = await run("git", args, {
    cwd,
    env: { ...process.env, GIT_TERMINAL_PROMPT: "0", ...env },
    maxBuffer: 64 << 20,
  });
  return stdout.trim();
}

/**
 * syncSubmodules initializes and checks out submodules recursively when
 * .gitmodules is a regular file in dir. Errors are returned instead of thrown
 * so a review round still proceeds when a private submodule has no feed
 * configured yet (REQ-RUN-013).
 */
export async function syncSubmodules(
  dir: string,
  spec: Spec,
  runToken = "",
): Promise<
  { status: "ok" | "failed"; detail: string; durationMs: number } | undefined
> {
  if (!hasTrackedGitmodules(dir)) return undefined;
  const start = Date.now();
  const env = buildGitConfigEnv(submoduleGitConfig(spec, runToken));
  try {
    await git(dir, ["submodule", "sync", "--recursive"], env);
    const out = await git(
      dir,
      ["submodule", "update", "--init", "--force", "--checkout", "--recursive"],
      env,
    );
    const detail =
      redactSecrets(out, spec, runToken)
        .split("\n")
        .filter(Boolean)
        .slice(-3)
        .join("\n") || "submodules checked out";
    return { status: "ok", detail, durationMs: Date.now() - start };
  } catch (e) {
    const raw =
      (e as { stderr?: string | Buffer }).stderr?.toString().trim() ||
      (e instanceof Error ? e.message : String(e));
    const detail = redactSecrets(raw, spec, runToken).slice(-1000);
    return { status: "failed", detail, durationMs: Date.now() - start };
  }
}

/**
 * prepare clones the repository with the narrowed token (blobless), fetches
 * the base and head commits, creates the head and base worktrees, removes the
 * token from the git configuration (§8.3) and checks out git submodules when
 * .gitmodules is present.
 */
export async function prepare(
  spec: Spec,
  root: string,
  runToken = "",
  emit?: (e: NewEvent) => void,
): Promise<Workspace> {
  const ws: Workspace = {
    root,
    repo: join(root, "repo"),
    head: join(root, "head"),
    base: join(root, "base"),
    submoduleSteps: [],
  };
  mkdirSync(ws.repo, { recursive: true });
  const auth = basicAuth("x-access-token", spec.repository.token ?? "");
  await git(ws.repo, ["init", "--quiet"]);
  await git(ws.repo, ["remote", "add", "origin", spec.repository.clone_url]);
  await git(ws.repo, ["config", "clone.defaultRemoteName", "origin"]);
  await git(ws.repo, ["config", "http.extraHeader", auth]);
  await git(ws.repo, ["config", "remote.origin.promisor", "true"]);
  await git(ws.repo, [
    "config",
    "remote.origin.partialclonefilter",
    "blob:none",
  ]);
  try {
    await git(ws.repo, [
      "fetch",
      "--quiet",
      "--filter=blob:none",
      "origin",
      spec.base_sha,
      spec.head_sha,
    ]);
    await git(ws.repo, [
      "worktree",
      "add",
      "--quiet",
      "--detach",
      ws.head,
      spec.head_sha,
    ]);
    await git(ws.repo, [
      "worktree",
      "add",
      "--quiet",
      "--detach",
      ws.base,
      spec.base_sha,
    ]);
  } finally {
    await git(ws.repo, ["config", "--unset-all", "http.extraHeader"]).catch(
      () => undefined,
    );
  }
  // Lazy blob fetches after this point would need the token again; fetch
  // nothing more and keep the worktrees complete.
  await git(ws.repo, [
    "config",
    "remote.origin.url",
    spec.repository.clone_url,
  ]);
  // Sync base first so ws.repo's shared config ends aligned with head.
  await syncSubmodules(ws.base, spec, runToken);
  const headSub = await syncSubmodules(ws.head, spec, runToken);
  if (headSub) {
    const step = "git submodules";
    ws.submoduleSteps.push({
      step,
      status: headSub.status,
      detail: headSub.detail,
    });
    emit?.({
      type: "env",
      name: step,
      status: headSub.status,
      duration_ms: headSub.durationMs,
      preview: headSub.detail.slice(-500),
      payload: { step, status: headSub.status, detail: headSub.detail },
    });
    if (headSub.status === "failed") {
      const lastLine =
        headSub.detail.split("\n").filter(Boolean).slice(-1)[0] ?? "failed";
      ws.submoduleNote = `Git submodules not available: ${lastLine}`;
      emit?.({
        type: "note",
        name: "submodules",
        status: "failed",
        preview: ws.submoduleNote,
      });
    }
  }
  return ws;
}

/** diffStat returns git diff --stat between base and head. */
export async function diffStat(
  ws: Workspace,
  base: string,
  head: string,
): Promise<{ stat: string; files: string[] }> {
  const stat = await git(ws.repo, ["diff", "--stat", base, head]);
  const files = (await git(ws.repo, ["diff", "--name-only", base, head]))
    .split("\n")
    .filter(Boolean);
  return { stat, files };
}

/** diffOf returns the diff of one file between base and head. */
export async function diffOf(
  ws: Workspace,
  base: string,
  head: string,
  path: string,
): Promise<string> {
  return git(ws.repo, ["diff", base, head, "--", path]);
}

/** addTree adds a detached worktree of a commit under the work root. */
export async function addTree(
  ws: Workspace,
  name: string,
  sha: string,
  spec?: Spec,
  runToken = "",
): Promise<string> {
  const dir = join(ws.root, name);
  await git(ws.repo, ["worktree", "add", "--quiet", "--detach", dir, sha]);
  if (spec) await syncSubmodules(dir, spec, runToken);
  return dir;
}

/** resetTree sets a worktree back to a commit and removes untracked files. */
export async function resetTree(
  dir: string,
  sha: string,
  spec?: Spec,
  runToken = "",
): Promise<void> {
  await git(dir, ["reset", "--quiet", "--hard", sha]);
  await git(dir, ["clean", "--quiet", "-fd"]);
  if (hasTrackedGitmodules(dir)) {
    await git(dir, [
      "submodule",
      "foreach",
      "--recursive",
      "git",
      "reset",
      "--quiet",
      "--hard",
    ]).catch(() => undefined);
    await git(dir, [
      "submodule",
      "foreach",
      "--recursive",
      "git",
      "clean",
      "--quiet",
      "-fd",
    ]).catch(() => undefined);
    if (spec) await syncSubmodules(dir, spec, runToken);
  }
}
