import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import test from "node:test";
import { pathToFileURL } from "node:url";

import {
  legacyPageRedirects,
  legacyPages,
  pageExists,
} from "../src/redirects/legacy-pages.mjs";

const content = new URL("../src/content/docs/", import.meta.url);

// headings returns the anchors of the headings in Markdown text. A "#" line inside a code block is
// not a heading.
function headings(markdown) {
  const prose = markdown.replace(/^ *(`{3,}|~{3,})[^]*?^ *\1[`~]* *$/gm, "");

  return [...prose.matchAll(/^#{2,6} (.+)$/gm)].map(([, heading]) =>
    heading
      .toLowerCase()
      .replace(/[^\w\s-]/g, "")
      .trim()
      .replace(/\s/g, "-"),
  );
}

function readPage(path) {
  const page = path.replace(/^\/|\/$/g, "");
  const file = [`${page}.mdx`, `${page}.md`, `${page}/index.mdx`, `${page}/index.md`]
    .map((name) => new URL(name, content))
    .find((url) => existsSync(url));

  return readFileSync(file, "utf8");
}

// The most opened old addresses that showed "page not found" (ksail#9141).
test("the old addresses people open lead to the current pages", () => {
  const redirects = legacyPageRedirects();

  assert.equal(
    redirects["/docs/overview/core-concepts/mirror-registries.html"],
    "/guides/registry-management/#mirror-upstream-registries",
  );
  assert.equal(
    redirects["/overview/core-concepts/secret-manager.html"],
    "/guides/secret-management/",
  );
  assert.equal(redirects["/docs/faq.html"], "/faq/");
  assert.equal(redirects["/docs/"], "/");
  assert.equal(redirects["/overview/core-concepts/"], "/concepts/");
  assert.equal(redirects["/docs/overview/core-concepts/"], "/concepts/");
});

test("an old address never replaces a current page", () => {
  for (const from of Object.keys(legacyPageRedirects())) {
    assert.equal(pageExists(from), false, from);
  }
});

test("every section an old address leads to exists", () => {
  for (const target of Object.values(legacyPages)) {
    const [path, anchor] = target.split("#");
    if (anchor !== undefined) {
      assert.ok(headings(readPage(path)).includes(anchor), target);
    }
  }
});

test("a heading in a code block is not a section", () => {
  assert.deepEqual(
    headings("## One\n\n```md\n## Two\n```\n\n## Three\n\n  ~~~~sh\n## Four\n  ~~~~\n\n## Five\n"),
    ["one", "three", "five"],
  );
});

test("a page that is gone fails instead of redirecting nowhere", () => {
  assert.throws(
    () => legacyPageRedirects(pathToFileURL("/nonexistent/")),
    /The site has no page \/ for the old address/,
  );
});
