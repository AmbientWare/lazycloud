import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { stubScrollIntoView } from "@/test/scroll-into-view";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { CollectionAccordion } from "./CollectionAccordion";
import { MapInspector } from "./CollectionInspectors";

const mapName = "audit-k-ui-m";
const mapInfo = { name: mapName, count: 2, size_bytes: 22, expiring_count: 0 };

function serveMap(gone: Set<string>) {
  const reads: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>().mockImplementation(async (input) => {
      const request = input as Request;
      const path = decodeURIComponent(new URL(request.url).pathname);
      const key = /\/entries\/(.+)$/.exec(path)?.[1];
      if (request.method === "DELETE") {
        gone.add(key ?? mapName);
        return Response.json({});
      }
      reads.push(path);
      if (key !== undefined) {
        return gone.has(key)
          ? Response.json({ code: "not_found", message: "not found" }, { status: 404 })
          : Response.json({
              key,
              value: btoa('{"value":1}'),
              revision: "1",
              updated_at: "2026-12-11T06:29:00Z",
            });
      }
      if (path.endsWith("/keys")) {
        return Response.json({ keys: ["status", "temp"].filter((name) => !gone.has(name)) });
      }
      if (path.endsWith("/maps"))
        return Response.json({ maps: gone.has(mapName) ? [] : [mapInfo] });
      return Response.json(mapInfo);
    }),
  );
  return reads;
}

it("does not read a key again after deleting it", async () => {
  const reads = serveMap(new Set());
  render(<MapInspector workspace="workspace" name={mapName} />, {
    wrapper: queryClientWrapper(),
  });

  fireEvent.click(await screen.findByRole("button", { name: "temp" }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete key" }));
  const before = reads.length;
  await act(async () =>
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete key" })),
  );

  expect(await screen.findByRole("button", { name: "status", pressed: true })).toBeVisible();
  expect(screen.queryByRole("button", { name: "temp" })).not.toBeInTheDocument();
  expect(reads.slice(before).filter((path) => path.endsWith("/entries/temp"))).toEqual([]);
});

it("does not read a map again after deleting it from its open inspector", async () => {
  const reads = serveMap(new Set());
  render(
    <CollectionAccordion
      kind="maps"
      workspace="workspace"
      creating={false}
      onCreatingChange={() => {}}
    />,
    { wrapper: queryClientWrapper() },
  );

  stubScrollIntoView();
  fireEvent.click(await screen.findByRole("button", { name: new RegExp(mapName) }));
  // The opened row scrolls into view two frames later.
  await new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done)));
  await screen.findByRole("button", { name: "Edit value" });
  fireEvent.click(screen.getByRole("button", { name: "Delete map" }));
  const before = reads.length;
  await act(async () =>
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete map" })),
  );

  expect(await screen.findByText("No maps")).toBeVisible();
  expect(reads.slice(before).filter((path) => path.includes(`/maps/${mapName}`))).toEqual([]);
});

it("says a selected key is gone once it expires, and stops reading it", async () => {
  vi.useFakeTimers();
  const gone = new Set<string>();
  const reads = serveMap(gone);
  render(<MapInspector workspace="workspace" name={mapName} />, {
    wrapper: queryClientWrapper(),
  });
  await act(() => vi.advanceTimersByTimeAsync(100));
  expect(screen.getByRole("button", { name: "status", pressed: true })).toBeVisible();

  gone.add("status");
  await act(() => vi.advanceTimersByTimeAsync(2_000));
  expect(screen.getByText("This key is gone")).toBeVisible();
  const before = reads.length;
  await act(() => vi.advanceTimersByTimeAsync(10_000));

  expect(reads.slice(before).filter((path) => path.endsWith("/entries/status"))).toEqual([]);
});

it("keeps the user's draft and original revision when live data changes during an edit", async () => {
  const queryClient = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  queryClient.setQueryData(workspaceQueryKeys.collections.map("workspace", "map"), {
    name: "map",
    count: 1,
    size_bytes: 11,
    expiring_count: 0,
  });
  queryClient.setQueryData([...workspaceQueryKeys.collections.mapKeys("workspace", "map"), ""], {
    pages: [{ data: ["key"], next: "" }],
    pageParams: [""],
  });
  const valueKey = workspaceQueryKeys.collections.mapValue("workspace", "map", "key");
  const entry = { key: "key", updated_at: "2026-09-07T00:00:00Z" };
  queryClient.setQueryData(valueKey, { ...entry, value: btoa('{"value":1}'), revision: "1" });
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>().mockImplementation(async (input) => {
      const request = await (input as Request).json();
      if (request.if_revision !== "2") {
        return Response.json(
          { code: "conflict", message: "Map key changed. Reload before saving." },
          { status: 409 },
        );
      }
      return Response.json({ revision: "3" });
    }),
  );
  render(<MapInspector workspace="workspace" name="map" />, {
    wrapper: queryClientWrapper(queryClient),
  });
  fireEvent.click(screen.getByRole("button", { name: "Edit value" }));
  fireEvent.change(screen.getByLabelText("Value (JSON)"), { target: { value: '{"value":2}' } });
  act(() =>
    queryClient.setQueryData(valueKey, { ...entry, value: btoa('{"value":3}'), revision: "2" }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Save value" }));
  await screen.findByRole("alert");
  expect(screen.getByRole("alert")).toHaveTextContent("Map key changed");
  expect(screen.getByLabelText("Value (JSON)")).toHaveValue('{"value":2}');
  expect(screen.getByRole("button", { name: "Discard draft and reload" })).toBeEnabled();
});
