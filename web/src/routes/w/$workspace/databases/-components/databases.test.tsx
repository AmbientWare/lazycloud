import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { formatBytes } from "@/lib/format";
import { openStreamResponse, stubFetch } from "@/test/fetch";
import { queryClientWrapper } from "@/test/query-client";
import { stubResizeObserver } from "@/test/resize-observer";
import { stubScrollIntoView } from "@/test/scroll-into-view";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as StorageDatabaseRoute } from "../../storage/databases.$databaseId";
import { Route as StorageRoute } from "../../storage/index";
import { Route as DatabaseRoute } from "../$databaseId";
import { Route as SecretsRoute } from "../../secrets/index";
import { Route as DatabasesRoute } from "../index";
import { DeleteDatabaseDialog } from "./DatabaseDialogs";

const fetchMock = stubFetch();
beforeEach(() => {
  stubResizeObserver();
  stubScrollIntoView();
});

const gib = 1024 ** 3;

const databaseId = "11111111-1111-4111-8111-111111111111";
const databasePath = `/v1/workspaces/dev/databases/${databaseId}`;

function options(overrides: Partial<Schemas["DatabaseOptions"]> = {}): Schemas["DatabaseOptions"] {
  return {
    available: true,
    sizes: [
      {
        name: "small",
        cpu_millis: 500,
        memory_bytes: 4 * gib,
        monthly_nanos: 40_000_000_000,
        high_availability_monthly_nanos: 60_000_000_000,
      },
      {
        name: "medium",
        cpu_millis: 1000,
        memory_bytes: 8 * gib,
        monthly_nanos: 80_000_000_000,
        high_availability_monthly_nanos: 120_000_000_000,
      },
    ],
    engines: [
      { engine: "postgres", major_version: 17, port: 5432 },
      { engine: "valkey", major_version: 8, port: 6379 },
    ],
    volume: {
      min_gib: 10,
      max_gib: 1000,
      default_gib: 25,
      auto_grow: { at_percent: 80, step_percent: 10, step_min_gib: 10, wait_hours: 6 },
    },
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
    high_availability: false,
    workload_id: "22222222-2222-4222-8222-222222222222",
    created_at: "2026-09-07T00:00:00Z",
    ...overrides,
  };
}

function replicated(): Schemas["Database"] {
  return database({
    high_availability: true,
    sync_state: "sync",
    nodes: [
      { role: "primary", phase: "ready", zone: "us-east-1a" },
      { role: "standby", phase: "starting", zone: "us-east-1b", streaming: true, lag_bytes: 0 },
    ],
    public: true,
    public_host: "orders.db.example.test",
    public_port: 6432,
  });
}

function credential(
  overrides: Partial<Schemas["DatabaseCredential"]> = {},
): Schemas["DatabaseCredential"] {
  return {
    name: "orders",
    access: "admin",
    default: true,
    username: "orders",
    state: "ready",
    secrets: [{ name: "LAZYCLOUD_DB_ORDERS_URL", holds: "url" }],
    created_at: "2026-09-07T00:00:00Z",
    rotated_at: "2026-09-07T00:00:00Z",
    ...overrides,
  };
}

const reporting = credential({
  name: "reporting",
  access: "read_only",
  default: false,
  username: "reporting",
  secrets: [{ name: "LAZYCLOUD_DB_ORDERS__REPORTING_URL", holds: "url" }],
});

function addressedByName(url: URL): boolean {
  const address = /\/databases\/([^/]+)/.exec(url.pathname)?.[1];
  return address !== undefined && address !== "options" && address !== databaseId;
}

function serve(
  offered: Schemas["DatabaseOptions"],
  answer: () => Response = () => Response.json({}),
  shown: Schemas["Database"] = database(),
  credentials: Schemas["DatabaseCredential"][] = [],
  backups: Schemas["DatabaseBackup"][] = [],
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
    if (url.pathname === `${databasePath}/credentials`) return Response.json({ credentials });
    if (url.pathname.endsWith("/value")) {
      return Response.json({ value: `postgres://${url.pathname.split("/").at(-2)}` });
    }
    return Response.json({ databases: [], backups, volumes: [], secrets: [] });
  });
  return { reads, writes };
}

async function createWith(fill: () => void | Promise<void>) {
  await renderDatabases("/w/dev/databases");
  fireEvent.click(await screen.findByRole("button", { name: "New database" }));
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "orders" } });
  await fill();
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Create database" })));
}

