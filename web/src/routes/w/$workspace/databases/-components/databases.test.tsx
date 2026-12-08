import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { WorkspaceContext } from "@/lib/workspace-context";
import { openStreamResponse, stubFetch } from "@/test/fetch";
import { workspace } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";
import { stubResizeObserver } from "@/test/resize-observer";

import { Route as StorageDatabaseRoute } from "../../storage/databases.$databaseId";
import { Route as StorageRoute } from "../../storage/index";
import { Route as DatabaseRoute } from "../$databaseId";
import { Route as SecretsRoute } from "../../secrets/index";
import { Route as DatabasesRoute } from "../index";
import { DeleteDatabaseDialog } from "./DatabaseDialogs";

const fetchMock = stubFetch();
beforeEach(stubResizeObserver);

const gib = 1024 ** 3;

const databaseId = "11111111-1111-4111-8111-111111111111";
const databasePath = `/v1/workspaces/dev/databases/${databaseId}`;

function options(overrides: Partial<Schemas["DatabaseOptions"]> = {}): Schemas["DatabaseOptions"] {
  return {
    available: true,
    sizes: [
      { name: "small", cpu_millis: 1000, memory_bytes: 4 * gib },
      { name: "medium", cpu_millis: 2000, memory_bytes: 8 * gib },
    ],
    engines: [
      { engine: "postgres", major_version: 17, port: 5432 },
      { engine: "valkey", major_version: 8, port: 6379 },
    ],
    volume: { min_gib: 10, max_gib: 1000, default_gib: 25 },
    replica_counts: [0, 1],
    replica_zones: ["same", "different"],
    ...overrides,
  };
}

function database(overrides: Partial<Schemas["Database"]> = {}): Schemas["Database"] {
  return {
    id: databaseId,
    name: "orders",
    engine: "postgres",
    major_version: 17,
    mode: "durable",
    size: "small",
    cpu_millis: 1000,
    memory_bytes: 4 * gib,
    volume: { size_gib: 20, target_gib: 20 },
    status: { phase: "ready" },
    connection: {
      host: "orders.db.internal",
      port: 5432,
      url_secret: "ORDERS_URL",
      password_secret: "ORDERS_PASSWORD",
    },
    workload_id: "22222222-2222-4222-8222-222222222222",
    created_at: "2026-09-07T00:00:00Z",
    ...overrides,
  };
}

function replicated(): Schemas["Database"] {
  const { connection } = database();
  return database({
    connection: {
      ...connection,
      read_url_secret: "ORDERS_RO_URL",
      public_url_secret: "ORDERS_PUBLIC_URL",
    },
    replicas: 1,
    replica_zone: "different",
    sync_state: "sync",
    read_host: "orders-ro.db.internal",
    nodes: [
      { role: "primary", phase: "ready", zone: "us-east-1a" },
      { role: "standby", phase: "starting", zone: "us-east-1b", streaming: true, lag_bytes: 0 },
    ],
    public: true,
    public_host: "orders.db.example.test",
    public_port: 6432,
  });
}

function addressedByName(url: URL): boolean {
  const address = /\/databases\/([^/]+)/.exec(url.pathname)?.[1];
  return address !== undefined && address !== "options" && address !== databaseId;
}

function serve(
  offered: Schemas["DatabaseOptions"],
  answer: () => Response = () => Response.json({}),
  shown: Schemas["Database"] = database(),
) {
  const reads: string[] = [];
  const writes: { method: string; url: URL; body: unknown }[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const url = new URL(request.url);
    if (request.method === "GET") reads.push(url.pathname);
    else {
      const text = await request.text();
      writes.push({ method: request.method, url, body: text ? JSON.parse(text) : undefined });
    }
    if (addressedByName(url)) {
      return Response.json(
        {
          code: "invalid_request",
          message: "invalid request: Invalid format for parameter database",
        },
        { status: 400 },
      );
    }
    if (request.method !== "GET") return answer();
    if (url.pathname.endsWith("/databases/options")) return Response.json(offered);
    if (url.pathname.endsWith("/logs")) {
      return url.searchParams.get("follow") === "true"
        ? openStreamResponse("application/x-ndjson").response
        : new Response("", { headers: { "Content-Type": "application/x-ndjson" } });
    }
    if (url.pathname === databasePath) return Response.json(shown);
    return Response.json({ databases: [], backups: [], volumes: [], secrets: [] });
  });
  return { reads, writes };
}

