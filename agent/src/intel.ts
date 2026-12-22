import { Worker } from "node:worker_threads";
import type {
  ExtensionAPI,
  ExtensionFactory,
} from "@mariozechner/pi-coding-agent";
import { Type } from "typebox";
import type { NewEvent } from "./api.js";
import {
  detectStacks,
  LspServer,
  serverDef,
  type Stack,
  stackOf,
} from "./lsp.js";
import {
  type Family,
  familyOf,
  langOf,
  type Loc,
  type SyntaxIndex,
} from "./syntax.js";
import type { HeadFiles } from "./validate.js";

export type IntelTool =
  "definition" | "references" | "callers" | "implementations";

export const intelTools: IntelTool[] = [
  "definition",
  "references",
  "callers",
  "implementations",
];

/** Index is the query side of the syntax index. */
export interface Index {
  query(
    tool: IntelTool | "enclosing",
    args: [string, Family] | [string, number],
  ): Promise<unknown>;
}

/** maxLocations caps the locations of one answer. */
export const maxLocations = 100;

/** indexWait is how long a tool call waits for the syntax index. */
export const indexWait = 30000;

export const noIndex = "index not available; use grep";

const queries = new Set(["enclosing", ...intelTools]);

/** localIndex answers from an index in this thread. */
export function localIndex(idx: SyntaxIndex): Index {
  return {
    async query(tool, args) {
      const fn = idx[tool] as (...a: unknown[]) => unknown;
      return fn.apply(idx, args);
    },
  };
}

/**
 * startIndex builds the syntax index of dir in a worker thread and
 * reports the build as an env event. The promise rejects when the build
 * fails.
 */
export function startIndex(
  dir: string,
  ignore: string[],
  emit: (e: NewEvent) => void,
): { ready: Promise<Index>; stop: () => void } {
  const worker = new Worker(new URL("./syntaxWorker.js", import.meta.url), {
    workerData: { dir, ignore },
  });
  worker.unref();
  const pending = new Map<
    number,
    { resolve: (v: unknown) => void; reject: (e: Error) => void }
  >();
  let next = 0;
  const event = (status: "ok" | "failed", detail: string, ms: number) =>
    emit({
      type: "env",
      name: "index",
      status,
      duration_ms: ms,
      preview: detail,
      payload: { step: "index", status, detail },
    });
  const ready = new Promise<Index>((resolve, reject) => {
    const fail = (why: string, ms = 0) => {
      event("failed", `the syntax index failed: ${why}`, ms);
      reject(new Error(why));
    };
    worker.on("error", (e) => {
      fail(e.message);
      for (const p of pending.values()) p.reject(e);
    });
    worker.on(
      "message",
      (m: {
        type?: string;
        id?: number;
        result?: unknown;
        error?: string;
        files?: number;
        ms?: number;
      }) => {
        if (m.type === "ready") {
          event("ok", `${m.files} files`, m.ms ?? 0);
          resolve({
            query(tool, args) {
              if (!queries.has(tool))
                return Promise.reject(new Error(`unknown query ${tool}`));
              const id = next++;
              return new Promise((res, rej) => {
                pending.set(id, { resolve: res, reject: rej });
                worker.postMessage({ id, method: tool, args });
              });
            },
          });
        } else if (m.type === "failed") fail(m.error ?? "unknown", m.ms);
        else if (m.id !== undefined) {
          const p = pending.get(m.id);
          pending.delete(m.id);
          if (m.error) p?.reject(new Error(m.error));
          else p?.resolve(m.result);
        }
      },
    );
  });
  ready.catch(() => undefined);
  return { ready, stop: () => void worker.terminate() };
}

/** symbolColumn finds the 0-based column of the last name of symbol on a line. */
export function symbolColumn(
  text: string,
  symbol: string,
): { name: string; column: number } | undefined {
  const name = symbol.split(/[.:]/).filter(Boolean).pop()?.trim();
  if (!name) return undefined;
  const re = new RegExp(
    `(?<![\\w$])${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(?![\\w$])`,
  );
  const m = re.exec(text);
  return m ? { name, column: m.index } : undefined;
}

/**
 * CodeIntel answers the code intelligence tools of a round (code
 * intelligence spec). It answers from the language server of a stack when
 * that server is ready, and from the syntax index otherwise.
 */
export class CodeIntel {
  servers = new Map<Stack, LspServer>();
  private index?: Promise<Index>;
  /** built is the index once it is ready; answers of a server use it without a wait. */
  private built?: Index;
  private stopIndex?: () => void;

  constructor(
    private head: HeadFiles,
    private emit: (e: NewEvent) => void,
    private wait = indexWait,
  ) {}

  /** useIndex sets the syntax index. */
  useIndex(ready: Promise<Index>, stop?: () => void) {
    this.index = ready;
    this.stopIndex = stop;
    ready.then(
      (i) => (this.built = i),
      () => undefined,
    );
  }

