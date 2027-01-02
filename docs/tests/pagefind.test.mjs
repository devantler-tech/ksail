import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, sep } from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";

import * as pagefind from "pagefind";

import buildPagefind from "../src/integrations/pagefind.mjs";

function renderPage(title, text) {
  return `<!doctype html><html lang="en"><head><title>${title}</title></head>` +
    `<body data-pagefind-body><h1>${title}</h1><p>${text}</p></body></html>`;
}

test("Pagefind indexes rendered index pages and preserves legacy redirects", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "ksail-pagefind-"));
  t.after(() => rm(directory, { recursive: true, force: true }));

  const guide = join(directory, "guide");
  const legacy = join(directory, "legacy.html");
  const redirectPath = join(legacy, "index.html");
  const redirect = `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=/guide/"></head><body><a href="/guide/">Continue</a></body></html>`;
  await Promise.all([mkdir(guide), mkdir(legacy)]);
  await Promise.all([
    writeFile(join(guide, "index.html"), renderPage("Cluster setup", "Bootstrap Kubernetes.")),
    writeFile(join(guide, "appendix.html"), renderPage("Appendix", "Pineapple recipes.")),
    writeFile(redirectPath, redirect),
  ]);

  await buildPagefind().hooks["astro:build:done"]({
    dir: pathToFileURL(`${directory}${sep}`),
    logger: { info() {} },
  });
  assert.equal(await readFile(redirectPath, "utf8"), redirect);

  const bundle = join(directory, "pagefind");
  assert.ok((await readFile(join(bundle, "pagefind.js"))).length > 0);
  const { languages } = JSON.parse(await readFile(join(bundle, "pagefind-entry.json"), "utf8"));
  assert.equal(languages.en.page_count, 1);

  // The documented glob yields the expected bundle even with the extra HTML file present.
  t.after(() => pagefind.close());
  const { index, errors } = await pagefind.createIndex();
  assert.deepEqual(errors, []);
  const result = await index.addDirectory({ path: directory, glob: "**/index.html" });
  assert.deepEqual(result.errors, []);
  const expected = await index.getFiles();
  assert.deepEqual(expected.errors, []);
  for (const { path, content } of expected.files) {
    const actual = await readFile(join(bundle, path));
    assert.ok(actual.equals(Buffer.from(content)), `Unexpected Pagefind file ${path}`);
  }
});