async function createWith(fill: () => void) {
  await renderDatabases("/w/dev/databases");
  fireEvent.click(await screen.findByRole("button", { name: "New database" }));
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "orders" } });
  fill();
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Create database" })));
}

it.each([
  {
    name: "a durable Postgres on the disk size the server suggests",
    fill: () => {},
    body: { name: "orders", size: "small", engine: "postgres", mode: "durable", volume_gib: 25 },
  },
  {
    name: "a Valkey cache with no disk",
    fill: () => {
      fireEvent.click(screen.getByRole("radio", { name: /Valkey 8/ }));
      fireEvent.click(screen.getByRole("radio", { name: /Cache/ }));
      fireEvent.click(screen.getByRole("radio", { name: /medium/ }));
    },
    body: { name: "orders", size: "medium", engine: "valkey", mode: "cache" },
  },
  {
    name: "a Postgres with a standby in another zone and a public address",
    fill: () => {
      fireEvent.click(screen.getByRole("radio", { name: "Different zone" }));
      fireEvent.click(screen.getByRole("checkbox", { name: /Public address/ }));
    },
    body: {
      name: "orders",
      size: "small",
      engine: "postgres",
      mode: "durable",
      volume_gib: 25,
      replicas: 1,
      replica_zone: "different",
      public: true,
    },
  },
])("creates $name and opens it", async ({ fill, body }) => {
  const { writes } = serve(options(), () => Response.json(database(), { status: 201 }));

  await createWith(fill);

  expect(writes.map((request) => request.body)).toEqual([body]);
  expect(await screen.findByRole("heading", { name: "orders" })).toBeVisible();
});

it.each(["9", "1001", "12.5"])(
  "refuses a disk of %s GiB outside the offered range",
  async (size) => {
    const { writes } = serve(options());

    await createWith(() =>
      fireEvent.change(screen.getByLabelText(/Disk size/), { target: { value: size } }),
    );

    expect(screen.getByRole("button", { name: "Create database" })).toBeDisabled();
    expect(writes).toEqual([]);
  },
);

it("says why a workspace cannot have databases and offers no create", async () => {
  const reason = "this server has no cloud fleet to run databases on";
  serve(
    options({
      available: false,
      unavailable_reason: "no_cloud_fleet",
      unavailable_message: reason,
    }),
  );
  await renderDatabases("/w/dev/databases");

  expect(await screen.findByText("Databases are not available in this workspace")).toBeVisible();
  expect(screen.getByText(reason)).toBeVisible();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "New database" })).not.toBeInTheDocument();
});

it("offers a new database where the workspace can have one", async () => {
  serve(options());
  await renderDatabases("/w/dev/databases");

  expect(await screen.findByRole("button", { name: "New database" })).toBeEnabled();
  expect(screen.getByText("No databases")).toBeVisible();
});

it("a database page reads, follows and changes the database by its id", async () => {
  const { reads, writes } = serve(options(), () => Response.json(database()));
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  expect(await screen.findByRole("heading", { name: "orders" })).toBeVisible();
  await waitFor(() => expect(reads).toContain(`${databasePath}/logs`));

  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Stop" })));
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Backups" }));
  await act(async () =>
    fireEvent.click(await screen.findByRole("button", { name: "Back up now" })),
  );

  expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
    `POST ${databasePath}/stop`,
    `POST ${databasePath}/backups`,
  ]);
});

it("a database page shows each node and the read and public addresses", async () => {
  serve(options(), undefined, replicated());
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  const nodes = (await screen.findByRole("heading", { name: "Nodes" })).closest("section");
  expect(nodes).toHaveTextContent(/Primary.*us-east-1a.*ready/);
  expect(nodes).toHaveTextContent(/Standby.*us-east-1b.*starting/);
  expect(screen.getByText("orders-ro.db.internal:5432")).toBeVisible();
  expect(screen.getByText("ORDERS_RO_URL")).toBeVisible();

  fireEvent.mouseDown(screen.getByRole("tab", { name: "Connect from the internet" }));

  expect(await screen.findByText("orders.db.example.test:6432")).toBeVisible();
  expect(screen.getByText("ORDERS_PUBLIC_URL")).toBeVisible();
});

