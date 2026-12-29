import { expect, test } from "@playwright/test";

import { call, signIn, stack, watchFailures } from "./fixtures/stack";
import type { Schemas } from "./fixtures/workspaces";

const { workspace, app, invitation, guestSession } = stack;

test.skip(!stack.running, "WEB_E2E_STACK=1 and a running platform are required");
test.setTimeout(90_000);

test("a signed-out visitor is sent to sign in, and a session opens the dashboard", async ({
  page,
  baseURL,
}) => {
  await page.goto("/dashboard");
  await expect(page).toHaveURL(/\/signin\?error=provider_unavailable$/);
  await expect(page.getByRole("alert")).toBeVisible();

  await signIn(page, baseURL!);
  await expect(page).toHaveURL(new RegExp(`/w/${workspace}/map$`));
  await expect(page.getByRole("heading", { name: "Map", exact: true })).toBeVisible();
});

test("an administrator creates, renames and invites to a workspace", async ({
  page,
  baseURL,
  request,
}) => {
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/apps`);

  await page.getByRole("button", { name: "Workspace", exact: true }).click();
  await page.getByRole("menuitem", { name: "Create workspace" }).click();
  await page.getByRole("dialog").getByRole("textbox").fill(name);
  await page.getByRole("dialog").getByRole("button", { name: "Create", exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`/w/${name}/map$`));
  await expect(page.getByRole("heading", { name: "Map", exact: true })).toBeVisible();

  const renamed = `${name}-x`;
  await page.getByRole("button", { name: "Workspace", exact: true }).click();
  await page.getByRole("menuitem", { name: `Manage ${name} workspace` }).click();
  await page.getByRole("menuitem", { name: "Rename" }).click();
  await page.getByRole("textbox", { name: "Workspace name" }).fill(renamed);
  await page.getByRole("button", { name: "Rename", exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`/w/${renamed}/map$`));

  await page.getByRole("button", { name: "Workspace", exact: true }).click();
  await page.getByRole("menuitem", { name: `Manage ${renamed} workspace` }).click();
  await page.getByRole("menuitem", { name: "Members" }).click();
  const members = page.getByRole("dialog", { name: `${renamed} members` });
  await members.getByRole("textbox", { name: "Email address to invite" }).fill("guest@example.com");
  await members.getByRole("button", { name: "Invite" }).click();
  await expect(page.getByText("Invitation sent to guest@example.com")).toBeVisible();
  await expect(
    members.getByRole("group", { name: "Revoke the invitation to guest@example.com" }),
  ).toBeVisible();
  expect(failures).toEqual([]);
  await call(request, "DELETE", `/v1/workspaces/${renamed}`);
});

test("a deployed app is listed, invoked from the playground and its task opened with logs", async ({
  page,
  baseURL,
}) => {
  test.skip(!app, "WEB_E2E_APP names a deployed example app");
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  await page.goto(`/w/${workspace}/apps`);

  await page.getByRole("link", { name: app, exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`/w/${workspace}/apps/${app}$`));
  await page.getByRole("link", { name: /greet/ }).first().click();
  await expect(page.getByRole("heading", { name: "greet" })).toBeVisible();

  const who = `e2e ${Date.now().toString(36)}`;
  await page.getByLabel("name").fill(who);
  await page.getByRole("button", { name: "Invoke", exact: true }).click();
  await expect(page.getByText(`"hello ${who}"`)).toBeVisible({ timeout: 60_000 });

  await page.getByRole("link", { name: "Open task" }).click();
  const activity = page.getByRole("region", { name: "Activity" });
  await expect(activity.getByText("succeeded", { exact: true })).toBeVisible();
  await activity.getByRole("tab", { name: "Logs" }).click();
  await expect(activity.getByRole("list", { name: "Log output" })).toContainText(`greeting ${who}`);
  await activity.getByRole("link", { name: /^Show container/ }).click();
  await expect(activity.getByText("Placement")).toBeVisible();
  await activity.getByRole("link", { name: "Show all" }).click();
  await expect(activity.getByText("All containers")).toBeVisible();

  await page.goto(`/w/${workspace}/tasks`);
  await expect(page.getByRole("heading", { name: "Tasks", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "greet" }).first()).toBeVisible();
  expect(failures).toEqual([]);
});

test("the playground calls an endpoint, and a web app answers the session on this origin", async ({
  page,
  baseURL,
}) => {
  test.skip(!app, "WEB_E2E_APP names a deployed example app");
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const who = `e2e-${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/apps/${app}/workloads/endpoint/hello`);
  await page.getByRole("textbox", { name: "JSON payload" }).fill(JSON.stringify({ name: who }));
  await page.getByRole("button", { name: "Invoke", exact: true }).click();
  await expect(page.getByText(/^HTTP 200/)).toBeVisible({ timeout: 60_000 });
  await expect(page.getByText(`"hello": "${who}"`)).toBeVisible();

  await page.goto(`/w/${workspace}/apps/${app}/workloads/web/service`);
  await expect(page.getByRole("heading", { name: "service" })).toBeVisible();
  const answer = await page.evaluate(async (path) => {
    const response = await fetch(path);
    return { status: response.status, body: (await response.json()) as unknown };
  }, `/v1/workspaces/${workspace}/apps/${app}/workloads/web/service/invoke/service/ping`);
  expect(answer).toEqual({ status: 200, body: { status: "ok", path: "/service/ping" } });
  expect(failures).toEqual([]);
});

test("an access token is created and its value shown once", async ({ page, baseURL, request }) => {
  await signIn(page, baseURL!);
  await page.goto(`/w/${workspace}/apps?settings=tokens`);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.getByRole("button", { name: "Create token" }).first().click();
  await page.getByPlaceholder("ci-deploy").fill(name);
  await page.getByRole("button", { name: "Create token" }).last().click();
  await expect(page.getByText("Token created")).toBeVisible();
  await expect(page.getByText(/^lc_.{3}•+$/)).toBeVisible();
  await page.getByRole("button", { name: "Reveal token value" }).click();
  await expect(page.getByText(/^lc_[A-Za-z0-9_-]{43}$/)).toBeVisible();
  await page.getByRole("button", { name: "Done" }).click();
  await expect(page.getByText(/^lc_[A-Za-z0-9_-]{43}$/)).toHaveCount(0);
  await expect(page.getByRole("group", { name: `Delete ${name}` })).toBeVisible();

  const { tokens } = (await call(request, "GET", "/v1/tokens")) as Schemas["TokenList"];
  const created = tokens.find((item) => item.name === name);
  await call(request, "DELETE", `/v1/tokens/${created!.id}`);
});

test("a waiting CLI is approved at /activate", async ({ page, baseURL, request }) => {
  const start = await request.post("/v1/device-codes", { data: { client_name: "cli@e2e" } });
  expect(start.status()).toBe(201);
  const login = (await start.json()) as { device_code: string; user_code: string };

  await signIn(page, baseURL!);
  await page.goto(`/activate?code=${login.user_code}`);
  await expect(page.getByText("cli@e2e")).toBeVisible();
  await page.getByRole("button", { name: "Approve" }).click();
  await expect(page.getByText("CLI connected")).toBeVisible();

  const poll = await request.post("/v1/device-codes/token", {
    data: { device_code: login.device_code },
  });
  const answer = (await poll.json()) as { status: string; token?: string };
  expect(answer.status).toBe("approved");
  const me = await request.get("/v1/me", { headers: { Authorization: `Bearer ${answer.token}` } });
  expect(me.status()).toBe(200);
});

test("a secret is created masked and revealed on request", async ({ page, baseURL, request }) => {
  await signIn(page, baseURL!);
  const name = `E2E_${Date.now().toString(36).toUpperCase()}`;
  await page.goto(`/w/${workspace}/secrets`);
  await page.getByRole("button", { name: "New secret" }).click();
  await page.getByPlaceholder("SECRET_NAME").fill(name);
  await page.getByLabel("Value", { exact: true }).fill("test-only-value");
  await page.getByRole("button", { name: "Create secret" }).click();
  await expect(page.getByRole("button", { name: `Reveal secret ${name}` })).toBeVisible();
  await expect(page.getByText("test-only-value")).toHaveCount(0);
  await page.getByRole("button", { name: `Reveal secret ${name}` }).click();
  await expect(page.getByText("test-only-value")).toBeVisible();
  await call(request, "DELETE", `/v1/workspaces/${workspace}/secrets/${name}`);
});

test("a volume takes an uploaded file that is listed, downloaded and removed", async ({
  page,
  baseURL,
  request,
}) => {
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/storage?view=volumes`);
  await page.getByRole("button", { name: "New volume" }).click();
  await page.getByPlaceholder("volume-name").fill(name);
  await page.getByRole("button", { name: "Create volume" }).click();
  await page.getByRole("button", { name, exact: true }).click();

  await page.locator('input[type="file"]').setInputFiles({
    name: "notes.txt",
    mimeType: "text/plain",
    buffer: Buffer.from("written from the dashboard\n"),
  });
  await expect(page.getByRole("button", { name: "Download notes.txt" })).toBeVisible();
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download notes.txt" }).click();
  expect((await download).suggestedFilename()).toBe("notes.txt");

  await page.getByRole("button", { name: "Delete notes.txt" }).click();
  await page.getByRole("button", { name: "Confirm: Delete notes.txt" }).click();
  await expect(page.getByText("Empty directory")).toBeVisible();
  expect(failures).toEqual([]);
  await call(request, "DELETE", `/v1/workspaces/${workspace}/volumes/${name}`);
});

