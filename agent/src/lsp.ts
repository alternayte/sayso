import { type ChildProcess, spawn } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { cp } from "node:fs/promises";
import { join, relative, sep } from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";
import rpc from "vscode-jsonrpc/node";
import type { NewEvent } from "./api.js";
import { type Loc, langOf, type Lang, sourceFiles } from "./syntax.js";
import { stacksOf, stopped } from "./toolchain.js";

/** Stack is a language server stack; restore detects the same stacks. */
export type Stack = "go" | "node" | "dotnet";

export function stackOf(lang: Lang): Stack {
  return lang === "go" ? "go" : lang === "csharp" ? "dotnet" : "node";
}

/** lspDir is where the agent image keeps the pinned language servers. */
export const lspDir = () => process.env.SAYSO_LSP_DIR || "/opt/sayso/lsp";

interface ServerDef {
  name: string;
  cmd: string;
  args: string[];
  env: NodeJS.ProcessEnv;
  init?: Record<string, unknown>;
  languageId: (l: Lang) => string;
  /** prepare runs before the server starts. */
  prepare?: () => Promise<void>;
}

/**
 * seedGoCache copies the warm caches of the image (the standard library for
 * gopls and the go build cache) into HOME, so gopls is ready sooner. A cache
 * that HOME already has stays.
 */
export async function seedGoCache(home: string | undefined): Promise<void> {
  const from = join(lspDir(), "cache");
  if (!home || !existsSync(from)) return;
  for (const name of ["gopls", "go-build"])
    if (existsSync(join(from, name)) && !existsSync(join(home, ".cache", name)))
      await cp(join(from, name), join(home, ".cache", name), {
        recursive: true,
      });
}

/**
 * serverEnv is the environment of a language server: the run environment
 * after restore without the Sayso variables, the run token and the package
 * feed settings. A server needs no credential.
 */
export function serverEnv(
  env: NodeJS.ProcessEnv,
  token: string,
  feedKeys: string[],
): NodeJS.ProcessEnv {
  const out: NodeJS.ProcessEnv = {};
  for (const [k, v] of Object.entries(env)) {
    if (v === undefined || feedKeys.includes(k)) continue;
    if (k.startsWith("SAYSO_") && !k.startsWith("SAYSO_LSP_")) continue;
    if (token && v.includes(token)) continue;
    out[k] = v;
  }
  return out;
}

/**
 * serverDef returns how to start the server of a stack (code intelligence
 * spec, SI-22). gopls downloads no toolchain and runs no C compiler. The
 * TypeScript server uses the TypeScript of the image, never the one in
 * node_modules, and loads plugins only from the image.
 */
export function serverDef(
  stack: Stack,
  env: NodeJS.ProcessEnv,
  root: string,
): ServerDef {
  const dir = lspDir();
  switch (stack) {
    case "go":
      return {
        name: "gopls",
        cmd: join(dir, "bin", "gopls"),
        args: ["serve"],
        env: {
          ...env,
          GOTOOLCHAIN: "local",
          CGO_ENABLED: "0",
          // The go command reads go.mod and go.sum and never writes them:
          // vendor mode when the checkout vendors its modules.
          GOFLAGS: existsSync(join(root, "vendor", "modules.txt"))
            ? "-mod=vendor"
            : "-mod=readonly",
          GOPROXY: "off",
        },
        languageId: () => "go",
        prepare: () => seedGoCache(env.HOME),
      };
    case "node":
      return {
        name: "typescript-language-server",
        cmd: process.execPath,
        args: [
          join(
            dir,
            "node_modules",
            "typescript-language-server",
            "lib",
            "cli.mjs",
          ),
          "--stdio",
        ],
        env,
        init: {
          tsserver: {
            path: join(dir, "node_modules", "typescript", "lib", "tsserver.js"),
          },
          disableAutomaticTypingAcquisition: true,
          plugins: [],
        },
        languageId: (l) =>
          l === "tsx"
            ? "typescriptreact"
            : l === "javascript"
              ? "javascript"
              : "typescript",
      };
    case "dotnet":
      return {
        name: "csharp-ls",
        cmd: join(dir, "bin", "csharp-ls"),
        args: [],
        // csharp-ls runs on the .NET of the image, also when the
        // repository selects another SDK.
        env: {
          ...env,
          DOTNET_ROOT: process.env.SAYSO_LSP_DOTNET_ROOT || env.DOTNET_ROOT,
          DOTNET_ROLL_FORWARD: "Major",
        },
        languageId: () => "csharp",
      };
  }
}

