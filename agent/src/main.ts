import { createHash } from "node:crypto";
import {
  accessSync,
  constants,
  existsSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  statSync,
} from "node:fs";
import { homedir } from "node:os";
import { join, relative } from "node:path";
import { gzipSync } from "node:zlib";
import { VERSION } from "@mariozechner/pi-coding-agent";
import { EventStream, RunnerClient } from "./api.js";
import { testFiles } from "./paths.js";
import { loadExtensions } from "./extensions.js";
import { configureFeeds } from "./feeds.js";
import { CodeIntel, intelExtension, intelTools, startIndex } from "./intel.js";
import { serverEnv } from "./lsp.js";
import { connectMcp, mcpToolName, mcpTools } from "./mcp.js";
import {
  assemble,
  contractVersion,
  intelStage,
  type Stage,
} from "./prompts.js";
import type {
  Complete,
  EnvironmentOk,
  Finding,
  FixResult,
  Hypothesis,
  PromptRef,
  Result,
  SkaelManifest,
  SkillLoaded,
  SkillRef,
  Spec,
  SpecModel,
} from "./protocol/index.js";
import { type Pulled, pullSkael, skaelActivation } from "./skael.js";
import { runStage, sessionsDir, SessionPool } from "./session.js";
import {
  applyChallenge,
  challengeCandidates,
  challengeInput,
  fixCheckInput,
  fixInput,
  ledgerInput,
  planInput,
  probeInput,
  replyInput,
  type RoundInput,
  sweepInput,
  testFolder,
} from "./stages.js";
import { prepareEnvironment } from "./toolchain.js";
import {
  applyPatch,
  Collector,
  headFiles,
  missingOutput,
  saysoTools,
} from "./tools.js";
import {
  addTree,
  commitList,
  diffOf,
  diffStat,
  fullDiff,
  prepare,
  resetTree,
  type Workspace,
} from "./workspace.js";

export const harness = { name: "pi", version: VERSION };

const saysoToolNames: Record<Stage, string[]> = {
  plan: ["record_hypothesis"],
  probe: ["record_finding", "dismiss_hypothesis"],
  sweep: ["record_finding", "set_assessment"],
  ledger: ["update_finding"],
  challenge: ["challenge_result"],
  reply: ["reply"],
  fix: ["propose_patch", "skip_finding"],
  fix_check: ["fix_check_result"],
};

/** readOnly are the pi tools that run no command and write no file. */
const readOnly = ["read", "grep", "find", "ls"];

/**
 * builtinTools are the pi tools of a stage. Execution off gives the
 * read-only tools only (SI-21). The plan and ledger stages read only.
 */
export function builtinTools(execution: boolean, stage?: Stage): string[] {
  if (stage === "plan" || stage === "ledger") return readOnly;
  return execution
    ? ["read", "bash", "edit", "write", "grep", "find", "ls"]
    : readOnly;
}

/** profileOf is the profile key of a stage: the stages of a round review use the review profile. */
export function profileOf(stage: Stage): string {
  return stage === "plan" ||
    stage === "probe" ||
    stage === "sweep" ||
    stage === "ledger"
    ? "review"
    : stage;
}

/** workDir is /work when the runner mounts it (Kubernetes), else work/ in the run directory (process runner). */
function workDir(): string {
  try {
    accessSync("/work", constants.W_OK);
    return "/work";
  } catch {
    return join(process.cwd(), "work");
  }
}

function env(name: string): string {
  const v = process.env[name];
  if (!v) throw new Error(`${name} is not set`);
  return v;
}

/** skillFolder returns the text of SKILL.md and the SHA-256 of its folder. */
function skillFolder(file: string): { text: string; sha256: string } {
  const h = createHash("sha256");
  const folder = join(file, "..");
  const files: string[] = [];
  const walk = (d: string) => {
    for (const n of readdirSync(d).sort()) {
      const p = join(d, n);
      if (statSync(p).isDirectory()) walk(p);
      else files.push(p);
    }
  };
  if (existsSync(folder)) walk(folder);
  for (const f of files)
    h.update(relative(folder, f) + "\0" + readFileSync(f, "utf8") + "\0");
  return {
    text: existsSync(file) ? readFileSync(file, "utf8") : "",
    sha256: h.digest("hex"),
  };
}

