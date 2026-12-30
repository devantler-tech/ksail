// Checks the built site: the plain-text pages for AI assistants have to be there and stay readable.
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import test from "node:test";

const dist = new URL("../dist/", import.meta.url);
const read = (path) => readFileSync(new URL(path, dist), "utf8");

test("llms.txt links only to files that are part of the site", () => {
  const links = [...read("llms.txt").matchAll(/\]\((https:\/\/ksail\.devantler\.tech\/([^)]+))\)/g)];
  assert.ok(links.length >= 6, `only ${links.length} links`);
  for (const [, address, path] of links) {
    assert.ok(existsSync(fileURLToPath(new URL(path, dist))), `${address} is not on the site`);
  }
});

test("each set holds the pages its name promises, with their lines intact", () => {
  for (const [set, heading, line] of [
    ["getting-started", "# Installation", /^\s*brew install /m],
    ["configuration", "# Declarative Configuration", /^\| `cluster` /m],
    ["commands", "# ksail cluster create", /^ {2}ksail cluster create \[flags\]$/m],
    ["guides", "# Troubleshooting", /^#+ /m],
  ]) {
    const text = read(`_llms-txt/${set}.txt`);
    assert.ok(text.includes(`\n${heading}\n`), `${set} has no page "${heading}"`);
    assert.match(text, line, `${set} lost its line breaks`);
    assert.doesNotMatch(text, /Section titled/, `${set} repeats every heading`);
  }
});
