import { readLines } from "@/lib/api/lines";

export function readNdjson<T>(
  body: ReadableStream<Uint8Array>,
  onItem: (item: T) => void,
  options?: { idleMs?: number },
): Promise<void> {
  return readLines(
    body,
    (line) => {
      if (line.trim() !== "") onItem(JSON.parse(line) as T);
    },
    options,
  );
}
