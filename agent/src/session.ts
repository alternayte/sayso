import { mkdirSync } from "node:fs";
import { join } from "node:path";
import {
  AuthStorage,
  createAgentSession,
  DefaultResourceLoader,
  ModelRegistry,
  SessionManager,
  SettingsManager,
  type AgentSessionEvent,
  type ExtensionFactory,
} from "@mariozechner/pi-coding-agent";
import type { NewEvent } from "./api.js";
import { inside, toolPaths } from "./paths.js";
import type { SpecModel } from "./protocol/index.js";

export interface StageSession {
  stage: string;
  /** stageId names the session in events and its session folder, for example probe-H2. */
  stageId: string;
  cwd: string;
  /** Root that file tools must stay inside (/work). */
  workRoot: string;
  /** writeRoot, when set, is the only folder where write and edit may change files. */
  writeRoot?: string;
  /**
   * environment resolves when toolchain, restore and setup are done. A bash
   * call waits for it, and the first bash result of the session carries
   * its note when a step failed.
   */
  environment?: Promise<string | undefined>;
  /** pool holds back the start of a model call while a provider rate-limits the run. */
  pool?: SessionPool;
  agentDir: string;
  sessionDir: string;
  systemPrompt: string;
  prompt: string;
  targets: SpecModel[];
  token: string;
  execution: boolean;
  extensions: ExtensionFactory[];
  extensionPaths: string[];
  contextFiles: { path: string; content: string }[];
  maxToolCalls: number;
  toolNames: string[];
  /** outputTools are the Sayso tools of the stage, the only tools a reminder may call. */
  outputTools: string[];
  /** missing names the required tool calls that the stage has not made. */
  missing: () => string | undefined;
  emit: (e: NewEvent) => void;
  signal: AbortSignal;
}

/** rateLimited reports a provider rate limit, which holds back new sessions. */
export function rateLimited(message: string | undefined): boolean {
  return !!message && /\b429\b|rate.?limit/i.test(message);
}

/**
 * SessionPool runs at most max stage sessions at the same time (fast review
 * spec). While a session waits out a rate limit, no new session starts.
 */
export class SessionPool {
  private active = 0;
  private limitedBy = new Set<string>();
  private waiting: (() => void)[] = [];

  constructor(private readonly max: number) {}

  get limited(): boolean {
    return this.limitedBy.size > 0;
  }

  /** run starts fn when a slot is free and no rate limit holds, in submit order. */
  async run<T>(fn: () => Promise<T>): Promise<T> {
    while (this.active >= Math.max(1, this.max) || this.limited)
      await new Promise<void>((r) => this.waiting.push(r));
    this.active++;
    try {
      return await fn();
    } finally {
      this.active--;
      this.wake();
    }
  }

  /** limit holds back new sessions until the session clears it. */
  limit(session: string): void {
    this.limitedBy.add(session);
  }

  clear(session: string): void {
    if (this.limitedBy.delete(session)) this.wake();
  }

  private wake(): void {
    const w = this.waiting;
    this.waiting = [];
    for (const r of w) r();
  }
}

/** rateLimitWaits are the waits in ms before each retry of a rate-limited model call on the last target. */
export const rateLimitWaits = [1000, 2000, 4000, 8000, 15000, 30000];

/** Errors that move the session to the next target (§12.2). */
export function retryable(message: string | undefined): boolean {
  if (!message) return false;
  return /\b(429|5\d\d)\b|rate.?limit|overloaded|ECONN|ENOTFOUND|ETIMEDOUT|fetch failed|socket|network|terminated/i.test(
    message,
  );
}

function piModel(t: SpecModel) {
  return {
    id: t.model,
    name: t.model,
    reasoning: !!t.reasoning && t.reasoning !== "off",
    input: ["text"] as ("text" | "image")[],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: t.context_window || 128000,
    maxTokens: t.max_tokens || 16384,
    compat: t.compat as never,
  };
}

/**
 * confine refuses a file tool call whose path, with symlinks resolved, is
 * outside the work root: the head checkout can hold a symlink to any file
 * of the runner (SI-05, SI-21). With a write root, write and edit must stay
 * inside it: parallel sessions read the same checkout (SI-23). Bash, when
 * execution is on, is not a file tool and is not confined here.
 */
export function confine(
  event: { toolName: string; input: unknown },
  cwd: string,
  workRoot: string,
  writeRoot?: string,
): { block: true; reason: string } | undefined {
  if (!["read", "write", "edit", "grep", "find", "ls"].includes(event.toolName))
    return undefined;
  const input = (event.input ?? {}) as { path?: unknown };
  const path =
    typeof input.path === "string" && input.path !== "" ? input.path : ".";
  const paths = toolPaths(path, cwd);
  if (!paths.every((p) => inside(p, workRoot)))
    return {
      block: true,
      reason: `${event.toolName}: paths outside /work are refused`,
    };
  if (
    writeRoot &&
    (event.toolName === "write" || event.toolName === "edit") &&
    !paths.every((p) => inside(p, writeRoot))
  )
    return {
      block: true,
      reason: `${event.toolName}: write only in your test folder ${writeRoot}`,
    };
  return undefined;
}

