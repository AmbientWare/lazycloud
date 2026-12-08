import { deferred } from "@/test/deferred";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";

import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { SecretList } from "./SecretList";

const secret = {
  name: "API_KEY",
  created_at: "2026-09-07T00:00:00Z",
  updated_at: "2026-09-07T00:00:00Z",
  used_by: [],
};

beforeEach(() => {
  vi.useFakeTimers();
});

const revealed = (value: string) =>
  Response.json({
    name: secret.name,
    value,
    created_at: secret.created_at,
    updated_at: secret.updated_at,
  });

it("keeps a pending reveal masked during deletion and allows a fresh reveal after it fails", async () => {
  const reveal = deferred<Response>();
  let response = reveal.promise;
  vi.stubGlobal("fetch", () => response);
  const client = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(workspaceQueryKeys.storage.secrets("workspace"), [secret]);
  render(<SecretList workspace="workspace" creating={false} onCreatingChange={() => {}} />, {
    wrapper: queryClientWrapper(client),
  });

  fireEvent.click(screen.getByRole("button", { name: "Reveal secret API_KEY" }));
  fireEvent.click(screen.getByRole("button", { name: "Delete secret API_KEY" }));
  await act(async () => {
    reveal.resolve(revealed("test-only-old-value"));
  });
  expect(screen.queryByText("test-only-old-value")).not.toBeInTheDocument();

  const deletion = deferred<Response>();
  response = deletion.promise;
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm: Delete secret API_KEY" }));
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(screen.getByRole("button", { name: "Reveal secret API_KEY" })).toBeDisabled();
  await act(async () => {
    deletion.resolve(
      Response.json({ code: "unavailable", message: "Deletion failed" }, { status: 503 }),
    );
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(screen.getByText("Deletion failed")).toBeVisible();
  response = Promise.resolve(revealed("test-only-current-value"));
  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Reveal secret API_KEY" })),
  );
  expect(screen.getByText("test-only-current-value")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Hide secret API_KEY" }));
  expect(screen.queryByText("test-only-current-value")).not.toBeInTheDocument();
});

it("clears revealed values on rotation and ignores responses for the previous version", async () => {
  let response = Promise.resolve(revealed("test-only-old-value"));
  vi.stubGlobal("fetch", () => response);
  const client = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  const queryKey = workspaceQueryKeys.storage.secrets("workspace");
  client.setQueryData(queryKey, [secret]);
  render(<SecretList workspace="workspace" creating={false} onCreatingChange={() => {}} />, {
    wrapper: queryClientWrapper(client),
  });

  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Reveal secret API_KEY" })),
  );
  expect(screen.getByText("test-only-old-value")).toBeVisible();
  await act(async () => {
    client.setQueryData(queryKey, [{ ...secret, updated_at: "2026-09-07T00:01:00Z" }]);
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(screen.queryByText("test-only-old-value")).not.toBeInTheDocument();

  const reveal = deferred<Response>();
  response = reveal.promise;
  fireEvent.click(screen.getByRole("button", { name: "Reveal secret API_KEY" }));
  await act(async () => {
    client.setQueryData(queryKey, [{ ...secret, updated_at: "2026-09-07T00:02:00Z" }]);
    await vi.advanceTimersByTimeAsync(1);
  });
  await act(async () => {
    reveal.resolve(revealed("test-only-stale-value"));
  });
  expect(screen.queryByText("test-only-stale-value")).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Reveal secret API_KEY" })).toBeEnabled();
});

it("offers reveal on database secrets but not rotate or delete", async () => {
  vi.stubGlobal("fetch", () => Promise.resolve(revealed("test-only-database-url")));
  const client = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(workspaceQueryKeys.storage.secrets("workspace"), [
    secret,
    { ...secret, name: "LAZYCLOUD_DB_ORDERS_URL" },
  ]);
  render(<SecretList workspace="workspace" creating={false} onCreatingChange={() => {}} />, {
    wrapper: queryClientWrapper(client),
  });

  const kept = screen.getByRole("listitem", { name: "Secret LAZYCLOUD_DB_ORDERS_URL" });
  expect(within(kept).queryByRole("button", { name: /Rotate|Delete/ })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Rotate secret API_KEY" })).toBeVisible();
  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Reveal secret LAZYCLOUD_DB_ORDERS_URL" })),
  );
  expect(within(kept).getByText("test-only-database-url")).toBeVisible();
});
