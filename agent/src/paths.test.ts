import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { expect, test } from "vitest";
import { testFiles } from "./paths.js";

test("a .NET probe uploads its test and none of its build output", () => {
  const head = mkdtempSync(join(tmpdir(), "sayso-paths-"));
  for (const f of [
    "probe-H1/Probe.cs",
    "probe-H1/a,b=c.cs",
    "probe-H1/obj/Debug/net10.0/.NETCoreApp,Version=v10.0.AssemblyAttributes.cs",
    "probe-H1/app/bin/Debug/app.json",
  ]) {
    const p = join(head, ".sayso-tests", f);
    mkdirSync(dirname(p), { recursive: true });
    writeFileSync(p, "x");
  }
  expect(testFiles(head, 1 << 20)).toEqual(["probe-H1/Probe.cs"]);
});
