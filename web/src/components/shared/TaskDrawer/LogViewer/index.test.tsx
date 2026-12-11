import { openStreamResponse } from "@/test/fetch";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { LogViewer } from "./index";

function line(id: number, data: string): string {
  return `${JSON.stringify({ id, task_id: "task-1", attempt: 1, stream: "stdout", time: "2026-09-07T00:00:01Z", data })}\n`;
}

const openBody = () => openStreamResponse("application/x-ndjson");

type Route = (url: URL) => Response | Promise<Response>;

function stubApi(routes: { follow: Route; task?: Route; history?: string }) {
  const fetchMock = vi.fn(async (input: Request) => {
    const url = new URL(input.url);
    if (url.pathname.endsWith("/logs")) {
      return url.searchParams.get("follow") === "true"
        ? routes.follow(url)
        : new Response(routes.history ?? "", {
            headers: { "Content-Type": "application/x-ndjson" },
          });
    }
    return routes.task?.(url) ?? Response.json({}, { status: 404 });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function mount() {
  const client = testQueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<LogViewer workspace="dev" source={{ task: "task-1" }} />, {
    wrapper: queryClientWrapper(client),
  });
}

const followCalls = (fetchMock: ReturnType<typeof stubApi>) =>
  fetchMock.mock.calls
    .map(([request]) => new URL(request.url))
    .filter((url) => url.searchParams.get("follow") === "true");

async function advanceUntil(reached: () => boolean) {
  for (let step = 0; step < 100 && !reached(); step += 1) {
    await vi.advanceTimersToNextTimerAsync();
  }
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("log viewer", () => {
  it("shows a line's time on this machine's clock, as the charts beside it do", async () => {
    vi.stubEnv("TZ", "America/New_York");
    stubApi({ follow: () => openBody().response, history: line(1, "hello") });
    mount();

    expect(await screen.findByText("hello")).toBeVisible();
    expect(screen.getByLabelText("Log timestamp 2026-09-07T00:00:01Z")).toHaveTextContent(
      "20:00:01",
    );
    expect(screen.getByText("Sep 6, 2026")).toBeVisible();
  });

  it("resumes after a server restart and stops once the task has finished", async () => {
    vi.useFakeTimers();
    const bodies = [openBody(), openBody()];
    let status = "running";
    const fetchMock = stubApi({
      follow: () => bodies[followCalls(fetchMock).length - 1].response,
      task: () => Response.json({ id: "task-1", status }),
    });
    mount();
    await act(async () => vi.advanceTimersByTimeAsync(50));

    await act(async () => {
      bodies[0].write(line(5, "before the restart"));
      bodies[0].close();
      await advanceUntil(() => followCalls(fetchMock).length === 2);
    });
    expect(followCalls(fetchMock).map((url) => url.searchParams.get("after"))).toEqual([null, "5"]);

    status = "succeeded";
    await act(async () => {
      bodies[1].write(line(6, "after the restart"));
      bodies[1].close();
      await advanceUntil(() => screen.queryByText("Closed") !== null);
      await vi.runOnlyPendingTimersAsync();
    });
    expect(followCalls(fetchMock)).toHaveLength(2);
    expect(screen.getByText("after the restart")).toBeVisible();
    expect(screen.getByText("Closed")).toBeVisible();
  });
});
