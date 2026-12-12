import { beforeEach, vi, type Mock } from "vitest";

export function apiError(status: number, code: string, message: string): Response {
  return Response.json({ code, message }, { status });
}

export function streamResponse(chunks: string[]): Response {
  const encoder = new TextEncoder();
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(encoder.encode(chunk));
      controller.close();
    },
  });
  return new Response(body, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  });
}

export function openStreamResponse(contentType: string) {
  const encoder = new TextEncoder();
  let sink: ReadableStreamDefaultController<Uint8Array> | undefined;
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      sink = controller;
    },
  });
  return {
    response: new Response(body, { status: 200, headers: { "Content-Type": contentType } }),
    write: (text: string) => sink?.enqueue(encoder.encode(text)),
    close: () => sink?.close(),
  };
}

export function stubFetch(): Mock<typeof fetch> {
  const fetchMock = vi.fn<typeof fetch>();
  beforeEach(() => {
    fetchMock.mockReset();
    vi.stubGlobal("fetch", fetchMock);
  });
  return fetchMock;
}
