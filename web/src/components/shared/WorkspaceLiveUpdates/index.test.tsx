import { openStreamResponse } from "@/test/fetch";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, render } from "@testing-library/react";
import { useQuery, type QueryKey } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import { criticalLiveQueryMeta, workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { WorkspaceLiveUpdatesProvider } from "./index";

const WORKSPACE = "dev";

const openStream = () => openStreamResponse("text/event-stream");

/** A live query nothing but the provider refreshes. */
function Watcher({ queryKey, onFetch }: { queryKey: QueryKey; onFetch: () => void }) {
  useQuery({
    queryKey,
    queryFn: () => {
      onFetch();
      return Promise.resolve(null);
    },
    staleTime: 600_000,
    meta: criticalLiveQueryMeta,
  });
  return null;
}

async function mountProvider(fetchMock: ReturnType<typeof vi.fn>) {
  vi.stubGlobal("fetch", fetchMock);
  const client = testQueryClient({ defaultOptions: { queries: { retry: false } } });
  const summaryFetches = vi.fn();
  const view = render(
    <>
      <Watcher queryKey={workspaceQueryKeys.apps.summaries(WORKSPACE)} onFetch={summaryFetches} />
      <WorkspaceLiveUpdatesProvider workspace={WORKSPACE}>{null}</WorkspaceLiveUpdatesProvider>
    </>,
    { wrapper: queryClientWrapper(client) },
  );
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  return { client, summaryFetches, view };
}

describe("workspace live updates", () => {
  it("follows the workspace's change stream and reloads what it shows after a reset", async () => {
    vi.useFakeTimers();
    const stream = openStream();
    const fetchMock = vi.fn().mockResolvedValue(stream.response);
    const { summaryFetches, view } = await mountProvider(fetchMock);
    expect(fetchMock.mock.calls[0]?.[0]).toBe("/v1/workspaces/dev/changes/stream");

    const baseline = summaryFetches.mock.calls.length;
    stream.write('id: 2\nevent: reset\ndata: {"reason":"behind"}\n\n');
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
    expect(summaryFetches.mock.calls.length).toBeGreaterThan(baseline);

    view.unmount();
  });
});
