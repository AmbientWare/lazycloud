import { stubFetch } from "@/test/fetch";
import { sessionUser, workspace } from "@/test/fixtures";
import { testQueryClient } from "@/test/query-client";
import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { clearStoredAuthToken, setStoredAuthToken } from "@/lib/auth";
import type { Schemas } from "@/lib/api/client";
import { Route as AuthorizeRoute } from "@/routes/authorize";

const fetchMock = stubFetch();
const leave = vi.fn<(url: string) => void>();
const session: Schemas["Me"] = {
  user: sessionUser({ is_admin: false }),
  workspaces: [workspace("ws-1", "dev")],
};
const REDIRECT_URI = "https://app.example/callback?tenant=7";
const QUERY =
  `?response_type=code&client_id=lcc_client&code_challenge=challenge&code_challenge_method=S256` +
  `&state=1e3&scope=offline_access&redirect_uri=${encodeURIComponent(REDIRECT_URI)}`;

beforeEach(() => {
  leave.mockReset();
  vi.stubGlobal("location", { origin: "https://dashboard.example", assign: leave, replace: leave });
  setStoredAuthToken("test-session");
});

afterEach(clearStoredAuthToken);

it.each([
  {
    request: "one the server refuses",
    query: QUERY,
    preview: () =>
      Response.json(
        { code: "invalid_request", message: "redirect_uri is not registered" },
        { status: 400 },
      ),
  },
  {
    request: "one the server could not check",
    query: QUERY,
    preview: () => new Response("Unavailable", { status: 503 }),
  },
  {
    request: "one that asks for something other than a code",
    query: QUERY.replace("response_type=code", "response_type=token"),
    preview: () => Response.json({ client_name: "Notebook", redirect_host: "app.example" }),
  },
])(
  "never sends the browser to a redirect URI the server did not accept: $request",
  async ({ query, preview }) => {
    answer(preview);
    await renderAuthorize(query);

    await screen.findByRole("alert");
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
    expect(leave).not.toHaveBeenCalled();
  },
);

it.each([
  {
    decision: "Approve",
    lands: "https://app.example/callback?tenant=7&code=lco_code&state=1e3",
  },
  {
    decision: "Deny",
    lands:
      "https://app.example/callback?tenant=7&error=access_denied&state=1e3&iss=https%3A%2F%2Fdashboard.example",
  },
])("returns to the app with the request it sent: $decision", async ({ decision, lands }) => {
  const approvals: unknown[] = [];
  answer(
    () => Response.json({ client_name: "Notebook", redirect_host: "app.example" }),
    async (request) => {
      approvals.push(await request.json());
      return Response.json(
        { redirect_url: "https://app.example/callback?tenant=7&code=lco_code&state=1e3" },
        { status: 201 },
      );
    },
  );
  await renderAuthorize(QUERY);

  const button = await screen.findByRole("button", { name: decision });
  fireEvent.click(button);
  fireEvent.click(button);

  await waitFor(() => expect(leave).toHaveBeenCalledWith(lands));
  expect(leave).toHaveBeenCalledTimes(1);
  expect(approvals).toEqual(
    decision === "Approve"
      ? [
          {
            client_id: "lcc_client",
            redirect_uri: REDIRECT_URI,
            code_challenge: "challenge",
            code_challenge_method: "S256",
            state: "1e3",
            workspaces: ["dev"],
          },
        ]
      : [],
  );
});

function answer(
  preview: () => Response,
  approve: (request: Request) => Promise<Response> = async () =>
    new Response(null, { status: 500 }),
) {
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path === "/v1/me") return Response.json(session);
    if (path === "/v1/connectors/preview") return preview();
    if (path === "/v1/connectors" && request.method === "POST") return approve(request);
    return new Response(null, { status: 404 });
  });
}

async function renderAuthorize(query: string) {
  const root = createRootRoute({ component: Outlet });
  const authorize = createRoute({
    getParentRoute: () => root,
    path: "/authorize",
    component: AuthorizeRoute.options.component,
  });
  const router = createRouter({
    routeTree: root.addChildren([authorize]),
    history: createMemoryHistory({ initialEntries: [`/authorize${query}`] }),
  });
  render(
    <QueryClientProvider client={testQueryClient()}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  await act(() => router.load());
}
