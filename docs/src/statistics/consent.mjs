// Visitor statistics for ksail.devantler.tech, counted only after a reader says yes.
//
// Until then the pages load no tracker and send nothing. Statistics.astro holds the question, and
// the privacy page tells readers what is counted.

/** The only entry in the browser's storage: the answer and the day it was given. */
export const storageKey = "ksail-docs-statistics";

/** An answer is asked for again after this many months. The privacy page names the same number. */
export const answerMonths = 12;

/** The function the tracker asks before each request. Its name is in the tracker's attributes. */
export const beforeSendName = "ksailStatisticsBeforeSend";

/** The Umami tracker, attribute for attribute. */
export const trackerAttributes = {
  src: "https://analytics.platform.devantler.tech/script.js",
  "data-website-id": "27f83d6b-8ce4-4239-9387-eabc7f57cd68",
  // The tracker sends only from this host, so forks, previews and local builds are not counted.
  // This is not a guard against somebody else sending false numbers.
  "data-domains": "ksail.devantler.tech",
  "data-do-not-track": "true",
  "data-exclude-search": "true",
  "data-exclude-hash": "true",
  "data-before-send": beforeSendName,
};

/** readAnswer returns "yes" or "no", or null when there is no answer that still holds. */
export function readAnswer(storage, now = new Date()) {
  let saved;
  try {
    saved = JSON.parse(storage().getItem(storageKey));
  } catch {
    return null;
  }

  if (saved?.answer !== "yes" && saved?.answer !== "no") return null;

  const given = new Date(`${saved.on}T00:00:00Z`);
  if (Number.isNaN(given.getTime()) || given > now) return null;

  given.setUTCMonth(given.getUTCMonth() + answerMonths);

  return given > now ? saved.answer : null;
}

/** saveAnswer reports whether the browser kept the answer. */
export function saveAnswer(storage, answer, now = new Date()) {
  try {
    // Removing first means that a full storage can't keep an old yes after a no.
    storage().removeItem(storageKey);
    storage().setItem(storageKey, JSON.stringify({ answer, on: now.toISOString().slice(0, 10) }));
  } catch {
    return false;
  }

  return readAnswer(storage, now) === answer;
}

/** canSave reports whether an answer could be remembered. If not, every page would ask again. */
export function canSave(storage) {
  try {
    storage().setItem(`${storageKey}-test`, "");
    storage().removeItem(`${storageKey}-test`);
  } catch {
    return false;
  }

  return true;
}

/** refusesTracking reports whether the browser sends Do Not Track. */
export function refusesTracking(window) {
  return [window.navigator?.doNotTrack, window.doNotTrack].some((value) => value === "1" || value === "yes");
}

/** startStatistics connects the question on the page, and counts for a reader who said yes. */
export function startStatistics(window) {
  const { document } = window;
  // Reading window.localStorage throws in a browser that blocks storage, so it is read late.
  const storage = () => window.localStorage;
  const panel = document.querySelector("[data-statistics]");
  if (!panel) return;
  // Inside the footer, the "On this page" column would lie on top of the question and catch its clicks.
  document.body.append(panel);

  // A no holds on this page even if the browser can't save it.
  let refused = false;
  const mayCount = () => !refused && !refusesTracking(window) && readAnswer(storage) === "yes";
  window[beforeSendName] = (_type, payload) => (mayCount() ? payload : false);

  let loaded = false;
  const count = () => {
    if (loaded || !mayCount()) return;
    loaded = true;

    const tracker = document.createElement("script");
    for (const [name, value] of Object.entries(trackerAttributes)) tracker.setAttribute(name, value);
    document.head.append(tracker);
  };

  let openedBy = null;
  const show = () => {
    const unanswered = canSave(storage) ? "none" : "unsaved";
    const state = refusesTracking(window) ? "dnt" : (readAnswer(storage) ?? unanswered);
    for (const text of panel.querySelectorAll("[data-statistics-state]")) {
      text.hidden = text.dataset.statisticsState !== state;
    }
    panel.hidden = false;
  };
  const close = () => {
    panel.hidden = true;
    openedBy?.focus();
    openedBy = null;
  };
  const choose = (answer) => {
    refused = answer !== "yes";
    saveAnswer(storage, answer);
    count();
    close();
  };
  // Closing the question without an answer is a no. Closing it after an answer changes nothing.
  const dismiss = () => (readAnswer(storage) === null ? choose("no") : close());

  for (const button of panel.querySelectorAll("[data-statistics-answer]")) {
    button.addEventListener("click", () => choose(button.dataset.statisticsAnswer));
  }
  panel.querySelector("[data-statistics-close]").addEventListener("click", dismiss);
  panel.addEventListener("keydown", (event) => {
    if (event.key === "Escape") dismiss();
  });
  for (const button of document.querySelectorAll("[data-statistics-open]")) {
    button.addEventListener("click", () => {
      openedBy = button;
      show();
      panel.focus();
    });
  }

  // Asking one screen down keeps the question off the first thing a reader came for. The focus
  // stays where it is, so nobody is interrupted while reading or typing.
  const ask = () => {
    if (window.scrollY < window.innerHeight) return;
    window.removeEventListener("scroll", ask);
    if (readAnswer(storage) === null && !refused && !refusesTracking(window) && canSave(storage)) show();
  };
  window.addEventListener("scroll", ask, { passive: true });
  ask();
  count();
}