it.each([
  {
    name: "a durable Postgres on the disk size the server suggests",
    fill: () => {},
    body: {
      name: "orders",
      size: "small",
      engine: "postgres",
      mode: "durable",
      volume_gib: 25,
      public: true,
    },
  },
  {
    name: "a private Valkey cache with no disk",
    fill: async () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Public address/ }));
      fireEvent.click(screen.getByRole("radio", { name: /Valkey 8/ }));
      fireEvent.click(screen.getByRole("radio", { name: /Cache/ }));
      fireEvent.keyDown(screen.getByRole("combobox", { name: "Size" }), { key: "Enter" });
      fireEvent.click(await screen.findByRole("option", { name: /medium/ }));
    },
    body: { name: "orders", size: "medium", engine: "valkey", mode: "cache" },
  },
  {
    name: "a Postgres with high availability",
    fill: async () => {
      const priced = async (price: RegExp) => {
        fireEvent.keyDown(screen.getByRole("combobox", { name: "Size" }), { key: "Enter" });
        const small = within(await screen.findByRole("listbox")).getByRole("option", {
          name: /small/,
        });
        expect(small).toHaveTextContent(price);
        fireEvent.click(small);
      };
      await priced(/\$40\s*a month/);
      fireEvent.click(screen.getByRole("checkbox", { name: /High availability/ }));
      await priced(/\$60\s*a month/);
    },
    body: {
      name: "orders",
      size: "small",
      engine: "postgres",
      mode: "durable",
      volume_gib: 25,
      high_availability: true,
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

    await createWith(() => {
      fireEvent.change(screen.getByLabelText(/Disk size/), { target: { value: size } });
    });

    expect(screen.getByRole("button", { name: "Create database" })).toBeDisabled();
    expect(writes).toEqual([]);
  },
);

it("says what is wrong with a name before it can be sent", async () => {
  const { writes } = serve(options());
  await renderDatabases("/w/dev/databases");
  fireEvent.click(await screen.findByRole("button", { name: "New database" }));

  fireEvent.change(await screen.findByLabelText(/^Name/), {
    target: { value: "Audit K Bad Name!" },
  });

  expect(screen.getByText(/Use lowercase letters, digits, and hyphens/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Create database" })).toBeDisabled();
  expect(writes).toEqual([]);
});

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

  fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  expect(screen.getByRole("dialog", { name: "Stop orders?" })).toHaveTextContent(
    "Every connection drops",
  );
  expect(writes).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Stop database" })));
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Backups" }));
  await act(async () =>
    fireEvent.click(await screen.findByRole("button", { name: "Back up now" })),
  );

  expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
    `POST ${databasePath}/stop`,
    `POST ${databasePath}/backups`,
  ]);
});

it("a backup shows the size of what it holds, not of the disk it restores to", async () => {
  const disk = 15 * gib;
  const held = 9.8 * gib;
  serve(
    options(),
    undefined,
    database(),
    [],
    [
      {
        id: "22222222-2222-4222-8222-222222222222",
        database_id: databaseId,
        database_name: "orders",
        engine: "postgres",
        major_version: 17,
        kind: "manual",
        state: "ready",
        taken_at: "2026-05-01T00:00:00Z",
        bytes: disk,
        data_bytes: held,
      },
    ],
  );
  await renderDatabases(`/w/dev/databases/${databaseId}`);
  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Backups" }));

  const size = await screen.findByText(formatBytes(held));
  expect(size.closest("tr")).not.toHaveTextContent(formatBytes(disk));
});

it("a database page shows each node", async () => {
  serve(options(), undefined, replicated());
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  const nodes = (await screen.findByRole("heading", { name: "Nodes" })).closest("section");
  expect(nodes).toHaveTextContent(/Primary.*us-east-1a.*ready/);
  expect(nodes).toHaveTextContent(/Standby.*us-east-1b.*starting/);
});

it.each([
  {
    name: "a public database reveals each of a credential's secrets",
    shown: replicated,
    credentials: [
      credential({
        secrets: [
          { name: "ORDERS_URL", holds: "url" },
          { name: "ORDERS_PUBLIC_URL", holds: "public_url" },
        ],
      }),
      reporting,
    ],
    expand: "orders",
    reveals: ["Reveal url of orders", "Reveal public url of orders"],
    held: ["postgres://ORDERS_URL", "postgres://ORDERS_PUBLIC_URL"],
    connect: "use a credential's public URL",
  },
  {
    name: "a private database says only listing workloads reach it",
    shown: () => database({ public: false }),
    credentials: [credential(), reporting],
    expand: "reporting",
    reveals: ["Reveal url of reporting"],
    held: ["Username", "reporting", "postgres://LAZYCLOUD_DB_ORDERS__REPORTING_URL"],
    connect: "Only workloads that list it can connect",
  },
])("$name", async ({ shown, credentials, expand, reveals, held, connect }) => {
  serve(options(), undefined, shown(), credentials);
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  const list = await screen.findByRole("list", { name: "Credentials" });
  expect(list).toHaveTextContent(/orders.*Admin.*ready/);
  expect(list).toHaveTextContent(/reporting.*Read-only.*ready/);
  expect(Boolean(screen.queryByRole("button", { name: "Copy URL of orders" }))).toBe(
    shown().public === true,
  );
  fireEvent.click(screen.getByRole("button", { name: new RegExp(`^${expand}`) }));
  for (const label of reveals) {
    await act(async () => fireEvent.click(screen.getByRole("button", { name: label })));
  }
  const secrets = screen.getByRole("list", { name: `Connection details of ${expand}` });
  for (const line of held) await waitFor(() => expect(secrets).toHaveTextContent(line));
  expect(screen.queryByText("orders.db.example.test", { exact: false })).not.toBeInTheDocument();

  fireEvent.mouseDown(screen.getByRole("tab", { name: "Connect" }));
  const panel = screen.getByRole("tabpanel", { name: "Connect" });
  expect(panel).toHaveTextContent("databases=[orders]");
  expect(panel).toHaveTextContent("psycopg.connect(orders.url)");
  expect(panel).toHaveTextContent(connect);
});

