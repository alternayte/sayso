import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, test } from "vitest";
import { applyPatch, Collector, headFiles, missingOutput } from "./tools.js";
import { validateFinding } from "./validate.js";
import type { LedgerUpdate } from "./protocol/index.js";

// SCN-RUN-026: the review reminder names the open findings without an
// update_finding call (issue #28).
describe("SCN-RUN-026", () => {
  const update = (id: string) =>
    ({ finding_id: id, status: "fixed", reason: "r" }) as LedgerUpdate;

  test("names the unchecked findings and the assessment", () => {
    const c = new Collector();
    c.updates.push(update("S-2"));
    expect(missingOutput("review", c, [], [], ["S-1", "S-2", "S-3"])).toBe(
      "set_assessment was not called; update_finding is missing for S-1, S-3",
    );
  });

  test("is complete when each open finding has an update", () => {
    const c = new Collector();
    c.assessment = {} as Collector["assessment"];
    c.updates.push(update("S-1"));
    expect(missingOutput("review", c, [], [], ["S-1"])).toBeUndefined();
  });
});

describe("git submodule boundaries for findings and patches", () => {
  test("refuses findings and patches inside a checked-out submodule while allowing superproject files", () => {
    const root = mkdtempSync(join(tmpdir(), "sayso-head-sub-"));
    try {
      mkdirSync(join(root, "pkg"), { recursive: true });
      mkdirSync(join(root, "vendor/shared-go"), { recursive: true });
      writeFileSync(
        join(root, ".gitmodules"),
        '[submodule "vendor/shared-go"]\n',
      );
      writeFileSync(
        join(root, "pkg/caller.go"),
        "package pkg\nfunc Run() {}\n",
      );
      writeFileSync(
        join(root, "vendor/shared-go/.git"),
        "gitdir: ../../.git/modules/vendor/shared-go\n",
      );
      writeFileSync(
        join(root, "vendor/shared-go/money.go"),
        "package shared\nfunc Charge() {}\n",
      );

      const head = headFiles(root);
      expect(head.lines("pkg/caller.go")).toEqual([
        "package pkg",
        "func Run() {}",
      ]);
      expect(head.lines(".gitmodules")).toEqual([
        '[submodule "vendor/shared-go"]',
      ]);
      expect(head.inSubmodule?.("vendor/shared-go/money.go")).toBe(true);
      expect(head.lines("vendor/shared-go/money.go")).toBeUndefined();

      const ctx = {
        head,
        ledgerIds: new Set<string>(),
        execution: false,
        accepted: 0,
        maxFindings: 25,
      };
      const reason = validateFinding(
        {
          severity: "major",
          category: "correctness",
          title: "Mismatch with shared Charge signature",
          body: "Caller passes cents instead of minor units.",
          path: "vendor/shared-go/money.go",
          start_line: 1,
          end_line: 2,
          evidence: { kind: "call_path", detail: "pkg/caller.go -> Charge()" },
        },
        ctx,
      );
      expect(reason).toMatch(/inside a git submodule/);

      const patchErr = applyPatch(
        root,
        [
          "--- a/vendor/shared-go/money.go",
          "+++ b/vendor/shared-go/money.go",
          "@@ -1,2 +1,2 @@",
          " package shared",
          "-func Charge() {}",
          "+func Charge() error { return nil }",
          "",
        ].join("\n"),
        true,
      );
      expect(patchErr).toMatch(/inside a git submodule/);
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
});
