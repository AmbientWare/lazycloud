import { apiError } from "@/test/fetch";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { MapInspector } from "./CollectionInspectors";

it("deletes only the selected key, once the dialog is confirmed", async () => {
  const keys = new Set(["status", "temp"]);
  const deletes: string[] = [];
  vi.stubGlobal("fetch", async (request: Request) => {
    const path = new URL(request.url).pathname;
    const key = /\/entries\/(.+)$/.exec(path)?.[1];
    if (request.method === "DELETE") {
      deletes.push(path);
      keys.delete(key!);
      return Response.json({});
    }
    if (path.endsWith("/keys")) return Response.json({ keys: [...keys] });
    if (key === undefined) {
      return Response.json({ name: "map", count: 2, size_bytes: 22, expiring_count: 0 });
    }
    return Response.json({
      key,
      value: btoa('{"value":1}'),
      revision: "1",
      updated_at: "2026-12-11T06:29:00Z",
    });
  });
  render(<MapInspector workspace="workspace" name="map" />, { wrapper: queryClientWrapper() });

  fireEvent.click(await screen.findByRole("button", { name: "temp" }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete key" }));
  const dialog = screen.getByRole("dialog");
  expect(dialog).toHaveTextContent("temp");
  expect(deletes).toEqual([]);
  fireEvent.click(within(dialog).getByRole("button", { name: "Delete key" }));

  expect(await screen.findByRole("button", { name: "status", pressed: true })).toBeVisible();
  expect(screen.queryByRole("button", { name: "temp" })).not.toBeInTheDocument();
  expect(deletes).toEqual(["/v1/workspaces/workspace/maps/map/entries/temp"]);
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
        return apiError(409, "conflict", "Map key changed. Reload before saving.");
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
