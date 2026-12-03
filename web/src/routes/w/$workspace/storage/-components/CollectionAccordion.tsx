import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { PanelError } from "@/components/shared/PanelError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { Skeleton } from "@/components/ui/skeleton";
import { displayValue } from "@/lib/format";
import {
  mapsQueryOptions,
  queuesQueryOptions,
  type CollectionKind,
} from "@/lib/queries/collections";

import { MapInspector, QueueInspector } from "./CollectionInspectors";
import { CollectionValueForm } from "./CollectionValueForm";

type CollectionRowData = { name: string; amount: number };

export function CollectionAccordion({
  kind,
  workspace,
  creating,
  onCreatingChange,
}: {
  kind: CollectionKind;
  workspace: string;
  creating: boolean;
  onCreatingChange: (open: boolean) => void;
}) {
  const queues = useQuery({ ...queuesQueryOptions(workspace), enabled: kind === "queues" });
  const maps = useQuery({ ...mapsQueryOptions(workspace), enabled: kind === "maps" });
  const query = kind === "queues" ? queues : maps;
  const rows: CollectionRowData[] =
    kind === "queues"
      ? (queues.data ?? []).map((queue) => ({ name: queue.name, amount: queue.size }))
      : (maps.data ?? []).map((map) => ({ name: map.name, amount: map.count }));
  const [openId, setOpenId] = useState<string | null>(null);
  const title = kind === "queues" ? "Queues" : "Maps";
  const singular = kind === "queues" ? "queue" : "map";

  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      <section
        aria-label={`${title} collection`}
        data-collection-scroll=""
        className="min-h-[24rem] flex-1 overflow-visible lg:min-h-0 lg:overflow-y-auto"
      >
        <div className="flex min-h-11 items-center gap-2 border-b border-border px-3 py-2">
          <h2 className="text-sm font-medium">{title}</h2>
          <span className="font-mono text-xs text-muted-foreground">{rows.length}</span>
        </div>
        {creating ? (
          <div className="p-4">
            <CollectionValueForm
              workspace={workspace}
              kind={kind}
              onCancel={() => onCreatingChange(false)}
              onDone={(name) => {
                setOpenId(name);
                onCreatingChange(false);
              }}
            />
          </div>
        ) : null}
        {query.isPending ? (
          <CollectionSkeleton />
        ) : query.isError && !query.data ? (
          <PanelError message={query.error.message} />
        ) : rows.length === 0 ? (
          <PanelEmpty
            message={`No ${kind}`}
            detail={`Create a ${singular} here or from your code.`}
            className="p-8"
          />
        ) : (
          <div className="divide-y divide-border/70">
            {rows.map((row) => {
              const open = openId === row.name;
              const name = row.name;
              return (
                <div key={row.name}>
                  <CollectionRow
                    kind={kind}
                    row={row}
                    open={open}
                    onToggle={(element) => {
                      setOpenId(open ? null : row.name);
                      if (!open) {
                        requestAnimationFrame(() => {
                          requestAnimationFrame(() => element.scrollIntoView({ block: "nearest" }));
                        });
                      }
                    }}
                  />
                  {open ? (
                    <div
                      role="region"
                      aria-label={`${name} ${singular} inspector`}
                      className="border-t border-border bg-background/35"
                    >
                      {kind === "queues" ? (
                        <QueueInspector workspace={workspace} name={name} />
                      ) : (
                        <MapInspector workspace={workspace} name={name} />
                      )}
                    </div>
                  ) : null}
                </div>
              );
            })}
          </div>
        )}
      </section>
    </ContentTransition>
  );
}

function CollectionRow({
  kind,
  row,
  open,
  onToggle,
}: {
  kind: CollectionKind;
  row: CollectionRowData;
  open: boolean;
  onToggle: (element: HTMLElement) => void;
}) {
  const { name, amount } = row;
  const singularUnit = kind === "queues" ? "message" : "key";
  const unit = amount === 1 ? singularUnit : `${singularUnit}s`;

  return (
    <button
      type="button"
      aria-expanded={open}
      data-selected={open}
      className="interactive-row group flex w-full min-w-0 items-center gap-3 px-3 py-3 text-left"
      onClick={(event) => onToggle(event.currentTarget.parentElement ?? event.currentTarget)}
    >
      <DisclosureChevron open={open} className="interactive-row-indicator" />
      <span className="font-mono min-w-0 flex-1 truncate text-sm font-medium text-foreground">
        {name}
      </span>
      <span className="shrink-0 text-right">
        <span className="readout block text-sm text-foreground">{displayValue(amount)}</span>
        <span className="block text-2xs text-muted-foreground">{unit}</span>
      </span>
    </button>
  );
}

function CollectionSkeleton() {
  return (
    <div aria-hidden="true" className="divide-y divide-border/60">
      {Array.from({ length: 5 }, (_, index) => (
        <div key={index} className="flex items-center gap-3 px-3 py-3">
          <Skeleton className="size-3.5" />
          <Skeleton className="h-4 flex-1" />
          <Skeleton className="h-7 w-10" />
        </div>
      ))}
    </div>
  );
}
