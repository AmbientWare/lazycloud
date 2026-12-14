import { expect, type APIRequestContext, type Page } from "@playwright/test";

export const stack = {
  running: process.env.WEB_E2E_STACK === "1",
  session: process.env.WEB_E2E_SESSION ?? "",
  token: process.env.WEB_E2E_TOKEN ?? "",
  workspace: process.env.WEB_E2E_WORKSPACE ?? "",
  app: process.env.WEB_E2E_APP ?? "",
  invitation: process.env.WEB_E2E_INVITATION ?? "",
  guestSession: process.env.WEB_E2E_GUEST_SESSION ?? "",
};

const startSignIn = `/auth/start?return_to=${encodeURIComponent("/callback#code=%2Fdashboard")}`;

export async function signIn(page: Page, baseURL: string, value = stack.session) {
  const { hostname } = new URL(baseURL);
  await page.context().addCookies([
    {
      name: "__Host-lazycloud_session",
      value,
      domain: hostname,
      path: "/",
      secure: true,
      httpOnly: true,
      sameSite: "Lax",
    },
  ]);
  await page.goto(startSignIn);
  await page.waitForURL(
    (url) => !url.pathname.startsWith("/auth/") && url.pathname !== "/callback",
  );
}

export function watchFailures(page: Page): string[] {
  const failures: string[] = [];
  page.on("pageerror", (error) => failures.push(error.message));
  page.on("response", (response) => {
    const path = new URL(response.url()).pathname;
    if (path.startsWith("/v1/") && response.status() >= 500) {
      failures.push(`${response.status()} ${path}`);
    }
  });
  return failures;
}

export async function call(
  request: APIRequestContext,
  method: "GET" | "POST" | "PUT" | "DELETE",
  path: string,
  data?: unknown,
): Promise<unknown> {
  const response = await request.fetch(path, {
    method,
    data,
    headers: { Authorization: `Bearer ${stack.token}` },
  });
  expect(response.ok(), `${method} ${path}: ${await response.text()}`).toBe(true);
  return response.status() === 204 ? null : ((await response.json()) as unknown);
}