/** builtinText returns the text and the SHA-256 of the skill files in the spec. */
function builtinText(files: Record<string, string>): {
  text: string;
  sha256: string;
} {
  const h = createHash("sha256");
  let text = "";
  for (const [p, content] of Object.entries(files).sort(([a], [b]) =>
    a.localeCompare(b),
  )) {
    h.update(p + "\0" + content + "\0");
    if (p.endsWith("SKILL.md")) text = content;
  }
  return { text, sha256: h.digest("hex") };
}

/** StageStop is how a run ends when a stage did not finish. */
type StageStop = Required<Pick<Complete, "exit_status" | "error">>;

interface ResolvedSkill {
  skill: { text: string; sha256: string };
  ref: SkillRef;
  manifest?: SkaelManifest;
  loaded?: SkillLoaded[];
  pulled?: Pulled;
}

/**
 * resolveSkill loads the skill of the spec (§8.4). A Skael skill comes from
 * `skael pull`; when the pull fails, the run uses the built-in skill that the
 * spec carries and records an error event (REQ-SKL-003).
 */
async function resolveSkill(
  spec: Spec,
  ws: Workspace,
  events: EventStream,
): Promise<ResolvedSkill> {
  if (spec.skill.source === "repository" && spec.skill.path) {
    const sk = skillFolder(join(ws.base, spec.skill.path));
    return {
      skill: sk,
      ref: {
        source: "repository",
        name: spec.skill.name,
        version: spec.skill.commit,
        sha256: sk.sha256,
      },
    };
  }
  if (spec.skill.source === "skael" && spec.skael) {
    const pulled = await pullSkael(spec.skael, join(ws.root, "skills"), (e) =>
      events.emit(e),
    );
    const entry = pulled?.manifest.skills.find(
      (s) => s.name === spec.skael!.skill_name,
    );
    if (pulled && entry) {
      const file = join(pulled.skillsDir, entry.name, "SKILL.md");
      const sk = skillFolder(file);
      // The agent reads the skill file, so the activation extension reports it.
      sk.text = `The review skill is in ${file}. Read it with the read tool before you start.\n\n${sk.text}`;
      return {
        skill: sk,
        ref: {
          source: "skael",
          name: entry.name,
          version: String(entry.version),
          sha256: sk.sha256,
        },
        manifest: pulled.manifest,
        loaded: pulled.manifest.skills.map((s) => ({
          name: s.name,
          version: s.version,
          stage: "sweep",
        })),
        pulled,
      };
    }
    if (pulled && !entry)
      events.emit({
        type: "error",
        name: "skael skill",
        status: "failed",
        preview: `The set ${spec.skael.set} has no skill ${spec.skael.skill_name}; the run uses the built-in skill.`,
      });
  }
  const sk = builtinText(spec.skill.files ?? {});
  return {
    skill: sk,
    ref: { source: "builtin", name: "pr-review", sha256: sk.sha256 },
  };
}

function targetsOf(spec: Spec, stage: Stage): SpecModel[] {
  const key = profileOf(stage);
  const profile = spec.profiles[key] ?? key;
  return spec.models.filter((m) => m.profile === profile);
}