it.each([
  {
    name: "adds a replica in the chosen zone",
    shown: () => database({ replicas: 0, public: false }),
    action: "Add replica",
    choose: "Different zone",
    body: { replicas: 1, replica_zone: "different" },
  },
  {
    name: "opens a public address",
    shown: () => database({ replicas: 0, public: false }),
    action: "Make public",
    body: { public: true },
  },
  {
    name: "removes the replica",
    shown: replicated,
    action: "Remove replica",
    body: { replicas: 0 },
  },
  {
    name: "closes the public address",
    shown: replicated,
    action: "Make private",
    body: { public: false },
  },
])("a database page $name once confirmed", async ({ shown, action, choose, body }) => {
  const { writes } = serve(options(), () => Response.json(shown()), shown());
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  fireEvent.click(await screen.findByRole("button", { name: action }));
  if (choose) fireEvent.click(await screen.findByRole("radio", { name: choose }));
  expect(writes).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: action })));

  expect(writes.map((request) => [request.method, request.url.pathname, request.body])).toEqual([
    ["PATCH", databasePath, body],
  ]);
});

it.each([
  { name: "takes a final backup unless told not to", untick: false, finalBackup: "true" },
  { name: "skips the final backup once it is unticked", untick: true, finalBackup: "false" },
  { name: "asks for no backup of a cache", cache: true, untick: false, finalBackup: "false" },
])("deleting a database $name", async ({ untick, finalBackup, cache = false }) => {
  const { writes } = serve(options());
  const target = cache
    ? database({ engine: "valkey", mode: "cache", volume: undefined })
    : database();
  render(
    <DeleteDatabaseDialog
      workspace="dev"
      database={target}
      onClose={() => {}}
      onDeleted={() => {}}
    />,
    { wrapper: queryClientWrapper() },
  );

  if (untick) fireEvent.click(screen.getByRole("checkbox", { name: /Take a final backup/ }));
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Delete database" })));

  expect(writes).toHaveLength(1);
  expect(writes[0].method).toBe("DELETE");
  expect(writes[0].url.pathname).toBe(databasePath);
  expect(writes[0].url.searchParams.get("final_backup")).toBe(finalBackup);
});

it.each([
  { from: "/w/dev/storage?view=databases", to: "/w/dev/databases", heading: "Databases" },
  { from: "/w/dev/storage?view=secrets", to: "/w/dev/secrets", heading: "Secrets" },
  {
    from: `/w/dev/storage/databases/${databaseId}`,
    to: `/w/dev/databases/${databaseId}`,
    heading: "orders",
  },
])("an old Storage link $from opens its own section", async ({ from, to, heading }) => {
  serve(options());
  const router = await renderDatabases(from);

  expect(await screen.findByRole("heading", { name: heading })).toBeVisible();
  expect(router.state.location.href).toBe(to);
});

async function renderDatabases(path: string) {
  const current = workspace("workspace-1", "dev");
  const root = createRootRoute({ component: Outlet });
  const layout = createRoute({
    getParentRoute: () => root,
    path: "/w/$workspace",
    component: () => (
      <WorkspaceContext.Provider value={{ workspace: current, workspaces: [current] }}>
        <Outlet />
      </WorkspaceContext.Provider>
    ),
  });
  const child = (route: { update: (options: never) => unknown }, path: string) =>
    route.update({ id: path, path, getParentRoute: () => layout } as never) as typeof layout;
  const router = createRouter({
    routeTree: root.addChildren([
      layout.addChildren([
        child(DatabasesRoute, "/databases/"),
        child(DatabaseRoute, "/databases/$databaseId"),
        child(SecretsRoute, "/secrets/"),
        child(StorageRoute, "/storage/"),
        child(StorageDatabaseRoute, "/storage/databases/$databaseId"),
      ]),
    ]),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(<RouterProvider router={router} />, { wrapper: queryClientWrapper() });
  await act(() => router.load());
  return router;
}
