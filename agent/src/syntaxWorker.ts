import { parentPort, workerData } from "node:worker_threads";
import { SyntaxIndex } from "./syntax.js";

/**
 * The worker builds the syntax index off the main thread and answers
 * queries on it. Messages: {id, method, args} in, {id, result | error} out.
 */
const { dir, ignore } = workerData as { dir: string; ignore: string[] };
const port = parentPort!;
const queries = new Set([
  "definition",
  "references",
  "callers",
  "implementations",
  "enclosing",
]);
const started = Date.now();
try {
  const idx = await SyntaxIndex.build(dir, ignore);
  port.postMessage({
    type: "ready",
    files: idx.files,
    ms: Date.now() - started,
  });
  port.on(
    "message",
    (m: { id: number; method: keyof SyntaxIndex; args: unknown[] }) => {
      try {
        if (!queries.has(m.method))
          throw new Error(`unknown query ${m.method}`);
        const fn = idx[m.method] as (...a: unknown[]) => unknown;
        port.postMessage({ id: m.id, result: fn.apply(idx, m.args) });
      } catch (e) {
        port.postMessage({
          id: m.id,
          error: e instanceof Error ? e.message : String(e),
        });
      }
    },
  );
} catch (e) {
  port.postMessage({
    type: "failed",
    error: e instanceof Error ? e.message : String(e),
    ms: Date.now() - started,
  });
}
