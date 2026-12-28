import { AxeBuilder } from "@axe-core/playwright";
import { expect, test } from "@playwright/test";

import { pricingCatalog } from "../../src/test/fixtures";

const pricing = pricingCatalog({
  gpu_rates: [
    {
      gpu_type: "T4",
      enabled: true,
      nanos_per_card_hour: { platform_fleet: 0, connected_cloud: 0, self_hosted: 0 },
    },
  ],
  placement_rates: [
    {
      rate_class: "auto",
      name: "Automatic",
      effective_at: "2026-09-10T00:00:00Z",
      pinned: false,
      preemptible: true,
      cpu_memory_multiplier: 1,
      gpu_multiplier: 1,
      compute_rates: [
        {
          billing_owner: "platform_fleet",
          nanos_per_container_hour: 0,
          nanos_per_cpu_hour: 44_000_000,
          nanos_per_memory_gib_hour: 7_500_000,
          nanos_per_gpu_card_hour: 0,
        },
        {
          billing_owner: "platform_fleet",
          gpu_type: "T4",
          nanos_per_container_hour: 0,
          nanos_per_cpu_hour: 44_000_000,
          nanos_per_memory_gib_hour: 7_500_000,
          nanos_per_gpu_card_hour: 350_000_000,
        },
      ],
    },
  ],
});

test("canonical marketing routes are public, responsive, and accessible", async ({ page }) => {
  await page.route("**/v1/pricing", (route) => route.fulfill({ json: pricing }));
  const authenticatedRequests: string[] = [];
  const consoleErrors: string[] = [];
  page.on("request", (request) => {
    const pathname = new URL(request.url()).pathname;
    if (
      (pathname.startsWith("/v1/") && pathname !== "/v1/pricing") ||
      pathname.startsWith("/auth/")
    ) {
      authenticatedRequests.push(pathname);
    }
  });
  page.on("console", (message) => {
    if (message.type() === "error") consoleErrors.push(message.text());
  });
  await page.emulateMedia({ reducedMotion: "reduce" });

  await page.goto("/");

  await expect(page.getByRole("heading", { name: "Sign in" })).toHaveCount(0);

  const marketingSurface = page.locator(".marketing-site");
  const horizontalOverflow = await marketingSurface.evaluate(
    (element) => element.scrollWidth - element.clientWidth,
  );
  expect(horizontalOverflow).toBeLessThanOrEqual(1);

  await marketingSurface.evaluate((element) => element.scrollTo({ top: element.scrollHeight }));
  await expect(page.getByRole("contentinfo")).toBeVisible();
  const accessibility = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa"]).analyze();
  expect(
    accessibility.violations.map((violation) => violation.id),
    "Marketing accessibility violations",
  ).toEqual([]);

  await page.goto("/platform");
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
  await page.waitForLoadState("networkidle");

  await page.goto("/pricing");
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
  const pricingOverflow = await marketingSurface.evaluate(
    (element) => element.scrollWidth - element.clientWidth,
  );
  expect(pricingOverflow).toBeLessThanOrEqual(1);
  const pricingAccessibility = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa"])
    .analyze();
  expect(
    pricingAccessibility.violations.map((violation) => violation.id),
    "Pricing accessibility violations",
  ).toEqual([]);

  expect(authenticatedRequests).toEqual([]);
  expect(consoleErrors).toEqual([]);
});

test("choosing an SDK language changes every code sample and is remembered", async ({ page }) => {
  await page.goto("/platform");
  const samples = (language: string) =>
    page.getByRole("tabpanel", { name: language, exact: true }).allInnerTexts();
  const switches = page.getByRole("tablist", { name: "Code language" });
  await expect(switches.first()).toBeVisible();
  const python = await samples("Python");
  expect(python.length).toBe(await switches.count());

  await switches.last().getByRole("tab", { name: "Go" }).click();
  await expect(page.getByRole("tabpanel", { name: "Go", exact: true })).toHaveCount(python.length);
  const go = await samples("Go");
  expect(python.filter((sample) => go.includes(sample))).toEqual([]);

  await page.reload();
  await expect(switches.first().getByRole("tab", { name: "Go" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
});

test("dashboard entry remains protected while marketing routes stay public", async ({ page }) => {
  const workspaceRequests: string[] = [];
  page.on("request", (request) => {
    const pathname = new URL(request.url()).pathname;
    if (pathname.startsWith("/v1/")) workspaceRequests.push(pathname);
  });

  const signIn = page.waitForRequest((request) => request.url().includes("/auth/start"));
  await page.goto("/dashboard");

  expect(new URL((await signIn).url()).searchParams.get("return_to")).toBe(
    `/callback#code=${encodeURIComponent("/dashboard")}`,
  );
  expect(workspaceRequests).toEqual([]);
});