test("a queue takes an item, shows its head and gives it up", async ({ page, baseURL }) => {
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/storage?view=queues`);
  await page.getByRole("button", { name: "New queue" }).click();
  await page.getByLabel("Queue name").fill(name);
  await page.getByLabel("Item (JSON)").fill('{"job": 1}');
  await page.getByRole("button", { name: "Add item" }).click();
  const inspector = page.getByRole("region", { name: `${name} queue inspector` });
  await expect(inspector).toContainText('"job": 1');
  await inspector.getByRole("button", { name: "Remove next item" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Remove next item" }).click();
  await inspector.getByRole("button", { name: "Delete queue" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Delete queue" }).click();
  await expect(page.getByRole("button", { name: new RegExp(name) })).toHaveCount(0);
  expect(failures).toEqual([]);
});

test("a map key is added, edited with a revision check and deleted", async ({ page, baseURL }) => {
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/storage?view=maps`);
  await page.getByRole("button", { name: "New map" }).click();
  await page.getByLabel("Map name").fill(name);
  await page.getByLabel("Key", { exact: true }).fill("status");
  await page.getByLabel("Value (JSON)").fill('{"ready": false}');
  await page.getByRole("combobox", { name: "Expiry" }).click();
  await page.getByRole("option", { name: "No expiry" }).click();
  await page.getByRole("button", { name: "Add key" }).click();
  const inspector = page.getByRole("region", { name: `${name} map inspector` });
  await expect(inspector).toContainText('"ready": false');

  await inspector.getByRole("button", { name: "Edit value" }).click();
  const editor = page.getByRole("dialog", { name: "Edit value" });
  await editor.getByLabel("Value (JSON)").fill('{"ready": true}');
  await editor.getByRole("button", { name: "Save value" }).click();
  await expect(inspector).toContainText('"ready": true');

  await inspector.getByRole("button", { name: "Delete map" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Delete map" }).click();
  await expect(page.getByRole("button", { name: new RegExp(name) })).toHaveCount(0);
  expect(failures).toEqual([]);
});

test("an artifact a task saved is previewed from the task and listed in storage", async ({
  page,
  baseURL,
}) => {
  test.skip(!app, "WEB_E2E_APP names a deployed example app");
  const failures = watchFailures(page);
  await signIn(page, baseURL!);
  const title = `e2e ${Date.now().toString(36)}`;
  await page.goto(`/w/${workspace}/apps/${app}/workloads/function/report`);
  await page.getByLabel("title").fill(title);
  await page.getByRole("button", { name: "Invoke", exact: true }).click();
  const outcome = page
    .locator("section")
    .filter({ has: page.getByRole("link", { name: "Open task" }) });
  await expect(outcome.getByText("succeeded", { exact: true })).toBeVisible({ timeout: 60_000 });
  await page.getByRole("link", { name: "Open task" }).click();

  const activity = page.getByRole("region", { name: "Activity" });
  await activity.getByRole("tab", { name: "Artifacts" }).click();
  await activity.getByRole("button", { name: "Preview report.txt" }).click();
  await expect(page.getByText(`report ${title}`)).toBeVisible();
  await page.keyboard.press("Escape");

  await page.goto(`/w/${workspace}/storage?view=artifacts`);
  await expect(page.getByRole("button", { name: "Preview report.txt" }).first()).toBeVisible();
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download report.txt" }).first().click();
  expect((await download).suggestedFilename()).toBe("report.txt");
  expect(failures).toEqual([]);
});

test("an invited account previews the invitation and joins the workspace", async ({
  page,
  baseURL,
}) => {
  test.skip(!invitation || !guestSession, "WEB_E2E_INVITATION and WEB_E2E_GUEST_SESSION");
  test.skip(test.info().project.name !== "chromium", "the invitation is spent by chromium");
  await signIn(page, baseURL!, guestSession);
  await page.goto(new URL(invitation).pathname);
  await expect(page.getByRole("heading", { name: `Join ${workspace}` })).toBeVisible();
  await expect(page.getByText("You will join as the account you are signed in as")).toBeVisible();
  await page.getByRole("button", { name: "Accept" }).click();
  await expect(page).toHaveURL(new RegExp(`/w/${workspace}/apps$`));

  await page.goto(new URL(invitation).pathname);
  await expect(
    page.getByRole("heading", { name: "This invitation is no longer open" }),
  ).toBeVisible();
});
