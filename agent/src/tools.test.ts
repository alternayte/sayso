import { describe, expect, test } from "vitest";
import { Collector, missingOutput } from "./tools.js";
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