/** run executes one agent run end to end and reports through the runner API. */
export async function run(): Promise<number> {
  process.env.PI_OFFLINE = "1";
  process.env.PI_SKIP_VERSION_CHECK = "1";
  process.env.PI_TELEMETRY = "0";
  const api = new RunnerClient(
    env("SAYSO_API_URL").replace(/\/$/, ""),
    env("SAYSO_RUN_TOKEN"),
  );
  const token = env("SAYSO_RUN_TOKEN");
  const events = new EventStream((b) => api.events(b));
  const abort = new AbortController();
  let cancelled = false;
  const beat = setInterval(() => {
    api
      .heartbeat()
      .then((h) => {
        if (h.cancel && !cancelled) {
          cancelled = true;
          abort.abort();
        }
      })
      .catch(() => undefined);
  }, 15000);
  const finish = async (c: Complete) => {
    clearInterval(beat);
    await events.flush().catch(() => undefined);
    await api.complete(c);
  };
  try {
    const spec = await api.spec();
    if (spec.kind === "noop") {
      events.emit({
        type: "note",
        name: "noop",
        status: "ok",
        preview: `harness ${harness.name} ${harness.version}`,
      });
      // With Skael, the no-op run is the Skael test: a dry-run pull of the set (§16.3).
      const pulled = spec.skael
        ? await pullSkael(spec.skael, join(workDir(), "skills"), (e) =>
            events.emit(e),
          )
        : undefined;
      await finish({
        exit_status: "completed",
        result: {
          run_id: spec.run_id,
          kind: "noop",
          harness,
          skael_manifest: pulled?.manifest,
          usage: { tokens_in: 0, tokens_out: 0 },
        },
      });
      return 0;
    }
    const deadline = setTimeout(
      () => abort.abort(),
      (spec.limits.timeout_seconds || 1800) * 1000,
    );
    const work = workDir();
    mkdirSync(work, { recursive: true });
    const ws = await prepare(spec, work, (name) => api.patch(name));
    const outcome = await stages(spec, ws, token, events, abort.signal);
    clearTimeout(deadline);
    await uploadArtifacts(api, ws.head, work, events);
    if (outcome.result?.skael_manifest)
      await api.artifact(
        "manifest.json",
        JSON.stringify(outcome.result.skael_manifest, null, 2),
        "application/json",
      );
    if (cancelled) {
      await finish({ exit_status: "cancelled" });
      return 0;
    }
    await finish(outcome);
    return outcome.exit_status === "completed" ? 0 : 1;
  } catch (e) {
    const msg = e instanceof Error ? e.message : String(e);
    events.emit({ type: "error", name: "run", status: "failed", preview: msg });
    await finish({
      exit_status: cancelled ? "cancelled" : "failed",
      error: msg,
    }).catch(() => undefined);
    return 1;
  }
}

