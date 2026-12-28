import { expect, test, type APIRequestContext, type Locator, type Page } from "@playwright/test";

import { call, signIn, stack, watchFailures } from "./fixtures/stack";
import type { Schemas } from "./fixtures/workspaces";

test.skip(!stack.running, "WEB_E2E_STACK=1 and a running platform are required");

type Confirmation = {
  ask: () => Promise<void>;
  prompt: Locator;
  cancel: () => Promise<void>;
  confirm: () => Promise<void>;
};

type Row = {
  thing: string;
  create: (on: { page: Page; request: APIRequestContext }, id: string) => Promise<string>;
  show: (page: Page, name: string) => Promise<Locator>;
  confirmation: (page: Page, name: string) => Confirmation;
};

const workspacePath = `/v1/workspaces/${stack.workspace}`;

function confirmButton(page: Page, label: string): Confirmation {
  const group = page.getByRole("group", { name: label, exact: true });
  const confirm = group.getByRole("button", { name: `Confirm: ${label}` });
  return {
    ask: () => group.getByRole("button", { name: label, exact: true }).click(),
    prompt: confirm,
    cancel: () => group.getByRole("button", { name: "Cancel" }).click(),
    confirm: () => confirm.click(),
  };
}

async function shownAt(page: Page, path: string, label: string): Promise<Locator> {
  await page.goto(path);
  return page.getByRole("group", { name: label, exact: true });
}

async function openWorkspaceMenu(page: Page, name: string) {
  await page.getByRole("button", { name: "Workspace", exact: true }).click();
  await page.getByRole("menuitem", { name: `Manage ${name} workspace` }).click();
}

const rows: Row[] = [
  {
    thing: "a secret",
    create: async ({ request }, id) => {
      const name = id.toUpperCase().replaceAll("-", "_");
      await call(request, "PUT", `${workspacePath}/secrets/${name}`, { value: "test-only" });
      return name;
    },
    show: (page, name) => shownAt(page, `/w/${stack.workspace}/secrets`, `Delete secret ${name}`),
    confirmation: (page, name) => confirmButton(page, `Delete secret ${name}`),
  },
  {
    thing: "a volume",
    create: async ({ request }, id) => {
      await call(request, "POST", `${workspacePath}/volumes`, { name: id });
      return id;
    },
    show: (page, name) =>
      shownAt(page, `/w/${stack.workspace}/storage?view=volumes`, `Delete volume ${name}`),
    confirmation: (page, name) => confirmButton(page, `Delete volume ${name}`),
  },
  {
    thing: "an access token",
    create: async ({ request }, id) => {
      await call(request, "POST", "/v1/tokens", { name: id, expires_in_seconds: 86_400 });
      return id;
    },
    show: (page, name) =>
      shownAt(page, `/w/${stack.workspace}/apps?settings=tokens`, `Delete ${name}`),
    confirmation: (page, name) => confirmButton(page, `Delete ${name}`),
  },
  {
    thing: "a webhook",
    create: async ({ request }, id) => {
      const url = `http://127.0.0.1:9/${id}`;
      await call(request, "POST", `${workspacePath}/webhooks`, { url, events: ["task.failed"] });
      return url;
    },
    show: (page, url) =>
      shownAt(page, `/w/${stack.workspace}/apps?settings=webhooks`, `Delete webhook to ${url}`),
    confirmation: (page, url) => confirmButton(page, `Delete webhook to ${url}`),
  },
  {
    thing: "a custom domain",
    // Registering a domain takes the DNS provider's account, which the local stack lacks.
    create: async ({ page }, id) => {
      const hostname = `${id}.example.com`;
      const at = new Date().toISOString();
      let registered = true;
      await page.route(`**/v1/domains/${hostname}`, (route) => {
        if (route.request().method() !== "DELETE") return route.fallback();
        registered = false;
        return route.fulfill({ status: 204 });
      });
      await page.route(/\/v1\/domains(\?.*)?$/, (route) =>
        route.fulfill({
          json: {
            domains: registered
              ? [
                  {
                    id: "01a27221-b0ce-7e39-8c64-1f2600000003",
                    hostname,
                    phase: "awaiting_verification",
                    cname_target: "edge.example.net",
                    required_records: [],
                    created_at: at,
                    updated_at: at,
                  },
                ]
              : [],
          } satisfies Schemas["DomainList"],
        }),
      );
      return hostname;
    },
    show: (page, hostname) =>
      shownAt(page, `/w/${stack.workspace}/apps?settings=domains`, `Delete ${hostname}`),
    confirmation: (page, hostname) => confirmButton(page, `Delete ${hostname}`),
  },
  {
    thing: "a workspace invitation",
    create: async ({ request }, id) => {
      const email = `${id}@example.com`;
      await call(request, "POST", `${workspacePath}/invitations`, { email });
      return email;
    },
    show: async (page, email) => {
      await page.goto(`/w/${stack.workspace}/apps`);
      await openWorkspaceMenu(page, stack.workspace);
      await page.getByRole("menuitem", { name: "Members" }).click();
      return page.getByRole("group", { name: `Revoke the invitation to ${email}`, exact: true });
    },
    confirmation: (page, email) => confirmButton(page, `Revoke the invitation to ${email}`),
  },
  {
    thing: "a workspace",
    create: async ({ request }, id) => {
      await call(request, "POST", "/v1/workspaces", { name: id });
      return id;
    },
    show: async (page, name) => {
      await page.goto(`/w/${stack.workspace}/apps`);
      await page.getByRole("button", { name: "Workspace", exact: true }).click();
      return page.getByRole("menuitem", { name: `Manage ${name} workspace` });
    },
    confirmation: (page, name) => {
      const dialog = page.getByRole("dialog").filter({ hasText: name });
      const remove = dialog.getByRole("button", { name: "Delete permanently" });
      return {
        ask: async () => {
          await page.getByRole("menuitem", { name: `Manage ${name} workspace` }).click();
          await page.getByRole("menuitem", { name: "Delete" }).click();
        },
        prompt: dialog,
        cancel: () => dialog.getByRole("button", { name: "Keep workspace" }).click(),
        confirm: async () => {
          await expect(remove).toBeDisabled();
          await dialog.getByRole("textbox").fill(name);
          await remove.click();
        },
      };
    },
  },
];

for (const row of rows) {
  test(`deleting ${row.thing} waits for confirmation, cancel keeps it and confirm removes it`, async ({
    page,
    baseURL,
    request,
  }, testInfo) => {
    const failures = watchFailures(page);
    const id = `e2e-${testInfo.project.name}-${Date.now().toString(36)}`;
    const name = await row.create({ page, request }, id);
    await signIn(page, baseURL!);
    const confirmation = row.confirmation(page, name);

    await expect(await row.show(page, name)).toBeVisible();
    await confirmation.ask();
    await expect(confirmation.prompt).toBeVisible();
    await confirmation.cancel();
    await expect(confirmation.prompt).toBeHidden();

    await expect(await row.show(page, name)).toBeVisible();
    await confirmation.ask();
    await confirmation.confirm();
    await expect(confirmation.prompt).toBeHidden();

    await expect(await row.show(page, name)).toHaveCount(0);
    expect(failures).toEqual([]);
  });
}
