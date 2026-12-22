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
  dedupe,
  familyOf,
  type IndexTool,
  langOf,
  type Loc,
  type SyntaxIndex,
  type SyntaxQuery,
  syntaxQueries,
} from "./syntax.js";
import type { HeadFiles } from "./validate.js";

export type IntelTool = IndexTool;

export const intelTools: IntelTool[] = [
  "definition",
  "references",
  "callers",
  "implementations",
];

/** Index is the query side of the syntax index. */
export interface Index {
  query(method: SyntaxQuery, args: unknown[]): Promise<unknown>;
}

/** maxLocations caps the locations of one answer. */
export const maxLocations = 100;

/** indexWait is how long a tool call waits for the syntax index to build. */
export const indexWait = 30000;

/** queryWait is how long one query of a built index may take. */
export const queryWait = 10000;

/** serverWait is how long one tool call may wait for a ready server. */
export const serverWait = 5000;

/** serverRest is how long a server that did not answer in time is skipped. */
export const serverRest = 60000;

export const noIndex = "index not available; use grep";

/** localIndex answers from an index in this thread. */
export function localIndex(idx: SyntaxIndex): Index {
  return {
    async query(method, args) {
      const fn = idx[method] as (...a: unknown[]) => unknown;
      return fn.apply(idx, args);
    },
  };
}

/** within rejects when p does not settle in ms. */
function within<T>(p: Promise<T>, ms: number, what: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  return Promise.race([
    p,
    new Promise<T>((_, reject) => {
      timer = setTimeout(
        () => reject(new Error(`${what} did not answer in ${ms / 1000} s`)),
        ms,
      );
    }),
  ]).finally(() => clearTimeout(timer));
}

/**
 * startIndex builds the syntax index of dir in a worker thread and
 * reports the build as an env event. The promise rejects when the build
 * fails. A worker that stops later fails each query.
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
  let gone: string | undefined;
  let stopping = false;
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
    let built = false;
    const fail = (why: string, ms = 0) => {
      if (gone) return;
      gone = why;
      if (!stopping)
        event(
          "failed",
          built
            ? `the syntax index stopped: ${why}`
            : `the syntax index failed: ${why}`,
          ms,
        );
      for (const p of pending.values()) p.reject(new Error(why));
      pending.clear();
      reject(new Error(why));
    };
    worker.on("error", (e) => fail(e.message));
    worker.on("exit", (code) => fail(`the worker exited with code ${code}`));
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
          built = true;
          event("ok", `${m.files} files`, m.ms ?? 0);
          resolve({
            query(method, args) {
              if (gone) return Promise.reject(new Error(gone));
              if (!(syntaxQueries as readonly string[]).includes(method))
                return Promise.reject(new Error(`unknown query ${method}`));
              const id = next++;
              const answer = new Promise((res, rej) => {
                pending.set(id, { resolve: res, reject: rej });
                worker.postMessage({ id, method, args });
              });
              return within(answer, queryWait, "the syntax index").finally(() =>
                pending.delete(id),
              );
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
  return {
    ready,
    stop: () => {
      stopping = true;
      void worker.terminate();
    },
  };
}

/**
 * symbolColumn finds the 0-based column of the last name of symbol on a
 * line, outside strings and comments when it can. The runtime uses it when
 * the syntax index cannot answer.
 */
