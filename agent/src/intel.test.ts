import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import type { NewEvent } from "./api.js";
import {
  CodeIntel,
  localIndex,
  maxLocations,
  noIndex,
  symbolColumn,
} from "./intel.js";
import { LspServer } from "./lsp.js";
import { SyntaxIndex } from "./syntax.js";
import { headFiles } from "./tools.js";

function checkout(files: Record<string, string>): string {
  const dir = mkdtempSync(join(tmpdir(), "intel-"));
  for (const [p, c] of Object.entries(files)) {
    mkdirSync(join(dir, p, ".."), { recursive: true });
    writeFileSync(join(dir, p), c);
  }
  return dir;
}

const goFiles = {
  "go.mod": "module acme/payments\n\ngo 1.26\n",
  "ledger/ledger.go": `package ledger

type Ledger struct{ balance int64 }

func (l *Ledger) Post(amount int64) error {
	l.balance += amount
	return nil
}
`,
  "billing/billing.go": `package billing

type Poster interface {
	Post(amount int64) error
}

func Bill(p Poster, cents int64) error {
	return p.Post(cents)
}
`,
  "api/handler.go": `package api

func Charge(l *ledger.Ledger, cents int64) error {
	if err := l.Post(cents); err != nil {
		return err
	}
	return nil
}
`,
  "vendor/x/x.go": "package x\n\nfunc f() { Post(1) }\n",
  "gen/api.gen.go": "package gen\n\nfunc g() { p.Post(1) }\n",
  "web/store.ts": `export interface Store { save(n: number): void }
export class Disk implements Store { save(n: number) {} }
export class Memory { save(n: number) {} }
export const keep = (s: Store) => s.save(1);
`,
};

describe("syntax index", () => {
  it("matches definitions, callers and implementations by name and syntax", async () => {
    const dir = checkout(goFiles);
    const idx = await SyntaxIndex.build(dir, ["**/*.gen.go"]);
    expect(idx.definition("Post", "go")).toEqual([
      { path: "billing/billing.go", line: 4, fn: undefined },
      { path: "ledger/ledger.go", line: 5, fn: undefined },
    ]);
    // vendor and the ignore paths of the overlay are not indexed.
    expect(idx.callers("Post", "go")).toEqual([
      { path: "api/handler.go", line: 4, fn: "Charge" },
      { path: "billing/billing.go", line: 8, fn: "Bill" },
    ]);
    expect(idx.implementations("Poster", "go")).toEqual([
      { path: "ledger/ledger.go", line: 3 },
    ]);
    expect(idx.implementations("Post", "go")).toEqual([
      { path: "ledger/ledger.go", line: 5 },
    ]);
    // An implements clause and a matching method set both count.
    expect(idx.implementations("Store", "js").map((l) => l.line)).toEqual([
      2, 3,
    ]);
    expect(idx.enclosing("api/handler.go", 5)).toBe("Charge");
  });
});