/** detectStacks lists the stacks of the root files that restore uses. */
export function detectStacks(dir: string): Stack[] {
  const s = stacksOf(dir);
  return (["go", "node", "dotnet"] as const).filter((k) => s[k]);
}

/** maxOpen caps the files that a server without a project file gets open. */
const maxOpen = 1000;

/**
 * LspServer is one language server over stdio. It is ready after it
 * answered a first request on a file of its stack; a crash stops it for the
 * rest of the run.
 */
export class LspServer {
  ready = false;
  dead = false;
  private proc?: ChildProcess;
  private conn?: rpc.MessageConnection;
  private opened = new Set<string>();
  private stopping = false;

  constructor(
    readonly stack: Stack,
    readonly def: ServerDef,
    readonly root: string,
    private ignore: string[],
    private emit: (e: NewEvent) => void,
  ) {}

  get name() {
    return this.def.name;
  }

  private event(
    status: "ok" | "failed" | "skipped",
    detail: string,
    ms: number,
  ) {
    const step = `language server: ${this.def.name}`;
    this.emit({
      type: "env",
      name: step,
      status,
      duration_ms: ms,
      preview: detail.slice(-500),
      payload: { step, status, detail },
    });
  }

  start(): void {
    void this.launch();
  }

  private async launch(): Promise<void> {
    const started = Date.now();
    let err = "";
    const fail = (why: string) => {
      if (this.dead || this.stopping) return;
      this.dead = true;
      this.ready = false;
      this.event(
        "failed",
        `${this.def.name} stopped: ${why}${err ? `\n${err.slice(-400)}` : ""}; the tools answer from the syntax index`,
        Date.now() - started,
      );
    };
    if (!existsSync(this.def.cmd)) {
      fail(`${this.def.cmd} is missing`);
      return;
    }
    // Without the warm cache, the server only starts slower.
    await this.def.prepare?.().catch(() => undefined);
    if (this.stopping) return;
    const p = spawn(this.def.cmd, this.def.args, {
      cwd: this.root,
      env: this.def.env,
      stdio: ["pipe", "pipe", "pipe"],
      detached: true,
    });
    this.proc = p;
    p.stderr!.on("data", (b: Buffer) => {
      err = (err + b.toString()).slice(-2000);
    });
    p.on("error", (e) => fail(e.message));
    p.on("exit", (code, signal) =>
      fail(`exit ${code ?? ""}${signal ? ` signal ${signal}` : ""}`.trim()),
    );
    p.stdin!.on("error", () => undefined);
    const conn = rpc.createMessageConnection(
      new rpc.StreamMessageReader(p.stdout!),
      new rpc.StreamMessageWriter(p.stdin!),
    );
    this.conn = conn;
    // Requests of the server get empty answers: no configuration, no
    // capability registration, no edits.
    conn.onRequest((method: string, params: unknown) =>
      method === "workspace/configuration"
        ? ((params as { items?: unknown[] }).items ?? []).map(() => null)
        : null,
    );
    conn.onNotification(() => undefined);
    conn.onError(() => undefined);
    conn.listen();
    void (async () => {
      const uri = pathToFileURL(this.root).href;
      await conn.sendRequest("initialize", {
        processId: process.pid,
        rootUri: uri,
        workspaceFolders: [{ uri, name: "head" }],
        initializationOptions: this.def.init,
        capabilities: {
          workspace: { workspaceFolders: true, configuration: true },
          textDocument: {
            synchronization: {},
            definition: { linkSupport: false },
            references: {},
            implementation: { linkSupport: false },
            callHierarchy: {},
          },
          window: { workDoneProgress: false },
        },
      });
      conn.sendNotification("initialized", {});
      const files = sourceFiles(this.root, this.ignore).filter(
        (f) => stackOf(langOf(f)!) === this.stack,
      );
      const first = files[0];
      if (!first) throw new Error("no source file of this stack");
      // Without a project file, the TypeScript server sees only open files.
      const project = ["tsconfig.json", "jsconfig.json"].some((f) =>
        existsSync(join(this.root, f)),
      );
      for (const f of this.stack === "node" && !project
        ? files.slice(0, maxOpen)
        : [first])
        this.open(f);
      // The first request makes the server load the workspace. An error
      // answer also shows that the server works.
      await conn
        .sendRequest("textDocument/definition", {
          textDocument: { uri: this.uri(first) },
          position: { line: 0, character: 0 },
        })
        .catch(() => undefined);
      if (this.dead || this.stopping) return;
      this.ready = true;
      this.event("ok", `${this.def.name} is ready`, Date.now() - started);
    })().catch((e: unknown) => {
      fail(e instanceof Error ? e.message : String(e));
      this.kill();
    });
  }

