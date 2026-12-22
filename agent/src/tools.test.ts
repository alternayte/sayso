import { describe, expect, test } from "vitest";
import { Collector, missingOutput } from "./tools.js";
import type { Hypothesis, LedgerUpdate } from "./protocol/index.js";

// SCN-RUN-026: the ledger reminder names the open findings without an
// update_finding call (issue #28).
describe("SCN-RUN-026", () => {
  const update = (id: string) =>
    ({ finding_id: id, status: "fixed", reason: "r" }) as LedgerUpdate;

  test("names the unchecked findings", () => {
    const c = new Collector();
    c.updates.push(update("S-2"));
    expect(missingOutput("ledger", c, [], [], ["S-1", "S-2", "S-3"])).toBe(
      "update_finding is missing for S-1, S-3",
    );
    expect(missingOutput("sweep", c, [])).toBe("set_assessment was not called");
  });

  test("is complete when each open finding has an update", () => {
    const c = new Collector();
    c.assessment = {} as Collector["assessment"];
    c.updates.push(update("S-1"));
    expect(missingOutput("ledger", c, [], [], ["S-1"])).toBeUndefined();
    expect(missingOutput("sweep", c, [])).toBeUndefined();
  });

  test("a probe needs a finding or a dismissal of its hypothesis", () => {
    const c = new Collector();
    const h = { id: "H1", outcome: "incomplete" } as Hypothesis;
    expect(missingOutput("probe", c, [], [], [], h)).toBe(
      "record_finding or dismiss_hypothesis is missing for H1",
    );
    h.outcome = "dismissed";
    expect(missingOutput("probe", c, [], [], [], h)).toBeUndefined();
  });
});