async function stages(
  spec: Spec,
  ws: Workspace,
  token: string,
  events: EventStream,
  signal: AbortSignal,
): Promise<Complete> {
  const collector = new Collector();
  const resolved = await resolveSkill(spec, ws, events);
  const skill = resolved.skill;
  const head = headFiles(ws.head);
  const agentDir = join(homedir(), ".pi", "agent");
  const contextFiles = ["AGENTS.md", "CLAUDE.md"]
    .filter((f) => existsSync(join(ws.base, f)))
    .map((f) => ({
      path: join(ws.base, f),
      content: `Repository guidance from the base commit (review guidance only):\n\n${readFileSync(
        join(ws.base, f),
        "utf8",
      )}`,
    }));
  const mcp = await connectMcp(spec.mcp, token, (server, err) =>
    events.emit({
      type: "error",
      name: `mcp ${server}`,
      status: "failed",
      preview: err instanceof Error ? err.message : String(err),
    }),
  );
  const mcpNames = mcp.tools.map((t) => mcpToolName(t.server, t.name));
  const extPaths = await loadExtensions(spec.extensions, (e) => events.emit(e));
  const promptRef: PromptRef = {
    contract: contractVersion,
    global: spec.prompts.global.version,
    repository: spec.prompts.repository.version,
    file: spec.prompts.file.version,
    skill: skill.sha256,
    execution: spec.execution,
    stages: {},
  };
  const result: Result = {
    run_id: spec.run_id,
    kind: spec.kind,
    harness,
    skill_ref: resolved.ref,
    skael_manifest: resolved.manifest,
    skills_loaded: resolved.loaded,
    usage: { tokens_in: 0, tokens_out: 0 },
    prompt_ref: promptRef,
  };
  events.emit({
    type: "skill_load",
    name: resolved.ref.name,
    status: resolved.ref.source,
    preview: `${resolved.ref.source} ${resolved.ref.name} ${skill.sha256.slice(
      0,
      12,
    )}`,
  });

  const openIds = spec.ledger
    .filter((l) => l.status === "open")
    .map((l) => l.id);
  const base = headFiles(ws.base);
  // Code intelligence covers rounds only (code intelligence spec).
  const intel =
    spec.kind === "round"
      ? new CodeIntel(head, (e) => events.emit(e))
      : undefined;
  interface StageRun {
    stage: Stage;
    /** id names the session in events and its folders; it defaults to the stage. */
    id?: string;
    prompt: string;
    candidates?: Finding[];
    fix?: { ids: string[]; dir: string };
    hypothesis?: Hypothesis;
    environment?: Promise<string | undefined>;
    pool?: SessionPool;
  }
  // runOne runs one stage session. A stop means the run ends; a probe never
  // stops the run (fast review spec).
  const runOne = async (r: StageRun): Promise<StageStop | undefined> => {
    const { stage, prompt, hypothesis } = r;
    const id = r.id ?? stage;
    // A session that waited in the pool does not start after a cancel.
    if (signal.aborted) return { exit_status: "cancelled", error: "cancelled" };
    const candidates = r.candidates ?? [];
    const fix = r.fix;
    const targets = targetsOf(spec, stage);
    if (targets.length === 0)
      return {
        exit_status: "failed",
        error: `no model target for stage ${stage}`,
      };
    const assembled = assemble(spec, stage, skill.text);
    promptRef.stages[stage] = assembled.sha256;
    const writes =
      spec.execution && (stage === "probe" || stage === "sweep")
        ? join(ws.head, testFolder(id))
        : undefined;
    if (writes) mkdirSync(writes, { recursive: true });
    const withMcp = stage !== "plan";
    const withIntel = intel !== undefined && intelStage(stage);
    const res = await runStage({
      stage,
      stageId: id,
      cwd: stage === "fix_check" && fix ? fix.dir : ws.head,
      workRoot: ws.root,
      writeRoot: writes,
      environment: r.environment,
      pool: r.pool,
      agentDir,
      sessionDir: join(sessionsDir(ws.root), id),
      systemPrompt: assembled.text,
      prompt,
      targets,
      token,
      execution: spec.execution,
      extensions: [
        saysoTools({
          stage,
          stageId: id,
          collector,
          head,
          base,
          hypothesis,
          headDir: ws.head,
          ledger: spec.ledger,
          execution: spec.execution,
          maxFindings: spec.limits.max_findings || 25,
          candidates,
          findingId: spec.reply?.finding.id,
          fixIds: fix?.ids,
          fixDir: fix?.dir,
          emit: (e) => events.emit(e),
        }),
        ...(withMcp ? [mcpTools(mcp.tools)] : []),
        ...(withIntel ? [intelExtension(intel)] : []),
        ...(spec.skael?.hook && resolved.pulled
          ? [
              skaelActivation({
                skael: spec.skael,
                pulled: resolved.pulled,
                stage,
                cwd: ws.head,
                loaded: (result.skills_loaded ??= []),
                emit: (e) => events.emit(e),
              }),
            ]
          : []),
      ],
      extensionPaths: extPaths,
      contextFiles,
      maxToolCalls: spec.limits.max_tool_calls_per_stage || 200,
      outputTools: saysoToolNames[stage],
      missing: () =>
        missingOutput(
          stage,
          collector,
          candidates,
          fix?.ids,
          openIds,
          hypothesis,
        ),
      toolNames: [
        ...builtinTools(spec.execution, stage),
        ...saysoToolNames[stage],
        ...(withIntel ? intelTools : []),
        ...(withMcp ? mcpNames : []),
      ],
      emit: (e) => events.emit(e),
      signal,
    });
    if (signal.aborted) return { exit_status: "cancelled", error: "cancelled" };
    const missing = missingOutput(
      stage,
      collector,
      candidates,
      fix?.ids,
      [],
      hypothesis,
    );
    if (res.error)
      events.emit({
        stage: id,
        type: "error",
        name: "stage",
        status: "failed",
        preview: res.error,
      });
    if (res.limitReached) (result.tool_limit_stages ??= []).push(id);
    if (stage === "probe" || stage === "plan") {
      // A lost hypothesis does not lose the round, and a failed plan leaves
      // the sweep to review the change.
      if (hypothesis && missing)
        hypothesis.detail = res.error
          ? `the probe failed: ${res.error}`
          : `${missing} after a reminder${res.reminded ? ` (${res.reminded})` : ""}`;
      return undefined;
    }
    // A model error is the cause; the missing output only follows from it.
    if (missing && res.error)
      return { exit_status: "failed", error: `${id}: ${res.error}` };
    if (missing)
      return {
        exit_status: res.limitReached ? "limit_reached" : "incomplete_output",
        error: `${id}: ${missing} after a reminder${
          res.reminded ? ` (${res.reminded})` : ""
        }`,
      };
    if (res.error && stage === "ledger")
      return { exit_status: "failed", error: `${id}: ${res.error}` };
    return undefined;
  };

  try {
    if (spec.kind === "round" && intel) {
      // The review starts at once. Toolchain, restore and setup run at the
      // same time, and a bash call waits for them (fast review spec).
      let environment: Promise<string | undefined> | undefined;
      const envStop = new AbortController();
      const envSteps: EnvironmentOk[] = [];
      try {
        // The syntax index builds from the checkout before toolchain and
        // restore; it runs no process (SI-22).
        const ignore = spec.overlay.ignore ?? [];
        const idx = startIndex(ws.head, ignore, (e) => events.emit(e));
        intel.useIndex(idx.ready, idx.stop);
        if (spec.execution) {
          const feedEnv = await configureFeeds(
            spec.feeds,
            token,
            ws.head,
            (e) => events.emit(e),
          );
          Object.assign(process.env, feedEnv);
          environment = prepareEnvironment(
            ws.head,
            spec.overlay,
            spec.limits.setup_timeout_seconds || 600,
            (e) => events.emit(e),
            envSteps,
            envStop.signal,
          ).then(
            (prepared) => {
              Object.assign(process.env, prepared.env);
              return prepared.note;
            },
            (e: unknown) =>
              `Build environment not available: ${e instanceof Error ? e.message : String(e)}`,
          );
          // The language servers start after restore, with the run
          // environment and no Sayso credentials.
          void environment.then(() => {
            if (!envStop.signal.aborted)
              intel.startServers(
                ws.head,
                ignore,
                serverEnv(process.env, token, Object.keys(feedEnv)),
              );
          });
        }
        const stat = await diffStat(ws, spec.base_sha, spec.head_sha);
        const input: RoundInput = {
          stat: stat.stat,
          files: stat.files,
          diff: await fullDiff(ws, spec.base_sha, spec.head_sha),
          commits: await commitList(ws, spec.base_sha, spec.head_sha),
          sinceDiff: ws.sinceDiff,
        };
        const pool = new SessionPool(spec.limits.max_parallel_sessions || 4);
        // Submit order is start order: the plan first, then the sweep and the
        // ledger stage, then the probes when the plan ends.
        const plan = pool.run(() =>
          runOne({
            stage: "plan",
            prompt: planInput(spec, input),
            environment,
            pool,
          }),
        );
        const sweep = pool.run(() =>
          runOne({
            stage: "sweep",
            prompt: sweepInput(spec, input, "sweep"),
            environment,
            pool,
          }),
        );
        const ledger = openIds.length
          ? pool.run(() =>
              runOne({
                stage: "ledger",
                prompt: ledgerInput(spec, input),
                environment,
                pool,
              }),
            )
          : Promise.resolve(undefined);
        const probes = plan.then(async (stop) => {
          if (stop) return [stop];
          return Promise.all(
            collector.hypotheses.map((h) =>
              pool.run(() =>
                runOne({
                  stage: "probe",
                  id: `probe-${h.id}`,
                  prompt: probeInput(spec, input, h, `probe-${h.id}`),
                  hypothesis: h,
                  environment,
                  pool,
                }),
              ),
            ),
          );
        });
        const stops = [await sweep, await ledger, ...(await probes)];
        result.hypotheses = collector.hypotheses;
        const stop = stops.find((x) => x !== undefined);
        if (stop) return { ...stop, result };
        const candidates = challengeCandidates(
          collector.findings,
          spec.limits.challenge_min_severity || "minor",
        );
        if (candidates.length > 0) {
          const missingC = await runOne({
            stage: "challenge",
            prompt: challengeInput(candidates, { stat: input.stat }),
            candidates,
            environment,
          });
          if (missingC) {
            // The review stages finished: their findings go back
            // unchallenged, for the round preview only.
            result.findings = collector.findings;
            result.assessment = collector.assessment;
            return { ...missingC, result };
          }
        }
        result.assessment = collector.assessment;
        result.findings = applyChallenge(
          collector.findings,
          collector.challenge,
        );
        result.ledger_updates = collector.updates;
      } finally {
        // Steps that did not finish are stopped, so no process of the
        // repository outlives the run.
        envStop.abort();
        await environment;
        intel.stop();
        result.environment = envSteps;
      }
    } else if (spec.kind === "reply") {
      if (spec.reply && !spec.reply.diff)
        spec.reply.diff = await diffOf(
          ws,
          spec.base_sha,
          spec.head_sha,
          spec.reply.finding.path,
        );
      const missing = await runOne({
        stage: "reply",
        prompt: replyInput(spec),
      });
      if (missing) return missing;
      result.reply = collector.reply;
    } else if (spec.kind === "fix") {
      const ids = spec.fix!.findings.map((t) => t.finding.id);
      const dir = await addTree(ws, "fix", spec.head_sha);
      const missing = await runOne({
        stage: "fix",
        prompt: fixInput(spec, dir),
        fix: { ids, dir },
      });
      if (missing) return missing;
      const results = new Map<string, FixResult>();
      for (const [id, reason] of collector.skipped)
        results.set(id, { finding_id: id, status: "skipped", reason });
      let kept = collector.patches;
      if (kept.length) {
        const checked = kept.map((p) => p.finding_id);
        const missingC = await runOne({
          stage: "fix_check",
          prompt: fixCheckInput(spec, kept, dir),
          fix: { ids: checked, dir },
        });
        if (missingC) return missingC;
        kept = kept.filter((p) => {
          const r = collector.fixChecks.get(p.finding_id)!;
          const reason =
            r.outcome !== "resolved"
              ? r.reason
              : r.new_blocker
                ? `the patch adds a blocker: ${r.new_blocker}`
                : undefined;
          if (reason)
            results.set(p.finding_id, {
              finding_id: p.finding_id,
              status: "dropped",
              reason,
            });
          return !reason;
        });
        // Apply the kept patches again on a clean tree: a patch that needs
        // a dropped one no longer applies.
        await resetTree(dir, spec.head_sha);
        kept = kept.filter((p) => {
          const err = applyPatch(dir, p.diff, false);
          if (err)
            results.set(p.finding_id, {
              finding_id: p.finding_id,
              status: "dropped",
              reason: `the patch does not apply without the dropped fixes: ${err}`,
            });
          return !err;
        });
        for (const p of kept)
          results.set(p.finding_id, {
            finding_id: p.finding_id,
            status: "fixed",
          });
      }
      result.patches = kept;
      result.fix_results = ids.map(
        (id) =>
          results.get(id) ?? {
            finding_id: id,
            status: "skipped",
            reason: "the fix run gave no result for it",
          },
      );
    }
  } finally {
    await mcp.close();
  }
  if (collector.limitReached)
    events.emit({
      stage: "sweep",
      type: "note",
      name: "limit_reached",
      status: "limit_reached",
      preview: `The run reported the most findings it may (${spec.limits.max_findings}).`,
    });
  return { exit_status: "completed", result };
}