  /** startServers starts one language server per detected stack. */
  startServers(root: string, ignore: string[], env: NodeJS.ProcessEnv) {
    for (const stack of detectStacks(root)) {
      const s = new LspServer(
        stack,
        serverDef(stack, env),
        root,
        ignore,
        this.emit,
      );
      this.servers.set(stack, s);
      s.start();
    }
  }

  stop() {
    for (const s of this.servers.values()) s.stop();
    this.stopIndex?.();
  }

  private async syntax(): Promise<Index | undefined> {
    if (!this.index) return undefined;
    let timer: NodeJS.Timeout | undefined;
    try {
      return await Promise.race([
        this.index,
        new Promise<undefined>((r) => {
          timer = setTimeout(() => r(undefined), this.wait);
        }),
      ]);
    } catch {
      return undefined;
    } finally {
      clearTimeout(timer);
    }
  }

  /** answer runs one tool call and returns its text; it throws on bad input. */
  async answer(
    tool: IntelTool,
    p: { path: string; line: number; symbol: string },
  ): Promise<string> {
    const path = p.path.replace(/^\/work\/head\//, "").replace(/^\.?\/+/, "");
    const lines = this.head.lines(path);
    if (!lines) throw new Error(`${path} is not a file of the head commit`);
    const text = lines[p.line - 1];
    if (text === undefined)
      throw new Error(
        `${path} has ${lines.length} lines; line ${p.line} does not exist`,
      );
    const lang = langOf(path);
    if (!lang)
      throw new Error(
        `${path} is not Go, TypeScript, JavaScript or C#; use grep`,
      );
    const at = symbolColumn(text, p.symbol);
    if (!at)
      throw new Error(
        `${p.symbol} is not on ${path}:${p.line}; give the name as it is on that line`,
      );
    const server = this.servers.get(stackOf(lang));
    if (server?.ready && !server.dead) {
      try {
        const locs = await server.query(tool, path, p.line, at.column);
        return this.format(tool, at.name, `lsp (${server.name})`, locs);
      } catch {
        // A failed request answers from the syntax index.
      }
    }
    const idx = await this.syntax();
    if (!idx) throw new Error(noIndex);
    const locs = (await idx.query(tool, [at.name, familyOf(lang)])) as Loc[];
    return this.format(tool, at.name, "syntax", locs, idx);
  }

  private async format(
    tool: IntelTool,
    name: string,
    engine: string,
    all: Loc[],
    idx?: Index,
  ): Promise<string> {
    const seen = new Set<string>();
    const locs = all.filter((l) => {
      const k = `${l.path}:${l.line}`;
      if (seen.has(k)) return false;
      seen.add(k);
      return true;
    });
    const index = idx ?? this.built;
    const shown = locs.slice(0, maxLocations);
    const out = [`engine: ${engine}`];
    if (engine === "syntax")
      out.push("name match: read each location before you cite it");
    out.push(
      `${tool} of ${name}: ${locs.length} location${locs.length === 1 ? "" : "s"}${
        locs.length > shown.length ? `, the first ${shown.length} shown` : ""
      }`,
    );
    for (const l of shown) {
      const fn =
        l.fn ??
        (index
          ? ((await index
              .query("enclosing", [l.path, l.line])
              .catch(() => undefined)) as string | undefined)
          : undefined);
      const line = this.head.lines(l.path)?.[l.line - 1]?.trim() ?? "";
      out.push(
        `${l.path}:${l.line}${fn ? ` in ${fn}` : ""}: ${line.slice(0, 200)}`,
      );
    }
    return out.join("\n");
  }
}

const descriptions: Record<IntelTool, string> = {
  definition: "Find where a symbol is declared.",
  references: "Find each use of a symbol in the head checkout.",
  callers:
    "Find the calls of a function or method and the function that makes each call.",
  implementations:
    "Find the types that implement an interface, or the methods that implement an interface method.",
};

/** intelExtension registers the four code intelligence tools. */
export function intelExtension(intel: CodeIntel): ExtensionFactory {
  return (pi: ExtensionAPI) => {
    for (const tool of intelTools)
      pi.registerTool({
        name: tool,
        label: tool[0]!.toUpperCase() + tool.slice(1),
        description: `${descriptions[tool]} Give the path, the line and the name as it is on that line. The answer names its engine: lsp answers by type, syntax answers by name.`,
        parameters: Type.Object({
          path: Type.String({
            description: "Path relative to the repository root",
          }),
          line: Type.Integer({ minimum: 1 }),
          symbol: Type.String({
            description: "The name as it is on that line, for example Post",
          }),
        }),
        async execute(_id, p) {
          return {
            content: [
              { type: "text" as const, text: await intel.answer(tool, p) },
            ],
            details: {},
          };
        },
      });
  };
}