export function symbolColumn(
  text: string,
  symbol: string,
): { name: string; column: number } | undefined {
  const name = symbol.split(/[.:]/).filter(Boolean).pop()?.trim();
  if (!name) return undefined;
  const re = new RegExp(
    `(?<![\\w$])${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(?![\\w$])`,
    "g",
  );
  // code marks the characters outside strings and comments.
  const code: boolean[] = [];
  let quote: string | undefined;
  let comment = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i]!;
    if (comment) code.push(false);
    else if (quote) {
      code.push(false);
      if (ch === "\\") {
        code.push(false);
        i++;
      } else if (ch === quote) quote = undefined;
    } else if (ch === "/" && (text[i + 1] === "/" || text[i + 1] === "*")) {
      comment = true;
      code.push(false);
    } else if (ch === '"' || ch === "'" || ch === "`") {
      quote = ch;
      code.push(false);
    } else code.push(true);
  }
  let first: number | undefined;
  for (const m of text.matchAll(re)) {
    first ??= m.index;
    if (code[m.index]) return { name, column: m.index };
  }
  return first === undefined ? undefined : { name, column: first };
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
  /** resting maps a server that did not answer in time to the end of its rest. */
  private resting = new Map<Stack, number>();

  constructor(
    private head: HeadFiles,
    private emit: (e: NewEvent) => void,
    private wait = indexWait,
    private answerWait = serverWait,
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
        serverDef(stack, env, root),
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
    try {
      return await within(this.index, this.wait, "the syntax index");
    } catch {
      return undefined;
    }
  }

  /** server returns the ready server of a stack that is not resting. */
  private server(stack: Stack): LspServer | undefined {
    const s = this.servers.get(stack);
    if (!s?.ready || s.dead) return undefined;
    if ((this.resting.get(stack) ?? 0) > Date.now()) return undefined;
    return s;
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
    const stack = stackOf(lang);
    const server = this.server(stack);
    let note: string | undefined;
    if (server) {
      // The syntax tree gives the column of the identifier; the text
      // search is the fallback.
      const column =
        ((await this.built
          ?.query("column", [path, p.line, at.name])
          .catch(() => undefined)) as number | undefined) ?? at.column;
      try {
        const locs = await within(
          server.query(tool, path, p.line, column),
          this.answerWait,
          server.name,
        );
        if (locs.length)
          return this.formatServer(tool, at.name, server.name, locs);
        note = `${server.name} found no location`;
      } catch (e) {
        // A server that did not answer in time rests, so the next calls
        // do not wait for it again.
        this.resting.set(stack, Date.now() + serverRest);
        note = `${server.name} failed: ${e instanceof Error ? e.message : String(e)}`;
      }
    }
    const idx = await this.syntax();
    if (!idx) throw new Error(noIndex);
    let found: { total: number; locs: Loc[] };
    try {
      found = (await idx.query("lookup", [
        tool,
        at.name,
        familyOf(lang),
        maxLocations,
      ])) as { total: number; locs: Loc[] };
    } catch (e) {
      throw new Error(
        `${noIndex} (${e instanceof Error ? e.message : String(e)})`,
      );
    }
    return this.format(tool, at.name, "syntax", found.total, found.locs, note);
  }

  private async formatServer(
    tool: IntelTool,
    name: string,
    server: string,
    all: Loc[],
  ): Promise<string> {
    const locs = dedupe(all);
    const shown = locs.slice(0, maxLocations);
    const missing = shown.filter((l) => !l.fn);
    if (missing.length && this.built) {
      const fns = (await this.built
        .query("enclose", [missing])
        .catch(() => [])) as (string | undefined)[];
      missing.forEach((l, i) => (l.fn = fns[i]));
    }
    return this.format(tool, name, `lsp (${server})`, locs.length, shown);
  }

  private format(
    tool: IntelTool,
    name: string,
    engine: string,
    total: number,
    shown: Loc[],
    note?: string,
  ): string {
    const out = [`engine: ${engine}`];
    if (engine === "syntax") {
      if (note) out.push(note);
      out.push("name match: read each location before you cite it");
    }
    out.push(
      `${tool} of ${name}: ${total} location${total === 1 ? "" : "s"}${
        total > shown.length ? `, the first ${shown.length} shown` : ""
      }`,
    );
    const files = new Map<string, string[] | undefined>();
    for (const l of shown) {
      if (!files.has(l.path)) files.set(l.path, this.head.lines(l.path));
      const line = files.get(l.path)?.[l.line - 1]?.trim() ?? "";
      out.push(
        `${l.path}:${l.line}${l.fn ? ` in ${l.fn}` : ""}: ${line.slice(0, 200)}`,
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
