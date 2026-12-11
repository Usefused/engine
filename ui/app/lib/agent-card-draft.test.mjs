import assert from "node:assert/strict";
import test from "node:test";
import {
  convertAgentCard,
  parseAgentCard,
  readAgentCardFile,
} from "./agent-card-draft.ts";

const card = {
  name: "Billing",
  version: "1.0",
  skills: [{ id: "invoice", tags: ["billing"] }],
  extensions: { date: "2026-12-11", enabled: false, code: "001", count: 0 },
};

// Switching syntax must preserve the entire registry document, including extension fields and string scalars.
test("JSON and YAML round-trip without changing the card", () => {
  const json = { source: JSON.stringify(card), format: "json" };
  const yaml = convertAgentCard(json, "yaml");
  assert.deepEqual(parseAgentCard(yaml), card);
  assert.deepEqual(parseAgentCard(convertAgentCard(yaml, "json")), card);
  assert.deepEqual(convertAgentCard({ source: "", format: "json" }, "yaml"), {
    source: "",
    format: "yaml",
  });
});

// Conversion failures must leave the exact source available for repair instead of replacing it with an empty object.
test("invalid and non-JSON YAML documents cannot be converted", () => {
  const invalid = { source: '{"name":', format: "json" };
  assert.throws(
    /** Exercise failure before the caller can replace its draft. */ () =>
      convertAgentCard(invalid, "yaml"),
    /JSON syntax/
  );
  assert.equal(invalid.source, '{"name":');
  for (const source of ["null", "[]", "name"]) {
    assert.throws(
      /** Cards must have an object root in either syntax. */ () =>
        parseAgentCard({ source, format: "yaml" }),
      /mapping/
    );
  }
  assert.throws(
    /** YAML cycles cannot be represented in the JSON request. */ () =>
      parseAgentCard({ source: "name: &loop { self: *loop }", format: "yaml" }),
    /circular/
  );
  assert.throws(
    /** A non-finite YAML number must not silently become null in JSON. */ () =>
      parseAgentCard({ source: "value: .inf", format: "yaml" }),
    /finite/
  );
});

// Imports preserve source and comments in the editor while rejected files are never read.
test("attachments choose the matching editor mode and enforce the size limit before reading", async () => {
  const source = "# A local card\nname: Billing\nversion: '1.0'\n";
  const yaml = await readAgentCardFile({
    name: "card.YML",
    size: source.length,
    text: /** Supply the exact local attachment contents. */ async () => source,
  });
  assert.deepEqual(yaml, { source, format: "yaml" });
  const malformed = await readAgentCardFile({
    name: "card.json",
    size: 1,
    text: /** Invalid source remains editable rather than disappearing. */ async () =>
      "{",
  });
  assert.deepEqual(malformed, { source: "{", format: "json" });
  let reads = 0;
  /** Detect accidental allocation before an attachment has passed its metadata checks. */
  async function read() {
    reads++;
    return source;
  }
  await assert.rejects(
    readAgentCardFile({ name: "card.yaml", size: 1048577, text: read }),
    /1 MiB/
  );
  await assert.rejects(
    readAgentCardFile({ name: "card.txt", size: 2, text: read }),
    /JSON or YAML/
  );
  assert.equal(reads, 0);
});
