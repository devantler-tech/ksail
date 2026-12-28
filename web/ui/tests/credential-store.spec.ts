import { expect, test } from "@playwright/test";
import { mockApi } from "./mock-api.ts";

const token = {
  key: "HetznerToken", provider: "Hetzner", label: "API token", envVar: "HCLOUD_TOKEN", secret: true,
};

// The desktop app opens while a locked keychain, or one that asks the user first, has not answered. The page has
// to say so, and must not offer to save anything until the stored credentials are there.
test("credentials wait for the system's secure store, and appear once it answers", async ({ page }) => {
  let pending = true;
  await mockApi(page, { mode: "local", capabilities: {} }, async (route, url) => {
    if (url.pathname === "/api/v1/settings/app") {
      await route.fulfill({ json: { editor: "", awsSsoRenewal: false, chat: {} } });
      return true;
    }
    if (url.pathname !== "/api/v1/settings") return false;
    await route.fulfill({ json: {
      credentials: [{ ...token, stored: !pending, source: pending ? "unset" : "store" }],
      secureStorageAvailable: !pending,
      secureStoragePending: pending,
    } });
    return true;
  });
  let configReads = 0;
  await page.route("**/api/v1/config", (route) => {
    configReads++;
    return route.fulfill({
      json: { mode: "local", readOnly: false, authEnabled: false, settingsEnabled: true, capabilities: {} },
    });
  });
  await page.goto("/");
  await page.getByRole("button", { name: "Settings", exact: true }).first().click();
  await page.getByRole("button", { name: "Credentials", exact: true }).click();

  await expect(page.getByText("has not given KSail access to its secure store yet")).toBeVisible();
  await expect(page.getByLabel("API token — variable")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Save settings" })).toHaveCount(0);

  pending = false;
  const readsBefore = configReads;
  await page.getByRole("button", { name: "Check again" }).click();

  await expect(page.getByText("Stored securely")).toBeVisible();
  // The providers that KSail offers depend on the credentials, so they are read again.
  await expect.poll(() => configReads).toBeGreaterThan(readsBefore);
  await expect(page.getByLabel("API token — variable")).toHaveValue("HCLOUD_TOKEN");
  await expect(page.getByRole("button", { name: "Save settings" })).toBeEnabled();
});
