import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { apiError, openStreamResponse, stubFetch } from "@/test/fetch";
import { queryClientWrapper } from "@/test/query-client";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Route as DatabaseRoute } from "../$databaseId";
import { Route as DatabasesRoute } from "../index";
import { DeleteDatabaseDialog } from "./DatabaseDialogs";

const fetchMock = stubFetch();

const gib = 1024 ** 3;

const databaseId = "11111111-1111-4111-8111-111111111111";
const databasePath = `/v1/workspaces/dev/databases/${databaseId}`;

function options(overrides: Partial<Schemas["DatabaseOptions"]> = {}): Schemas["DatabaseOptions"] {
  return {
    available: true,
    sizes: [
      {
        name: "nano",
        cpu_millis: 125,
        memory_bytes: gib / 2,
        monthly_nanos: 7_000_000_000,
        high_availability_monthly_nanos: 9_000_000_000,
      },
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
    default_size: "small",
    engines: [
      { engine: "postgres", major_version: 17, port: 5432 },
      { engine: "valkey", major_version: 8, port: 6379 },
    ],
    disk: {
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
    disk: { size_gib: 20, target_gib: 20 },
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
      return apiError(
        400,
        "invalid_request",
        "invalid request: Invalid format for parameter database",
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
    return Response.json({ databases: [], backups: [] });
  });
  return { reads, writes };
}

async function createWith(fill: () => void | Promise<void>) {
  await renderDatabases("/w/dev/databases");
  fireEvent.click(await screen.findByRole("button", { name: "New database" }));
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "orders" } });
  await fill();
  fireEvent.click(screen.getByRole("button", { name: "Create database" }));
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
      disk_gib: 25,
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
      disk_gib: 25,
      high_availability: true,
      public: true,
    },
  },
])("creates $name and opens it", async ({ fill, body }) => {
  const { writes } = serve(options(), () => Response.json(database(), { status: 201 }));

  await createWith(fill);

  await waitFor(() => expect(writes.map((request) => request.body)).toEqual([body]));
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

it("a database page reads, follows and changes the database by its id", async () => {
  const { reads, writes } = serve(options(), () => Response.json(database()));
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  expect(await screen.findByRole("heading", { name: "orders" })).toBeVisible();
  await waitFor(() => expect(reads).toContain(`${databasePath}/logs`));

  fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  expect(screen.getByRole("dialog", { name: "Stop orders?" })).toBeVisible();
  expect(writes).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: "Stop database" }));
  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Backups" }));
  fireEvent.click(await screen.findByRole("button", { name: "Back up now" }));

  await waitFor(() =>
    expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
      `POST ${databasePath}/stop`,
      `POST ${databasePath}/backups`,
    ]),
  );
});

it("a database page says why its upgrade did not happen", async () => {
  serve(options(), undefined, database({ upgrade_failure: "its data was not converted" }));
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  expect(await screen.findByText("its data was not converted")).toBeVisible();
});

it("a credential's secret stays masked until it is revealed", async () => {
  serve(options(), undefined, database(), [reporting]);
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  fireEvent.click(await screen.findByRole("button", { name: /^reporting/ }));
  const details = screen.getByRole("list", { name: "Connection details of reporting" });
  expect(details).not.toHaveTextContent("postgres://");
  fireEvent.click(screen.getByRole("button", { name: "Reveal url of reporting" }));

  await waitFor(() =>
    expect(details).toHaveTextContent("postgres://LAZYCLOUD_DB_ORDERS__REPORTING_URL"),
  );
});

it("rotates a credential once confirmed and says which workloads restarted", async () => {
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
  expect(writes).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: "Rotate credential" }));

  const restarted = await screen.findByRole("list", { name: "Restarted workloads" });
  expect(restarted).toHaveTextContent("nightly_report");
  await waitFor(() =>
    expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
      `POST ${databasePath}/credentials/reporting/rotate`,
    ]),
  );
});