// SCN-RUN-020
describe("engine choice", () => {
  const events: NewEvent[] = [];
  const emit = (e: NewEvent) => void events.push(e);

  it("answers from the syntax index when the server is not ready or crashed", async () => {
    const dir = checkout(goFiles);
    const intel = new CodeIntel(headFiles(dir), emit);
    intel.useIndex(SyntaxIndex.build(dir, ["gen/**"]).then(localIndex));
    const crashed = new LspServer(
      "go",
      {
        name: "gopls",
        cmd: "/bin/sh",
        args: ["-c", "exit 3"],
        env: process.env,
        languageId: () => "go",
      },
      dir,
      [],
      emit,
    );
    intel.servers.set("go", crashed);
    crashed.start();
    await expect
      .poll(() => events.find((e) => e.status === "failed"))
      .toBeTruthy();
    expect(crashed.dead).toBe(true);
    expect(events.at(-1)?.name).toBe("language server: gopls");
    const out = await intel.answer("callers", {
      path: "ledger/ledger.go",
      line: 5,
      symbol: "Post",
    });
    expect(out.split("\n").slice(0, 4)).toEqual([
      "engine: syntax",
      "name match: read each location before you cite it",
      "callers of Post: 2 locations",
      "api/handler.go:4 in Charge: if err := l.Post(cents); err != nil {",
    ]);

    const slow = new LspServer(
      "go",
      {
        name: "gopls",
        cmd: "/bin/sh",
        args: ["-c", "sleep 30"],
        env: process.env,
        languageId: () => "go",
      },
      dir,
      [],
      emit,
    );
    intel.servers.set("go", slow);
    slow.start();
    const started = Date.now();
    const answer = await intel.answer("definition", {
      path: "api/handler.go",
      line: 4,
      symbol: "l.Post",
    });
    expect(Date.now() - started).toBeLessThan(5000);
    expect(answer.startsWith("engine: syntax\n")).toBe(true);
    slow.stop();
    expect(events.at(-1)?.status).toBe("skipped");
  });

  it("fails with a grep hint when the index failed and no server is ready", async () => {
    const dir = checkout(goFiles);
    const intel = new CodeIntel(headFiles(dir), emit);
    intel.useIndex(Promise.reject(new Error("broken grammar")));
    await expect(
      intel.answer("references", {
        path: "ledger/ledger.go",
        line: 5,
        symbol: "Post",
      }),
    ).rejects.toThrow(noIndex);
  });

  it("caps the locations and gives the total", async () => {
    const calls = Array.from({ length: 150 }, () => "\tPost(1)").join("\n");
    const dir = checkout({
      "a.go": `package a\n\nfunc Post(n int) {}\n\nfunc f() {\n${calls}\n}\n`,
    });
    const intel = new CodeIntel(headFiles(dir), emit);
    intel.useIndex(SyntaxIndex.build(dir).then(localIndex));
    const out = (
      await intel.answer("callers", { path: "a.go", line: 3, symbol: "Post" })
    ).split("\n");
    expect(out[2]).toBe("callers of Post: 150 locations, the first 100 shown");
    expect(out.length).toBe(3 + maxLocations);
    await expect(
      intel.answer("callers", { path: "a.go", line: 3, symbol: "Charge" }),
    ).rejects.toThrow("Charge is not on a.go:3");
  });

  it("falls back to syntax when a ready server finds nothing or is slow, and rests a slow server", async () => {
    const dir = checkout(goFiles);
    const intel = new CodeIntel(headFiles(dir), emit, 30000, 200);
    intel.useIndex(SyntaxIndex.build(dir, ["gen/**"]).then(localIndex));
    let calls = 0;
    let answer: () => Promise<unknown> = async () => [];
    const server = {
      ready: true,
      dead: false,
      name: "gopls",
      query: () => {
        calls++;
        return answer();
      },
    } as unknown as LspServer;
    intel.servers.set("go", server);
    const p = { path: "ledger/ledger.go", line: 5, symbol: "Post" };
    let out = (await intel.answer("callers", p)).split("\n");
    expect(out.slice(0, 2)).toEqual([
      "engine: syntax",
      "gopls found no location",
    ]);
    answer = () => new Promise(() => undefined);
    out = (await intel.answer("callers", p)).split("\n");
    expect(out[1]).toBe("gopls failed: gopls did not answer in 0.2 s");
    const started = Date.now();
    out = (await intel.answer("callers", p)).split("\n");
    expect(Date.now() - started).toBeLessThan(150);
    expect(out[0]).toBe("engine: syntax");
    expect(calls).toBe(2);
  });
});

describe("symbol column", () => {
  it("skips a name in a string or a comment", () => {
    expect(symbolColumn('log("Post") // Post', "Post")?.column).toBe(5);
    expect(
      symbolColumn('log("Post"); l.Post(1) // Post', "l.Post")?.column,
    ).toBe(15);
  });

  it("takes the identifier from the syntax tree", async () => {
    const dir = checkout({
      "a.ts": 'const s = "Post é"; post(Post); // Post\nfunction Post() {}\n',
    });
    const idx = await SyntaxIndex.build(dir);
    expect(await idx.column("a.ts", 1, "Post")).toBe(25);
    expect(await idx.column("a.ts", 2, "Post")).toBe(9);
    expect(await idx.column("a.ts", 1, "Charge")).toBeUndefined();
  });
});