/**
 * resourceLoader loads only what the spec gives (§8.5, SI-06): the system
 * prompt, the context files from the base commit and the run extensions.
 * Nothing comes from the head worktree, also not .pi/SYSTEM.md or
 * .pi/APPEND_SYSTEM.md.
 */
export function resourceLoader(
  s: Pick<
    StageSession,
    | "cwd"
    | "agentDir"
    | "extensionPaths"
    | "extensions"
    | "contextFiles"
    | "systemPrompt"
  >,
  settings: SettingsManager,
  guard: ExtensionFactory,
): DefaultResourceLoader {
  return new DefaultResourceLoader({
    cwd: s.cwd,
    agentDir: s.agentDir,
    settingsManager: settings,
    noExtensions: true,
    noSkills: true,
    noPromptTemplates: true,
    noThemes: true,
    noContextFiles: true,
    additionalExtensionPaths: s.extensionPaths,
    extensionFactories: [guard, ...s.extensions],
    agentsFilesOverride: () => ({ agentsFiles: s.contextFiles }),
    systemPromptOverride: () => s.systemPrompt,
    appendSystemPrompt: [],
    appendSystemPromptOverride: () => [],
  });
}

/** StageEnd is how a stage session ended. */
export interface StageEnd {
  error?: string;
  sessionFile?: string;
  /** limitReached is true when the guard blocked a call at max_tool_calls_per_stage. */
  limitReached: boolean;
  /** reminded is the cause of the reminder prompt, when the stage got one. */
  reminded?: string;
}

/** reminderBudget is the number of Sayso tool calls a reminder may make. */
export function reminderBudget(missing: string): number {
  const items = missing.includes(" for ")
    ? missing.slice(missing.lastIndexOf(" for ") + 5).split(", ").length
    : 1;
  return 10 + 2 * items;
}

/**
 * reminderPrompt asks for the missing tool calls and names why the stage
 * ended without them (issue #25).
 */
export function reminderPrompt(
  missing: string,
  cause: { cut: boolean; limit?: number },
): { text: string; cause: string } {
  const parts = [`The stage is not complete: ${missing}.`];
  let why = "the model ended its turn without the call";
  if (cause.limit !== undefined) {
    why = `the stage reached the limit of ${cause.limit} tool calls`;
    parts.push(
      `The stage reached its limit of ${cause.limit} tool calls. Only the Sayso tools of this stage are available now.`,
    );
  }
  if (cause.cut) {
    why = "the output was cut off at the output token limit";
    parts.push(
      "Your last message was cut off at the output token limit. Keep the next message short.",
    );
  }
  parts.push("Make the missing calls now with what you know.");
  return { text: parts.join(" "), cause: why };
}

/**
 * runStage runs one pi session with explicit resources only (§8.5): no
 * project extensions, settings, skills or context files from the head
 * worktree. Models go through the model proxy with the run token.
 */