it("only a credential other than the default can be deleted, and a refusal says why", async () => {
  const refusal = "reporting is in use by shop/nightly_report";
  const { writes } = serve(options(), () => apiError(409, "conflict", refusal), database(), [
    credential(),
    reporting,
  ]);
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  await screen.findByRole("list", { name: "Credentials" });
  expect(screen.queryByRole("group", { name: "Delete credential orders" })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Delete credential reporting" }));
  fireEvent.click(screen.getByRole("button", { name: "Confirm: Delete credential reporting" }));

  await waitFor(() =>
    expect(writes.map((request) => `${request.method} ${request.url.pathname}`)).toEqual([
      `DELETE ${databasePath}/credentials/reporting`,
    ]),
  );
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
  {
    name: "upgrades to the newest version offered for its engine",
    shown: () => database({ major_version: 16 }),
    action: "Upgrade",
    body: { major_version: 17 },
  },
])("a database page $name once confirmed", async ({ shown, action, body }) => {
  const { writes } = serve(options(), () => Response.json(shown()), shown());
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  fireEvent.click(await screen.findByRole("button", { name: action }));
  expect(writes).toEqual([]);
  fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: action }));

  await waitFor(() =>
    expect(writes.map((request) => [request.method, request.url.pathname, request.body])).toEqual([
      ["PATCH", databasePath, body],
    ]),
  );
});

it.each([
  {
    name: "grows by hand and sends only the new size",
    disk: { size_gib: 20, target_gib: 20 },
    change: () => {
      fireEvent.change(screen.getByLabelText(/Disk size/), { target: { value: "40" } });
    },
    sent: [{ disk_gib: 40 }],
  },
  {
    name: "turns auto growth on with the limit it is given",
    disk: { size_gib: 20, target_gib: 20 },
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
      fireEvent.change(screen.getByLabelText(/Grow up to/), { target: { value: "100" } });
    },
    sent: [{ disk_auto_grow: true, disk_auto_grow_limit_gib: 100 }],
  },
  {
    name: "turns auto growth off",
    disk: { size_gib: 20, target_gib: 20, auto_grow_limit_gib: 100 },
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
    },
    sent: [{ disk_auto_grow: false }],
  },
  {
    name: "refuses a limit below the disk size",
    disk: { size_gib: 20, target_gib: 20 },
    change: () => {
      fireEvent.click(screen.getByRole("checkbox", { name: /Auto growth/ }));
      fireEvent.change(screen.getByLabelText(/Grow up to/), { target: { value: "19" } });
    },
    sent: [],
  },
  {
    name: "sends nothing while nothing changed",
    disk: { size_gib: 20, target_gib: 40 },
    change: () => {},
    sent: [],
  },
])("a database's disk $name", async ({ disk, change, sent }) => {
  const shown = database({ disk });
  const { writes } = serve(options(), () => Response.json(shown), shown);
  await renderDatabases(`/w/dev/databases/${databaseId}`);

  const configure = await screen.findByRole("button", { name: "Configure" });
  await waitFor(() => expect(configure).toBeEnabled());
  fireEvent.click(configure);
  change();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(writes.map((request) => request.body)).toEqual(sent));
});

it.each([
  { name: "takes a final backup unless told not to", untick: false, finalBackup: "true" },
  { name: "skips the final backup once it is unticked", untick: true, finalBackup: "false" },
  { name: "asks for no backup of a cache", cache: true, untick: false, finalBackup: "false" },
])("deleting a database $name", async ({ untick, finalBackup, cache = false }) => {
  const { writes } = serve(options());
  const target = cache
    ? database({ engine: "valkey", mode: "cache", disk: undefined })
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
  fireEvent.click(screen.getByRole("button", { name: "Delete database" }));

  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0].method).toBe("DELETE");
  expect(writes[0].url.pathname).toBe(databasePath);
  expect(writes[0].url.searchParams.get("final_backup")).toBe(finalBackup);
});

function renderDatabases(path: string) {
  return renderWorkspaceRoutes(path, {
    "/databases/": DatabasesRoute,
    "/databases/$databaseId": DatabaseRoute,
  });
}
