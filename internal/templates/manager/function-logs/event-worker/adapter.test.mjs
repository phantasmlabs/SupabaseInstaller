import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import { runInNewContext } from "node:vm";
import assert from "node:assert/strict";
import { test } from "node:test";

const source = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
const normalize = runInNewContext(
  stripTypeScriptTypes(source.slice(0, source.indexOf("const verificationFixtures"))) + "\nnormalize",
  { Deno: { env: { get: () => "project" } }, crypto, TextEncoder },
);
test("normalizes deployed function paths without accepting traversal or main", async () => {
  const fixture = JSON.parse(readFileSync(new URL("./fixtures/log-event.json", import.meta.url)));
  for (const prefix of ["./examples/", "/home/deno/functions/"]) {
    fixture.metadata.service_path = prefix + "contract-log";
    assert.equal((await normalize(fixture))?.functionName, "contract-log");
    for (const name of ["main", "../secret", "hello/other", "hello\\other", ""]) {
      fixture.metadata.service_path = prefix + name;
      assert.equal(await normalize(fixture), undefined);
    }
  }
});
