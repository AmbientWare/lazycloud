import { api, notFound, ok, type Schemas } from "@/lib/api/client";
import { readNdjson } from "@/lib/api/ndjson";
import { taskFinished } from "@/lib/queries/tasks";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";

export type LogLine = Schemas["ContainerLogEntry"];

export type LogSource =
  | { workload: WorkloadRef }
  | { task: string }
  | { container: string }
  | { output: string }
  | { request: string }
  | { database: string };

type StreamSource = Exclude<LogSource, { request: string }>;

const LOG_HISTORY_LINES = 200;
const WORKLOAD_HISTORY_LINES = 1000;

const LOG_FOLLOW_IDLE_MS = 30_000;

const REQUEST_LOG_PAGE = 1000;

function openStream(
  workspace: string,
  source: StreamSource,
  query: { after?: number; tail?: number; follow: boolean },
  signal: AbortSignal,
) {
  const options = { parseAs: "stream" as const, signal };
  if ("workload" in source) return openWorkloadStream(workspace, source.workload, query, options);
  return ok(
    "task" in source
      ? api.GET("/v1/workspaces/{workspace}/tasks/{task}/logs", {
          ...options,
          params: { path: { workspace, task: source.task }, query },
        })
      : "output" in source
        ? api.GET("/v1/workspaces/{workspace}/containers/{container}/output", {
            ...options,
            params: {
              path: { workspace, container: source.output },
              query,
            },
          })
        : "database" in source
          ? api.GET("/v1/workspaces/{workspace}/databases/{database}/logs", {
              ...options,
              params: {
                path: { workspace, database: source.database },
                query,
              },
            })
          : api.GET("/v1/workspaces/{workspace}/containers/{container}/logs", {
              ...options,
              params: { path: { workspace, container: source.container }, query },
            }),
  ).then(bodyStream);
}

/** A function's lines belong to its tasks; every other kind prints outside tasks. */
function openWorkloadStream(
  workspace: string,
  { app, kind, name }: WorkloadRef,
  query: { after?: number; tail?: number; follow: boolean },
  options: { parseAs: "stream"; signal: AbortSignal },
) {
  const request = { ...options, params: { path: { workspace, app, kind, name }, query } };
  return ok(
    kind === "function"
      ? api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/logs", request)
      : api.GET("/v1/workspaces/{workspace}/apps/{app}/workloads/{kind}/{name}/output", request),
  ).then(bodyStream);
}

function bodyStream(body: unknown): ReadableStream<Uint8Array> {
  // An empty body sent with Content-Length 0 arrives without a stream.
  return (body as ReadableStream<Uint8Array> | undefined) ?? new Blob().stream();
}

export async function readLogHistory(
  workspace: string,
  source: LogSource,
  signal: AbortSignal,
): Promise<LogLine[]> {
  if ("request" in source) return readRequestLogTail(workspace, source.request, signal);
  const lines: LogLine[] = [];
  const tail = "workload" in source ? WORKLOAD_HISTORY_LINES : LOG_HISTORY_LINES;
  const body = await openStream(workspace, source, { tail, follow: false }, signal);
  await readNdjson<LogLine>(body, (line) => {
    lines.push(line);
    if (lines.length > tail) lines.shift();
  });
  return lines;
}

async function readRequestLogTail(
  workspace: string,
  requestId: string,
  signal: AbortSignal,
): Promise<LogLine[]> {
  let lines: LogLine[] = [];
  let after = 0;
  for (;;) {
    const page = await ok(
      api.GET("/v1/workspaces/{workspace}/requests/{http_request}/logs", {
        params: {
          path: { workspace, http_request: requestId },
          query: { after, limit: REQUEST_LOG_PAGE },
        },
        signal,
      }),
    );
    lines = [...lines, ...page.logs].slice(-LOG_HISTORY_LINES);
    const last = page.logs.at(-1);
    if (!last || page.logs.length < REQUEST_LOG_PAGE) return lines;
    after = last.id;
  }
}

async function sourceFinished(
  workspace: string,
  source: StreamSource,
  signal: AbortSignal,
): Promise<boolean> {
  if ("workload" in source) return false;
  if ("task" in source) {
    const task = await ok(
      api.GET("/v1/workspaces/{workspace}/tasks/{task}", {
        params: { path: { workspace, task: source.task } },
        signal,
      }),
    );
    return taskFinished(task.status);
  }
  if ("database" in source) {
    return ok(
      api.GET("/v1/workspaces/{workspace}/databases/{database}", {
        params: { path: { workspace, database: source.database } },
        signal,
      }),
    ).then(
      () => false,
      (error: unknown) => {
        if (notFound(error)) return true;
        throw error;
      },
    );
  }
  const container = await ok(
    api.GET("/v1/workspaces/{workspace}/containers/{container}", {
      params: {
        path: { workspace, container: "output" in source ? source.output : source.container },
      },
      signal,
    }),
  );
  return container.state === "stopped";
}

export async function followLogs(
  workspace: string,
  source: StreamSource,
  after: number,
  {
    signal,
    onOpen,
    onLine,
  }: { signal: AbortSignal; onOpen: () => void; onLine: (line: LogLine) => void },
): Promise<"finished" | "reconnect"> {
  const body = await openStream(
    workspace,
    source,
    { after: after || undefined, follow: true },
    signal,
  );
  onOpen();
  await readNdjson<LogLine>(body, onLine, { idleMs: LOG_FOLLOW_IDLE_MS });
  return (await sourceFinished(workspace, source, signal)) ? "finished" : "reconnect";
}
