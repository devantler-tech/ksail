import { existsSync } from "node:fs";

// The documentation site before this one published its pages as .html files, below /docs/ and
// later at the top of the site. Older posts, bookmarks and search results still link there
// (ksail#9141). These are its pages, and the page that covers the subject today. A page named
// "index" is the start of its section. The command reference has its own list. The old roadmap has
// no successor, so its address stays "page not found" on purpose.
export const legacyPages = {
  index: "/",
  concepts: "/concepts/",
  configuration: "/configuration/",
  "configuration/cli-options": "/cli-flags/",
  "configuration/declarative-config": "/configuration/declarative-configuration/",
  "configuration/declarative-configuration": "/configuration/declarative-configuration/",
  "configuration/index": "/configuration/",
  "core-concepts": "/concepts/",
  "declarative-configuration": "/configuration/declarative-configuration/",
  faq: "/faq/",
  features: "/guides/",
  overview: "/concepts/",
  "overview/architecture": "/concepts/architecture/",
  "overview/core-concepts": "/concepts/",
  "overview/core-concepts/cert-manager": "/concepts/#cert-manager",
  "overview/core-concepts/cnis": "/concepts/#container-network-interface-cni",
  "overview/core-concepts/container-engines": "/providers/docker/",
  "overview/core-concepts/csis": "/concepts/#container-storage-interface-csi",
  "overview/core-concepts/deployment-tools": "/guides/gitops-workflows/",
  "overview/core-concepts/distributions": "/distributions/",
  "overview/core-concepts/editor.md": "/configuration/declarative-configuration/#speceditor",
  "overview/core-concepts/gateway-controllers": "/configuration/gateway-api/",
  "overview/core-concepts/index": "/concepts/",
  "overview/core-concepts/ingress-controllers": "/configuration/gateway-api/",
  "overview/core-concepts/local-registry":
    "/guides/registry-management/#push-to-the-local-registry",
  "overview/core-concepts/metrics-server": "/concepts/#metrics-server",
  "overview/core-concepts/mirror-registries":
    "/guides/registry-management/#mirror-upstream-registries",
  "overview/core-concepts/providers": "/concepts/#providers",
  "overview/core-concepts/secret-manager": "/guides/secret-management/",
  "overview/index": "/concepts/",
  "overview/project-structure": "/concepts/project-structure/",
  "overview/support-matrix": "/support-matrix/",
  "support-matrix": "/support-matrix/",
  "use-cases": "/guides/",
  "use-cases/e2e-testing-in-cicd": "/guides/cicd-integration/",
  "use-cases/index": "/guides/",
  "use-cases/learning-kubernetes": "/start/quickstart/",
  "use-cases/local-development": "/guides/workload-management/",
};

const contentDirectory = new URL("../content/docs/", import.meta.url);

// pageExists reports whether the site has a page at path.
export function pageExists(path, directory = contentDirectory) {
  const page = path.split("#")[0].replace(/^\/|\/$/g, "");
  const names = page === "" ? ["index"] : [page, `${page}/index`];

  return names.some((name) =>
    ["md", "mdx"].some((type) => existsSync(new URL(`${name}.${type}`, directory))),
  );
}

// legacyPageRedirects maps every address of the earlier site to its current page. It throws when
// that page is gone, so moving a page fails the docs build instead of breaking old links.
export function legacyPageRedirects(directory = contentDirectory) {
  const redirects = {};

  for (const [page, target] of Object.entries(legacyPages)) {
    if (!pageExists(target, directory)) {
      throw new Error(
        `The site has no page ${target} for the old address /docs/${page}.html. ` +
          "Map it to the page that replaced it in docs/src/redirects/legacy-pages.mjs.",
      );
    }

    if (page === "index" || page.endsWith("/index")) {
      const section = `/${page.slice(0, -"index".length)}`;
      redirects[`/docs${section}`] = target;

      if (!pageExists(section)) {
        redirects[section] = target;
      }
    } else {
      redirects[`/docs/${page}.html`] = target;
      redirects[`/${page}.html`] = target;
    }
  }

  return redirects;
}