  private uri(path: string) {
    return pathToFileURL(join(this.root, path)).href;
  }

  private open(path: string) {
    if (this.opened.has(path)) return;
    this.opened.add(path);
    this.conn!.sendNotification("textDocument/didOpen", {
      textDocument: {
        uri: this.uri(path),
        languageId: this.def.languageId(langOf(path)!),
        version: 1,
        text: readFileSync(join(this.root, path), "utf8"),
      },
    });
  }

  private async request<T>(
    method: string,
    params: unknown,
    ms: number,
  ): Promise<T> {
    let timer: NodeJS.Timeout | undefined;
    try {
      return await Promise.race([
        this.conn!.sendRequest(method, params) as Promise<T>,
        new Promise<T>((_, reject) => {
          timer = setTimeout(
            () =>
              reject(
                new Error(`${this.def.name} did not answer in ${ms / 1000} s`),
              ),
            ms,
          );
        }),
      ]);
    } finally {
      clearTimeout(timer);
    }
  }

  /** query asks the server; path and line are of the head, character is 0-based. */
  async query(
    tool: "definition" | "references" | "callers" | "implementations",
    path: string,
    line: number,
    character: number,
    ms = 30000,
  ): Promise<Loc[]> {
    this.open(path);
    const at = {
      textDocument: { uri: this.uri(path) },
      position: { line: line - 1, character },
    };
    switch (tool) {
      case "definition":
        return this.locations(
          await this.request("textDocument/definition", at, ms),
        );
      case "implementations":
        return this.locations(
          await this.request("textDocument/implementation", at, ms),
        );
      case "references":
        return this.locations(
          await this.request(
            "textDocument/references",
            { ...at, context: { includeDeclaration: false } },
            ms,
          ),
        );
      case "callers": {
        const items =
          (await this.request<unknown[] | null>(
            "textDocument/prepareCallHierarchy",
            at,
            ms,
          )) ?? [];
        const out: Loc[] = [];
        for (const item of items) {
          const calls =
            (await this.request<
              | {
                  from: { name: string; uri: string };
                  fromRanges: { start: { line: number } }[];
                }[]
              | null
            >("callHierarchy/incomingCalls", { item }, ms)) ?? [];
          for (const c of calls) {
            const p = this.rel(c.from.uri);
            if (!p) continue;
            for (const r of c.fromRanges)
              out.push({ path: p, line: r.start.line + 1, fn: c.from.name });
          }
        }
        return out;
      }
    }
  }

  /** rel is a path of the head checkout, or undefined outside it. */
  private rel(uri: string): string | undefined {
    if (!uri.startsWith("file:")) return undefined;
    const r = relative(this.root, fileURLToPath(uri));
    if (r.startsWith("..") || r.split(sep).some((s) => s === "node_modules"))
      return undefined;
    return r.split(sep).join("/");
  }

  private locations(v: unknown): Loc[] {
    const list = (Array.isArray(v) ? v : v ? [v] : []) as {
      uri?: string;
      range?: { start: { line: number } };
      targetUri?: string;
      targetSelectionRange?: { start: { line: number } };
    }[];
    const out: Loc[] = [];
    for (const l of list) {
      const uri = l.uri ?? l.targetUri;
      const range = l.range ?? l.targetSelectionRange;
      const p = uri ? this.rel(uri) : undefined;
      if (p && range) out.push({ path: p, line: range.start.line + 1 });
    }
    return out;
  }

  private kill() {
    const p = this.proc;
    if (!p || p.exitCode !== null) return;
    try {
      process.kill(-p.pid!, "SIGKILL");
    } catch {
      p.kill("SIGKILL");
    }
  }

  /** stop ends the server; a server that was not ready yet is recorded as skipped. */
  stop(): void {
    if (this.stopping) return;
    const wasReady = this.ready;
    this.stopping = true;
    this.ready = false;
    if (!wasReady && !this.dead) this.event("skipped", stopped, 0);
    this.conn?.dispose();
    this.kill();
  }
}
