import { responseApiError } from "@/lib/api/client";
import { readLines } from "@/lib/api/lines";

export type ServerSentEvent = {
  id: string;
  event: string;
  data: string;
};

export async function streamServerSentEvents(
  url: string,
  {
    signal,
    lastEventId,
    onOpen,
    onEvent,
  }: {
    signal: AbortSignal;
    lastEventId?: string;
    onOpen?: () => void;
    onEvent: (event: ServerSentEvent) => void;
  },
): Promise<void> {
  const headers = new Headers({ Accept: "text/event-stream" });
  if (lastEventId) headers.set("Last-Event-ID", lastEventId);

  const response = await fetch(url, { headers, signal, credentials: "same-origin" });
  if (!response.ok || !response.body) {
    const body = await response.text().catch(() => "");
    throw responseApiError(response, body);
  }
  const mediaType = response.headers.get("Content-Type")?.split(";", 1)[0]?.trim().toLowerCase();
  if (mediaType !== "text/event-stream") {
    await response.body.cancel().catch(() => undefined);
    throw new Error(
      `Expected text/event-stream response, received ${mediaType || "no content type"}`,
    );
  }
  onOpen?.();

  let current: ServerSentEvent = { id: "", event: "message", data: "" };

  const dispatch = () => {
    if (current.data) onEvent({ ...current, data: current.data.replace(/\n$/, "") });
    current = { id: current.id, event: "message", data: "" };
  };

  const consumeLine = (line: string) => {
    if (line === "") {
      dispatch();
      return;
    }
    if (line.startsWith(":")) return;
    const colon = line.indexOf(":");
    const field = colon === -1 ? line : line.slice(0, colon);
    let value = colon === -1 ? "" : line.slice(colon + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    if (field === "id") current.id = value;
    else if (field === "event") current.event = value;
    else if (field === "data") current.data += `${value}\n`;
  };

  await readLines(response.body, consumeLine);
  dispatch();
}