it("rotating a credential says which workloads restarted", async () => {
  const { writes } = serve(
    options(),
    () =>
      Response.json({
        credential: reporting,
        restarted_workloads: [{ app: "shop", kind: "function", name: "nightly_report" }],
      }),
    database(),
    [credential(), reporting],
  );
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  fireEvent.click(await screen.findByRole("button", { name: "Rotate credential reporting" }));
  expect(screen.getByText(/old one stops signing in now/)).toBeVisible();
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Rotate credential" })));

  expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
    `POST ${databasePath}/credentials/reporting/rotate`,
  ]);
  const restarted = await screen.findByRole("list", { name: "Restarted workloads" });
  expect(restarted).toHaveTextContent("nightly_report");
});

it("only a credential other than the default can be deleted, and a refusal says why", async () => {
  const refusal = "reporting is in use by shop/nightly_report";
  const { writes } = serve(
    options(),
    () => Response.json({ code: "conflict", message: refusal }, { status: 409 }),
    database(),
    [credential(), reporting],
  );
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  await screen.findByRole("list", { name: "Credentials" });
  expect(screen.queryByRole("group", { name: "Delete credential orders" })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Delete credential reporting" }));
  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Confirm: Delete credential reporting" })),
  );

  expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
    `DELETE ${databasePath}/credentials/reporting`,
  ]);
  expect(await screen.findByText(refusal)).toBeVisible();
});

it.each([
  {
    name: "turns high availability on",
    shown: () => database({ public: false }),
    action: "Turn on",
    body: { high_availability: true },
  },
  {
    name: "opens a public address",
    shown: () => database({ public: false }),
    action: "Make public",
    body: { public: true },
  },
  {
    name: "turns high availability off",
    shown: replicated,
    action: "Turn off",
    body: { high_availability: false },
  },
  {
    name: "closes the public address",
    shown: replicated,
    action: "Make private",
    body: { public: false },
  },
])("a database page $name once confirmed", async ({ shown, action, body }) => {
  const { writes } = serve(options(), () => Response.json(shown()), shown());
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  fireEvent.click(await screen.findByRole("button", { name: action }));
  expect(writes).toEqual([]);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: action })));

  expect(writes.map((request) => [request.method, request.url.pathname, request.body])).toEqual([
    ["PATCH", databasePath, body],
  ]);
});

it.each([
  {
    name: "grows by hand and sends only the new size",
    volume: { size_gib: 20, target_gib: 20 },
    shows: /^20 GiB$/,
    change: () => {
      fireEvent.change(screen.getByLabelText(/Disk size/), { target: { value: "40" } });
    },
    sent: [{ volume_gib: 40 }],
  },
  {
    name: "turns auto growth on with the limit it is given",
    volume: { size_gib: 20, target_gib: 20 },
    shows: /^20 GiB$/,
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
      fireEvent.change(screen.getByLabelText(/Grow up to/), { target: { value: "100" } });
    },
    sent: [{ volume_auto_grow: true, volume_auto_grow_limit_gib: 100 }],
  },
  {
    name: "shows what is used and its limit, and turns auto growth off",
    volume: { size_gib: 20, target_gib: 20, used_bytes: 6.2 * gib, auto_grow_limit_gib: 100 },
    shows: /6\.2 of 20 GiB used.*100 GiB/,
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
    },
    sent: [{ volume_auto_grow: false }],
  },
  {
    name: "refuses a limit below the disk size",
    volume: { size_gib: 20, target_gib: 20 },
    shows: /^20 GiB$/,
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
      fireEvent.change(screen.getByLabelText(/Grow up to/), { target: { value: "19" } });
    },
    sent: [],
  },
  {
    name: "sends nothing while nothing changed",
    volume: { size_gib: 20, target_gib: 40 },
    shows: /20 GiB, growing to 40 GiB/,
    change: () => {},
    sent: [],
  },
])("a database's disk $name", async ({ volume, shows, change, sent }) => {
  const shown = database({ volume });
  const { writes } = serve(options(), () => Response.json(shown), shown);
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  const configure = await screen.findByRole("button", { name: "Configure" });
  await waitFor(() => expect(configure).toBeEnabled());
  expect(screen.getByText(shows)).toBeVisible();
  fireEvent.click(configure);
  change();
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Save" })));

  expect(writes.map((request) => request.body)).toEqual(sent);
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

function renderDatabases(path: string) {
  return renderWorkspaceRoutes(path, {
    "/databases/": DatabasesRoute,
    "/databases/$databaseId": DatabaseRoute,
    "/secrets/": SecretsRoute,
    "/storage/": StorageRoute,
    "/storage/databases/$databaseId": StorageDatabaseRoute,
  });
}
