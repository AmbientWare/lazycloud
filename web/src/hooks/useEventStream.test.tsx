import { streamResponse } from "@/test/fetch";
import { renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { useEventStream } from "@/hooks/useEventStream";
import type { ServerSentEvent } from "@/lib/api/sse";

describe("useEventStream", () => {
  it("resumes after the last delivered event when the server ends the stream", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(streamResponse(['id: 7\nevent: change\ndata: {"seq":7}\n\n']))
      .mockReturnValue(new Promise(() => undefined));
    vi.stubGlobal("fetch", fetchMock);
    vi.useFakeTimers();

    const events: ServerSentEvent[] = [];
    renderHook(() =>
      useEventStream("/v1/workspaces/dev/changes/stream", {
        onEvent: (event) => events.push(event),
      }),
    );
    await vi.waitFor(async () => {
      await vi.advanceTimersToNextTimerAsync();
      expect(fetchMock.mock.calls.length).toBeGreaterThan(1);
    });

    expect(events).toEqual([{ id: "7", event: "change", data: '{"seq":7}' }]);
    const headers = fetchMock.mock.calls[1]?.[1]?.headers as Headers;
    expect(headers.get("Last-Event-ID")).toBe("7");
  });

  it.each([
    ["fail to connect", () => Promise.reject(new Error("offline"))],
    ["close before any event", () => Promise.resolve(streamResponse([]))],
    ["answer 503", () => Promise.resolve(new Response("unavailable", { status: 503 }))],
  ])("waits longer before each retry while connections %s", async (_, answer) => {
    const attempts: number[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => {
        attempts.push(Date.now());
        return answer();
      }),
    );
    vi.useFakeTimers();
    vi.spyOn(Math, "random").mockReturnValue(0.5);

    renderHook(() =>
      useEventStream("/v1/workspaces/dev/changes/stream", { onEvent: () => undefined }),
    );
    await vi.waitFor(async () => {
      await vi.advanceTimersToNextTimerAsync();
      expect(attempts.length).toBeGreaterThanOrEqual(4);
    });

    const waits = attempts.slice(1, 4).map((time, index) => time - attempts[index]!);
    expect(waits[0]).toBeGreaterThan(0);
    expect(waits[1]).toBeGreaterThan(waits[0]!);
    expect(waits[2]).toBeGreaterThan(waits[1]!);
  });
});
