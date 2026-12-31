import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  answerMonths,
  beforeSendName,
  canSave,
  readAnswer,
  saveAnswer,
  startStatistics,
  storageKey,
  trackerAttributes,
} from "../src/statistics/consent.mjs";

const today = new Date("2026-12-29T12:00:00Z");

function memoryStorage(entries = {}) {
  const saved = new Map(Object.entries(entries));

  return {
    getItem: (key) => saved.get(key) ?? null,
    setItem: (key, value) => saved.set(key, value),
    removeItem: (key) => saved.delete(key),
  };
}

// A storage that is full: it can be read and emptied, but not written.
function fullStorage(entries) {
  return {
    ...memoryStorage(entries),
    setItem: () => {
      throw new Error("QuotaExceededError");
    },
  };
}

function answered(answer, on = new Date().toISOString().slice(0, 10)) {
  return { [storageKey]: JSON.stringify({ answer, on }) };
}

function element(dataset = {}) {
  const listeners = {};

  return {
    dataset,
    hidden: true,
    focus: () => {},
    addEventListener: (type, listener) => {
      listeners[type] = listener;
    },
    dispatch: (type, event = {}) => listeners[type]?.(event),
  };
}

// openPage starts the statistics on a page with the question, as Statistics.astro and Footer.astro render it.
function openPage({ localStorage = memoryStorage(), doNotTrack = null } = {}) {
  const yes = element({ statisticsAnswer: "yes" });
  const no = element({ statisticsAnswer: "no" });
  const close = element();
  const open = element();
  const states = ["yes", "no", "dnt", "unsaved"].map((state) => element({ statisticsState: state }));
  const panel = Object.assign(element(), {
    querySelector: () => close,
    querySelectorAll: (selector) => (selector === "[data-statistics-answer]" ? [yes, no] : states),
  });
  const trackers = [];
  const page = element();
  const window = Object.assign(page, {
    localStorage,
    navigator: { doNotTrack },
    scrollY: 0,
    innerHeight: 800,
    removeEventListener: () => {},
    document: {
      querySelector: () => panel,
      querySelectorAll: () => [open],
      createElement: () => {
        const attributes = {};

        return { attributes, setAttribute: (name, value) => (attributes[name] = value) };
      },
      body: { append: () => {} },
      head: { append: (tracker) => trackers.push(tracker.attributes) },
    },
  });
  startStatistics(window);

  return {
    yes,
    no,
    close,
    open,
    panel,
    trackers,
    localStorage,
    shown: () => states.filter((text) => !text.hidden).map((text) => text.dataset.statisticsState),
    scroll: () => {
      window.scrollY = 900;
      window.dispatch("scroll");
    },
    send: () => window[beforeSendName]("event", "a page view"),
  };
}

test("an answer holds for the promised number of months", () => {
  const read = (on, now = today) => readAnswer(() => memoryStorage(answered("yes", on)), now);

  assert.equal(read("2026-12-29"), "yes");
  assert.equal(read("2025-12-30"), "yes");
  assert.equal(read("2025-12-29"), null);
  assert.equal(read("2026-12-30"), null, "an answer from the future");
  assert.equal(read("someday"), null);
});

test("anything but a saved yes or no is no answer", () => {
  for (const value of ["", "yes", "null", "{}", '{"answer":"maybe","on":"2026-12-29"}', '{"answer":"yes"}']) {
    assert.equal(readAnswer(() => memoryStorage({ [storageKey]: value }), today), null, value);
  }

  const blocked = () => {
    throw new Error("SecurityError");
  };
  assert.equal(readAnswer(blocked, today), null);
  assert.equal(saveAnswer(blocked, "yes", today), false);
  assert.equal(canSave(blocked), false);
});

test("a no removes an old yes even when the storage is full", () => {
  const storage = fullStorage(answered("yes"));

  assert.equal(saveAnswer(() => storage, "no"), false);
  assert.equal(readAnswer(() => storage), null);
});

test("nothing is loaded or sent before an answer", () => {
  const page = openPage();

  assert.equal(page.panel.hidden, true, "the question waits until the reader scrolls");
  page.scroll();
  assert.equal(page.panel.hidden, false);
  assert.deepEqual(page.trackers, []);
  assert.equal(page.send(), false);
});

test("a yes counts this page and the next ones", () => {
  const page = openPage();
  page.scroll();
  page.yes.dispatch("click");

  assert.equal(page.panel.hidden, true);
  assert.deepEqual(page.trackers, [trackerAttributes]);
  assert.equal(page.send(), "a page view");

  const next = openPage({ localStorage: page.localStorage });
  next.scroll();
  assert.equal(next.panel.hidden, true, "the question is asked once");
  assert.deepEqual(next.trackers, [trackerAttributes]);
});

test("a no, Close and Escape all end the question without counting", () => {
  const ends = {
    no: (page) => page.no.dispatch("click"),
    close: (page) => page.close.dispatch("click"),
    escape: (page) => page.panel.dispatch("keydown", { key: "Escape" }),
  };

  for (const [name, end] of Object.entries(ends)) {
    const page = openPage();
    page.scroll();
    end(page);
    assert.equal(page.panel.hidden, true, name);
    assert.deepEqual(page.trackers, [], name);

    const next = openPage({ localStorage: page.localStorage });
    next.scroll();
    assert.equal(next.panel.hidden, true, name);
    assert.deepEqual(next.trackers, [], name);
  }
});

test("a yes can be taken back on any page, also when the browser can't save it", () => {
  for (const localStorage of [memoryStorage(answered("yes")), fullStorage(answered("yes"))]) {
    const page = openPage({ localStorage });
    assert.equal(page.send(), "a page view");
    page.open.dispatch("click");
    assert.equal(page.panel.hidden, false);
    page.no.dispatch("click");
    assert.equal(page.send(), false);
    assert.deepEqual(openPage({ localStorage }).trackers, []);
  }
});

test("looking at the answer and closing again keeps it", () => {
  const page = openPage({ localStorage: memoryStorage(answered("yes")) });
  page.open.dispatch("click");
  page.close.dispatch("click");

  assert.equal(page.send(), "a page view");
});

test("the question says what really happens to the visits", () => {
  const shown = (options) => {
    const page = openPage(options);
    page.open.dispatch("click");

    return page.shown();
  };

  assert.deepEqual(shown(), []);
  assert.deepEqual(shown({ localStorage: memoryStorage(answered("no")) }), ["no"]);
  assert.deepEqual(shown({ localStorage: fullStorage(answered("yes")) }), ["yes"], "an old yes still counts");
  assert.deepEqual(shown({ localStorage: fullStorage() }), ["unsaved"]);
  assert.deepEqual(shown({ localStorage: memoryStorage(answered("yes")), doNotTrack: "1" }), ["dnt"]);
});

test("Do Not Track is never asked or counted", () => {
  const page = openPage({ localStorage: memoryStorage(answered("yes")), doNotTrack: "1" });
  page.scroll();

  assert.equal(page.panel.hidden, true);
  assert.deepEqual(page.trackers, []);
  assert.equal(page.send(), false);
});

test("a browser that can't save an answer isn't asked", () => {
  const page = openPage({ localStorage: fullStorage() });
  page.scroll();

  assert.equal(page.panel.hidden, true);
  page.yes.dispatch("click");
  assert.deepEqual(page.trackers, []);
});

test("the privacy page names the stored entry and how long it counts", () => {
  const page = readFileSync(new URL("../src/content/docs/privacy.md", import.meta.url), "utf8");

  assert.ok(page.includes(`\`${storageKey}\` holds your answer and its date. It counts for ${answerMonths} months`));
});
