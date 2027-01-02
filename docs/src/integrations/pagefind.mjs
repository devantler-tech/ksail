import { fileURLToPath } from "node:url";
import * as pagefind from "pagefind";

function checked(response) {
  if (response.errors.length > 0) {
    throw new Error(response.errors.join("\n"));
  }
  return response;
}

export default function buildPagefind() {
  return {
    name: "ksail-pagefind",
    hooks: {
      "astro:build:done": async ({ dir, logger }) => {
        const start = performance.now();
        try {
          const { index } = checked(await pagefind.createIndex());
          // Astro renders pages as index.html. Legacy *.html redirect
          // directories are themselves matches for Pagefind's default glob.
          const { page_count } = checked(await index.addDirectory({
            path: fileURLToPath(dir),
            glob: "**/index.html",
          }));
          checked(await index.writeFiles({ outputPath: fileURLToPath(new URL("pagefind/", dir)) }));
          logger.info(`Indexed ${page_count} HTML files in ${((performance.now() - start) / 1000).toFixed(2)}s.`);
        } finally {
          await pagefind.close();
        }
      },
    },
  };
}
