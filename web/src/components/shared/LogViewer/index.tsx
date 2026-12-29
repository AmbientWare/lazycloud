import { useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Download, Search } from "lucide-react";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { CopyButton } from "@/components/shared/CopyButton";
import { PanelErrorBoundary } from "@/components/shared/ErrorBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useReconnectingStream, type EventStreamStatus } from "@/hooks/useEventStream";
import { followLogs, type LogLine, type LogSource } from "@/lib/api/logs";
import { downloadBlob } from "@/lib/files";
import { formatTimestamp } from "@/lib/format";
import { logHistoryQueryOptions } from "@/lib/queries/logs";
import { cn } from "@/lib/utils";

const MAX_RENDERED_LINES = 1_000;
const MAX_LIVE_LINES = 2_000;

type LogViewerProps = {
  workspace: string;
  source: LogSource;
  renderContainer?: (containerId: string) => ReactNode;
  className?: string;
};

export function LogViewer(props: LogViewerProps) {
  return (
    <PanelErrorBoundary
      key={JSON.stringify([props.workspace, props.source])}
      title="Logs could not be displayed"
    >
      <Viewer {...props} />
    </PanelErrorBoundary>
  );
}

function Viewer({ workspace, source, renderContainer, className }: LogViewerProps) {
  const [follow, setFollow] = useState(true);
  const [filter, setFilter] = useState("");
  const [stderrOnly, setStderrOnly] = useState(false);
  const [liveLines, setLiveLines] = useState<LogLine[]>([]);
  const scrollRef = useRef<HTMLDivElement | null>(null);

  const history = useQuery(logHistoryQueryOptions(workspace, source));
  const historyEnd = history.data?.at(-1)?.id ?? 0;

  const streamKey = follow && history.isSuccess ? `${workspace}/${JSON.stringify(source)}` : null;
  const streamStatus = useReconnectingStream(streamKey, ({ signal, cursor, onOpen }) => {
    if ("request" in source) return Promise.resolve("done" as const);
    const after = cursor.value ? Number(cursor.value) : historyEnd;
    return followLogs(workspace, source, after, {
      signal,
      onOpen,
      onLine: (line) => {
        cursor.value = String(line.id);
        setLiveLines((previous) => {
          if (previous.some((known) => known.id === line.id)) return previous;
          const next = [...previous, line];
          return next.length > MAX_LIVE_LINES ? next.slice(-MAX_LIVE_LINES) : next;
        });
      },
    }).then((outcome) => (outcome === "finished" ? "done" : "reconnect"));
  });

  const lines = useMemo(() => mergeLines(history.data ?? [], liveLines), [history.data, liveLines]);

  const visible = useMemo(() => {
    const needle = filter.trim().toLowerCase();
    return lines
      .filter((line) => !stderrOnly || line.stream === "stderr")
      .filter((line) => !needle || searchText(line).includes(needle))
      .slice(-MAX_RENDERED_LINES);
  }, [filter, stderrOnly, lines]);

  useLayoutEffect(() => {
    const node = scrollRef.current;
    if (follow && node) node.scrollTop = node.scrollHeight;
  }, [follow, visible]);

  return (
    <div className={cn("flex min-h-0 flex-col", className)}>
      <div className="flex h-10 shrink-0 items-center gap-1 border-b border-border bg-card pl-3 pr-1.5">
        <label className="flex h-full min-w-0 flex-1 items-center gap-2">
          <Search className="size-3.5 shrink-0 text-muted-foreground" />
          <span className="sr-only">Filter logs</span>
          <input
            value={filter}
            onChange={(event) => setFilter(event.target.value)}
            placeholder="Filter logs"
            className="h-full min-w-0 flex-1 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
        </label>
        <Button
          variant="ghost"
          size="sm"
          aria-pressed={stderrOnly}
          title="Show only stderr"
          className="font-normal text-muted-foreground aria-pressed:bg-accent aria-pressed:text-foreground"
          onClick={() => setStderrOnly((previous) => !previous)}
        >
          stderr
        </Button>
        {"request" in source || streamStatus === "closed" ? null : (
          <Button
            variant="ghost"
            size="sm"
            title={follow ? "Pause new lines" : "Show new lines as they arrive"}
            className="font-normal text-muted-foreground"
            data-stream-stale={streamStatus === "reconnecting" ? "" : undefined}
            onClick={() => setFollow((previous) => !previous)}
          >
            <span
              className={cn("size-1.5 rounded-full", streamDot(streamStatus))}
              aria-hidden="true"
            />
            {follow ? streamStatusLabel(streamStatus) : "Paused"}
          </Button>
        )}
        <CopyButton
          value={() => formatLines(visible)}
          label="visible logs"
          size="icon-sm"
          disabled={visible.length === 0}
          className="text-muted-foreground"
        />
        <Button
          variant="ghost"
          size="icon-sm"
          disabled={lines.length === 0}
          aria-label="Download loaded logs"
          title="Download loaded logs"
          className="text-muted-foreground"
          onClick={() => downloadLines(lines)}
        >
          <Download />
        </Button>
      </div>
      <div
        ref={scrollRef}
        data-log-scroll=""
        className="min-h-0 flex-1 overflow-auto bg-background/60"
      >
        {history.isPending ? (
          <div className="space-y-1.5 p-2" aria-hidden="true">
            {[80, 60, 90, 45, 70].map((width, index) => (
              <Skeleton key={index} className="h-4" style={{ width: `${width}%` }} />
            ))}
          </div>
        ) : history.isError ? (
          <ApiErrorNotice
            error={history.error}
            title="Logs could not be loaded"
            onRetry={() => void history.refetch()}
            retrying={history.isFetching}
          />
        ) : visible.length === 0 ? (
          <PanelEmpty
            message={lines.length > 0 ? "No loaded lines match" : "No log lines"}
            className="h-32"
          />
        ) : (
          <div className="content-transition font-mono py-2 text-xs leading-5">
            {lines.length > MAX_RENDERED_LINES && !filter ? (
              <p className="px-3 pb-1 text-2xs text-muted-foreground">Latest 1,000 lines</p>
            ) : null}
            <div role="list" aria-label="Log output">
              {visible.map((line, index) => (
                <LogLineRow
                  key={line.id}
                  line={line}
                  container={renderContainer?.(line.container_id)}
                  showDate={index === 0 || dateKey(line) !== dateKey(visible[index - 1])}
                />
              ))}
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function streamStatusLabel(status: EventStreamStatus): string {
  if (status === "open") return "Live";
  if (status === "reconnecting") return "Reconnecting";
  if (status === "error") return "Disconnected";
  return "Connecting";
}

function streamDot(status: EventStreamStatus): string {
  if (status === "open") return "pulse-live bg-positive";
  if (status === "reconnecting" || status === "error") return "bg-warning";
  return "bg-muted-foreground/50";
}

function LogLineRow({
  line,
  container,
  showDate,
}: {
  line: LogLine;
  container: ReactNode;
  showDate: boolean;
}) {
  const showStream = line.stream !== "stdout";
  const stderr = line.stream === "stderr";
  const system = line.stream === "system";

  return (
    <div role="listitem">
      {showDate ? (
        <div className="flex items-center gap-2 px-3 py-1.5 text-2xs text-muted-foreground">
          <span className="shrink-0">{formatTimestamp(line.time, "MMM d, yyyy")}</span>
          <span className="h-px min-w-4 flex-1 bg-border/70" aria-hidden="true" />
        </div>
      ) : null}
      <div
        className={cn(
          "grid items-start gap-2 border-l-2 border-transparent px-3 py-px whitespace-pre-wrap wrap-anywhere transition-colors hover:bg-accent/45",
          container
            ? "grid-cols-[4.5rem_4.5rem_minmax(0,1fr)]"
            : "grid-cols-[4.5rem_minmax(0,1fr)]",
          stderr && "border-destructive bg-destructive/8",
          system && "border-brand/40 bg-brand/5",
        )}
      >
        <time
          dateTime={line.time}
          title={line.time}
          aria-label={`Log timestamp ${line.time}`}
          className="shrink-0 tabular-nums text-muted-foreground"
        >
          {formatTimestamp(line.time, "HH:mm:ss")}
        </time>
        {container}
        <span className="min-w-0">
          {showStream ? (
            <span
              className={cn(
                "mr-2 inline text-2xs font-medium uppercase text-muted-foreground",
                stderr && "text-destructive",
                system && "text-brand",
              )}
            >
              {line.stream}
            </span>
          ) : null}
          <span>{line.data}</span>
        </span>
      </div>
    </div>
  );
}

function dateKey(line: LogLine | undefined): string {
  return line ? formatTimestamp(line.time, "yyyy-MM-dd") : "";
}

function searchText(line: LogLine): string {
  return `${line.time} ${line.container_id} ${line.stream} ${line.data}`.toLowerCase();
}

function mergeLines(history: LogLine[], live: LogLine[]): LogLine[] {
  const byId = new Map<number, LogLine>();
  for (const line of [...history, ...live]) byId.set(line.id, line);
  return [...byId.values()].sort((a, b) => a.id - b.id);
}

function formatLines(lines: LogLine[]): string {
  return lines.map((line) => `${line.time} ${line.stream} ${line.data}`).join("\n");
}

function downloadLines(lines: LogLine[]): void {
  downloadBlob("logs.txt", new Blob([formatLines(lines)], { type: "text/plain;charset=utf-8" }));
}