export async function runStage(s: StageSession): Promise<StageEnd> {
  const auth = AuthStorage.inMemory();
  const registry = ModelRegistry.inMemory(auth);
  const providers = new Map<string, SpecModel[]>();
  for (const t of s.targets)
    providers.set(t.provider, [...(providers.get(t.provider) ?? []), t]);
  for (const [name, ts] of providers) {
    registry.registerProvider(name, {
      baseUrl: ts[0]!.base_url,
      api: ts[0]!.api as never,
      apiKey: s.token,
      models: ts.map(piModel),
    });
    auth.setRuntimeApiKey(name, s.token);
  }
  const settings = SettingsManager.inMemory({
    compaction: { enabled: true },
    retry: { enabled: false },
    enableInstallTelemetry: false,
    enableSkillCommands: false,
  });
  let toolCalls = 0;
  let limitReached = false;
  // During a reminder only the Sayso tools of the stage run, within their
  // own budget.
  let reminder: { calls: number; budget: number } | undefined;
  const guard: ExtensionFactory = (pi) => {
    pi.on("tool_call", async (event) => {
      if (reminder) {
        if (!s.outputTools.includes(event.toolName))
          return {
            block: true,
            reason: `Only the Sayso tools of this stage are available now: ${s.outputTools.join(
              ", ",
            )}.`,
          };
        if (++reminder.calls > reminder.budget)
          return {
            block: true,
            reason: `limit_reached: ${reminder.budget} tool calls in the reminder`,
          };
        return undefined;
      }
      toolCalls++;
      if (toolCalls > s.maxToolCalls) {
        limitReached = true;
        return {
          block: true,
          reason: `limit_reached: ${s.maxToolCalls} tool calls in this stage`,
        };
      }
      if (event.toolName === "bash" && s.environment) await s.environment;
      return confine(event, s.cwd, s.workRoot, s.writeRoot);
    });
    // The first bash result tells the model when the build environment
    // is not available, so it uses trace or call_path evidence.
    let told = false;
    pi.on("tool_result", async (event) => {
      if (event.toolName !== "bash" || told || !s.environment) return undefined;
      const note = await s.environment;
      told = true;
      if (!note) return undefined;
      return {
        content: [
          {
            type: "text" as const,
            text: `${note}. Use trace or call_path evidence.\n\n`,
          },
          ...event.content,
        ],
      };
    });
  };
  const loader = resourceLoader(s, settings, guard);
  await loader.reload();
  for (const x of loader.getExtensions().errors)
    s.emit({
      type: "error",
      name: "extension",
      status: "failed",
      preview: `${x.path}: ${x.error}`.slice(0, 400),
    });
  mkdirSync(s.sessionDir, { recursive: true });
  const first = registry.find(s.targets[0]!.provider, s.targets[0]!.model);
  if (!first)
    return { error: "no model target for this stage", limitReached: false };
  const { session } = await createAgentSession({
    cwd: s.cwd,
    agentDir: s.agentDir,
    authStorage: auth,
    modelRegistry: registry,
    model: first,
    thinkingLevel: (s.targets[0]!.reasoning as never) || "off",
    tools: s.toolNames,
    resourceLoader: loader,
    sessionManager: SessionManager.create(s.cwd, s.sessionDir),
    settingsManager: settings,
  });
  const started = new Map<string, number>();
  const unsubscribe = session.subscribe((ev: AgentSessionEvent) => {
    if (
      ev.type === "message_end" &&
      ev.message.role === "assistant" &&
      (ev.message as { stopReason?: string }).stopReason !== "error"
    )
      s.pool?.clear(s.stageId);
    if (ev.type === "tool_execution_start")
      started.set(ev.toolCallId, Date.now());
    if (ev.type === "tool_execution_end") {
      const begin = started.get(ev.toolCallId) ?? Date.now();
      const out = JSON.stringify(ev.result ?? "");
      s.emit({
        stage: s.stageId,
        type: "tool_call",
        name: ev.toolName,
        status: ev.isError ? "error" : "ok",
        duration_ms: Date.now() - begin,
        preview: out.slice(0, 500),
        payload: { tool: ev.toolName, result: ev.result },
      });
    }
  });
  const onAbort = () => void session.abort();
  s.signal.addEventListener("abort", onAbort);
  let error: string | undefined;
  let reminded: string | undefined;
  let target = 0;
  // send prompts the session and moves it to the next target while the
  // model call fails with a retryable error. On the last target, a rate
  // limit holds back new sessions and the call waits and tries again.
  const send = async (first: string) => {
    let message = first;
    let waits = 0;
    for (;;) {
      await session.prompt(message);
      error = session.agent.state.errorMessage;
      if (s.signal.aborted) {
        error = "cancelled";
        s.pool?.clear(s.stageId);
        return;
      }
      if (
        error &&
        rateLimited(error) &&
        target + 1 >= s.targets.length &&
        s.pool &&
        waits < rateLimitWaits.length
      ) {
        s.pool.limit(s.stageId);
        const ms = rateLimitWaits[waits++]!;
        s.emit({
          stage: s.stageId,
          type: "note",
          name: "rate_limit",
          status: "waiting",
          preview:
            `The provider rate-limits the run; new sessions wait, and this one tries again in ${ms / 1000} s: ${error}`.slice(
              0,
              500,
            ),
        });
        await new Promise((r) => setTimeout(r, ms));
        message =
          "The model call failed with a rate limit. Continue the stage from where it stopped.";
        continue;
      }
      if (error) s.pool?.clear(s.stageId);
      if (!error || !retryable(error) || target + 1 >= s.targets.length) return;
      target++;
      const next = s.targets[target]!;
      const m = registry.find(next.provider, next.model);
      if (!m) return;
      s.emit({
        stage: s.stageId,
        type: "note",
        name: "fallback",
        status: "switched",
        preview: `Switched to ${next.provider}/${next.model}: ${error}`.slice(
          0,
          500,
        ),
      });
      await session.setModel(m);
      message =
        "The model call failed and the session moved to another model. Continue the stage from where it stopped.";
    }
  };
  s.emit({ stage: s.stageId, type: "note", name: "stage", status: "started" });
  try {
    await send(s.prompt);
    const missing = error ? undefined : s.missing();
    if (missing) {
      const last = [...session.messages]
        .reverse()
        .find((m) => m.role === "assistant") as
        { stopReason?: string } | undefined;
      const r = reminderPrompt(missing, {
        cut: last?.stopReason === "length",
        limit: limitReached ? s.maxToolCalls : undefined,
      });
      reminded = r.cause;
      s.emit({
        stage: s.stageId,
        type: "note",
        name: "reminder",
        status: "sent",
        preview: `${missing}: ${r.cause}`.slice(0, 500),
      });
      reminder = { calls: 0, budget: reminderBudget(missing) };
      await send(r.text);
    }
  } finally {
    s.signal.removeEventListener("abort", onAbort);
    unsubscribe();
  }
  s.pool?.clear(s.stageId);
  s.emit({
    stage: s.stageId,
    type: "note",
    name: "stage",
    status: error ? "failed" : "ended",
  });
  const sessionFile = session.sessionFile;
  session.dispose();
  return { error, sessionFile, limitReached, reminded };
}

export const sessionsDir = (root: string) => join(root, ".sayso", "sessions");
