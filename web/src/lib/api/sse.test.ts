import { streamResponse } from "@/test/fetch";
import { describe, expect, it, vi } from "vitest";

import { streamServerSentEvents, type ServerSentEvent } from "@/lib/api/sse";

describe("streamServerSentEvents", () => {
  it("parses frames split across network chunks, skipping comments", async () => {
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValue(
          streamResponse([
            ': connected\n\nid: 1\nevent: status\ndata: {"status":"running"}\n\n',
            "id: 7\neve",
            "nt: log\ndata: par",
            "tial line\n\n",
          ]),
        ),
    );

    const events: ServerSentEvent[] = [];
    await streamServerSentEvents("/v1/workspaces/dev/changes/stream", {
      signal: new AbortController().signal,
      onEvent: (event) => events.push(event),
    });

    expect(events).toEqual([
      { id: "1", event: "status", data: '{"status":"running"}' },
      { id: "7", event: "log", data: "partial line" },
    ]);
  });
});