/** uploadArtifacts stores the pi session files and the proof tests (§8.7, §15.1). */
async function uploadArtifacts(
  api: RunnerClient,
  headDir: string,
  root: string,
  events: EventStream,
): Promise<void> {
  const dir = sessionsDir(root);
  if (existsSync(dir)) {
    const lines: string[] = [];
    const walk = (d: string) => {
      for (const n of readdirSync(d).sort()) {
        const p = join(d, n);
        if (statSync(p).isDirectory()) walk(p);
        else if (n.endsWith(".jsonl")) lines.push(readFileSync(p, "utf8"));
      }
    };
    walk(dir);
    await api.artifact(
      "session.jsonl.gz",
      gzipSync(lines.join("")),
      "application/gzip",
    );
  }
  const tests = join(headDir, ".sayso-tests");
  for (const rel of testFiles(headDir, 1 << 20))
    try {
      await api.artifact(
        `tests/${rel}`,
        readFileSync(join(tests, rel)),
        "text/plain",
      );
    } catch (e) {
      // A finished review is worth more than a copy of one proof test.
      events.emit({
        type: "note",
        name: "test_not_stored",
        status: "failed",
        preview: `${rel}: ${e instanceof Error ? e.message : String(e)}`,
      });
    }
}

if (
  process.argv[1] &&
  import.meta.url === new URL(`file://${process.argv[1]}`).href
) {
  run().then(
    (code) => process.exit(code),
    () => process.exit(1),
  );
}
