import { execFile } from "node:child_process";
import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { promisify } from "node:util";
import type { Spec } from "./protocol/index.js";

const run = promisify(execFile);

export interface Workspace {
  root: string;
  repo: string;
  head: string;
  base: string;
  /**
   * sinceDiff is the diff from the previous head of the review to the head,
   * when the previous head is an ancestor of the head (fast review spec).
   */
  sinceDiff?: string;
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
 * prepare clones the repository with the narrowed token (blobless), fetches
 * the base and head commits, creates the head and base worktrees and removes
 * the token from the git configuration (§8.3).
 */
export async function prepare(spec: Spec, root: string): Promise<Workspace> {
  const ws: Workspace = {
    root,
    repo: join(root, "repo"),
    head: join(root, "head"),
    base: join(root, "base"),
  };
  mkdirSync(ws.repo, { recursive: true });
  const auth = `Authorization: Basic ${Buffer.from(`x-access-token:${spec.repository.token ?? ""}`).toString("base64")}`;
  await git(ws.repo, ["init", "--quiet"]);
  await git(ws.repo, ["remote", "add", "origin", spec.repository.clone_url]);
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
    // A force-push can remove the previous head; the round is then a full
    // review. The diff needs the blobs of the previous head, so it runs
    // while the token is still set.
    const prev = spec.previous_head_sha;
    if (prev && prev !== spec.head_sha) {
      const reachable = await git(ws.repo, [
        "fetch",
        "--quiet",
        "--filter=blob:none",
        "origin",
        prev,
      ])
        .then(() =>
          git(ws.repo, ["merge-base", "--is-ancestor", prev, spec.head_sha]),
        )
        .then(
          () => true,
          () => false,
        );
      if (reachable)
        ws.sinceDiff = await git(ws.repo, ["diff", prev, spec.head_sha]);
    }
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
): Promise<string> {
  const dir = join(ws.root, name);
  await git(ws.repo, ["worktree", "add", "--quiet", "--detach", dir, sha]);
  return dir;
}

/** resetTree sets a worktree back to a commit and removes untracked files. */
export async function resetTree(dir: string, sha: string): Promise<void> {
  await git(dir, ["reset", "--quiet", "--hard", sha]);
  await git(dir, ["clean", "--quiet", "-fd"]);
}

/** commitList returns the commits of base..head, oldest first, as "<sha7> <subject>". */
export async function commitList(
  ws: Workspace,
  base: string,
  head: string,
): Promise<string[]> {
  const out = await git(ws.repo, [
    "log",
    "--reverse",
    "--format=%h %s",
    `${base}..${head}`,
  ]);
  return out.split("\n").filter(Boolean);
}

/** FullDiff is the diff of base..head within the prompt cap. */
export interface FullDiff {
  text: string;
  /** byFile is the diff of each changed file. */
  byFile: Map<string, string>;
  /** omitted are the changed files whose diff did not fit in the cap. */
  omitted: string[];
}

/** diffCap is the most diff bytes that a stage input holds (fast review spec). */
export const diffCap = 200 * 1024;

/**
 * fullDiff returns the diff of base..head. Over the cap, it keeps the diffs
 * of the largest changed files that fit and lists the rest.
 */
export async function fullDiff(
  ws: Workspace,
  base: string,
  head: string,
  cap = diffCap,
): Promise<FullDiff> {
  const all = await git(ws.repo, ["diff", base, head]);
  const byFile = splitDiff(all);
  if (Buffer.byteLength(all) <= cap) return { text: all, byFile, omitted: [] };
  const files = [...byFile.entries()].sort(
    (a, b) => Buffer.byteLength(b[1]) - Buffer.byteLength(a[1]),
  );
  const keep = new Set<string>();
  let used = 0;
  for (const [path, d] of files) {
    const n = Buffer.byteLength(d) + 1;
    if (used + n > cap) continue;
    keep.add(path);
    used += n;
  }
  const kept = [...byFile.entries()].filter(([p]) => keep.has(p));
  return {
    text: kept.map(([, d]) => d).join("\n"),
    byFile,
    omitted: [...byFile.keys()].filter((p) => !keep.has(p)),
  };
}

/** splitDiff splits a git diff into the diff of each file, by the path at the head. */
export function splitDiff(diff: string): Map<string, string> {
  const out = new Map<string, string>();
  if (!diff.trim()) return out;
  const parts = diff.split(/^(?=diff --git )/m).filter((p) => p.trim());
  for (const p of parts) {
    const plus = /^\+\+\+ b\/(.+)$/m.exec(p)?.[1];
    const minus = /^--- a\/(.+)$/m.exec(p)?.[1];
    const header = /^diff --git a\/(.+?) b\/(.+)$/m.exec(p);
    const path = plus ?? minus ?? header?.[2] ?? header?.[1] ?? "";
    out.set(path, p.replace(/\n$/, ""));
  }
  return out;
}
