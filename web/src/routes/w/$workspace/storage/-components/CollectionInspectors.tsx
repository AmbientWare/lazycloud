import { useState } from "react";
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import { Fact } from "@/components/shared/Fact";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveNow } from "@/hooks/use-live-now";
import type { Schemas } from "@/lib/api/client";
import { countLabel, exactTime, formatBytes, formatDuration } from "@/lib/format";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import {
  mapKeysQueryOptions,
  mapQueryOptions,
  mapValueQueryOptions,
  queueHeadQueryOptions,
  queueQueryOptions,
  deleteMapKey,
  forgetMapKey,
  popQueueMessage,
  refreshCollection,
} from "@/lib/queries/collections";

import { EncodedValuePreview } from "./EncodedValuePreview";
import { CollectionValueForm, editableJson } from "./CollectionValueForm";
import { ConfirmCollectionAction, DeleteCollection } from "./CollectionActions";

function useDistance(at: string | undefined): string | null {
  const now = useLiveNow(at !== undefined);
  return at === undefined ? null : formatDuration(Math.abs(Date.parse(at) - now));
}

export function QueueInspector({ workspace, name }: { workspace: string; name: string }) {
  const client = useQueryClient();
  const [adding, setAdding] = useState(false);
  const [removed, setRemoved] = useState<string | null>(null);
  const queue = useQuery(queueQueryOptions(workspace, name));
  const head = useQuery(queueHeadQueryOptions(workspace, name));
  const oldest = useDistance(queue.data?.oldest_message_at);
  const error = queue.error ?? head.error;
  const depth = queue.data?.size ?? 0;
  if (error && (!queue.data || !head.data)) return <PanelError message={error.message} />;

  if (queue.isPending || head.isPending) {
    return <InspectorSkeleton />;
  }

  return (
    <div className="content-transition min-w-0 px-4 py-3">
      <InspectorHeader label="Head message" count={depth} singular="message" />
      <ActionError error={error} className="mt-2" />
      <CollectionStats items={[{ label: "Oldest", value: oldest ?? "Empty" }]} />
      <div className="mt-3 min-w-0 border-t border-border/60 pt-3">
        <EncodedValuePreview
          valueBase64={head.data?.message}
          emptyLabel={depth === 0 ? "Queue is empty" : "Message is empty"}
          className="max-h-40"
        />
      </div>
      <div className="mt-4 flex flex-wrap gap-2">
        <Button size="sm" onClick={() => setAdding(true)} disabled={adding}>
          Add message
        </Button>
        <ConfirmCollectionAction
          label="Remove next message"
          disabled={depth === 0}
          description="This consumes the next message without running it. A consumer may take the previewed message before you confirm."
          action={async () => {
            const result = await popQueueMessage(workspace, name);
            setRemoved(result.message ?? "");
            await refreshCollection(client, workspace, "queues", name);
          }}
        />
        <DeleteCollection workspace={workspace} kind="queues" name={name} />
      </div>
      {adding ? (
        <div className="mt-3">
          <CollectionValueForm
            workspace={workspace}
            kind="queues"
            name={name}
            onDone={() => setAdding(false)}
            onCancel={() => setAdding(false)}
          />
        </div>
      ) : null}
      {removed !== null ? (
        <div className="mt-3 rounded-md border border-border p-3" role="status">
          <p className="mb-2 text-xs font-medium">
            {removed ? "Removed message" : "The queue was already empty"}
          </p>
          {removed ? <EncodedValuePreview valueBase64={removed} /> : null}
        </div>
      ) : null}
    </div>
  );
}

export function MapInspector({ workspace, name }: { workspace: string; name: string }) {
  const [prefix, setPrefix] = useState("");
  const [adding, setAdding] = useState(false);
  const map = useQuery(mapQueryOptions(workspace, name));
  const keys = useInfiniteQuery(mapKeysQueryOptions(workspace, name, prefix));
  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const nextExpiry = useDistance(map.data?.next_expiry_at);
  const { items: allKeys, nextCursor: nextKeysCursor } = selectInfiniteList(
    keys.data,
    keys.hasNextPage,
    (key) => key,
  );
  const effectiveSelectedKey = selectedKey ?? allKeys[0] ?? null;
  const error = map.error;
  if (error && !map.data) return <PanelError message={error.message} />;

  if (map.isPending) {
    return <InspectorSkeleton withControl />;
  }

  const keyCount = map.data.count;
  return (
    <div className="content-transition min-w-0 px-4 py-3">
      <InspectorHeader label="Value" count={keyCount} singular="key" />
      <ActionError error={error} className="mt-2" />
      <CollectionStats
        items={[
          { label: "Stored", value: formatBytes(map.data.size_bytes) },
          { label: "Expiring", value: map.data.expiring_count.toLocaleString() },
          { label: "Next expiry", value: nextExpiry ?? "Persistent" },
        ]}
      />
      <div className="mt-4 flex flex-wrap gap-2">
        <Button size="sm" onClick={() => setAdding(true)} disabled={adding}>
          Add key
        </Button>
        <DeleteCollection workspace={workspace} kind="maps" name={name} />
      </div>
      {adding ? (
        <div className="mt-3">
          <CollectionValueForm
            workspace={workspace}
            kind="maps"
            name={name}
            onDone={(_name, key) => {
              setAdding(false);
              setSelectedKey(key);
            }}
            onCancel={() => setAdding(false)}
          />
        </div>
      ) : null}
      <div className="mt-3 grid min-w-0 gap-4 border-t border-border/60 pt-3 sm:grid-cols-[minmax(10rem,1fr)_minmax(0,2fr)]">
        <div className="min-w-0">
          <Input
            aria-label="Filter keys by prefix"
            placeholder="Filter keys by prefix"
            value={prefix}
            onChange={(event) => setPrefix(event.target.value)}
            className="font-mono mb-2"
          />
          <div
            className="max-h-72 overflow-y-auto rounded-md border border-border"
            aria-label="Map keys"
          >
            {allKeys.map((key) => (
              <button
                key={key}
                type="button"
                aria-pressed={key === effectiveSelectedKey}
                onClick={() => setSelectedKey(key)}
                className={`font-mono block w-full truncate px-3 py-2 text-left text-xs hover:bg-muted ${key === effectiveSelectedKey ? "bg-muted font-medium" : ""}`}
              >
                {key}
              </button>
            ))}
            {keys.isPending ? (
              <div className="p-3">
                <PreviewSkeleton />
              </div>
            ) : null}
            {!keys.isPending && !allKeys.length && !keys.hasNextPage ? (
              <PanelEmpty
                message={prefix ? "No matching keys" : "Map is empty"}
                detail={prefix ? undefined : "Add a key to store a value."}
                className="p-3"
              />
            ) : null}
            {keys.isError ? <PanelError message={keys.error.message} /> : null}
            <InfiniteScrollBoundary
              key={prefix}
              nextCursor={nextKeysCursor}
              query={keys}
              resourceLabel="keys"
            />
          </div>
        </div>
        {effectiveSelectedKey !== null ? (
          <MapEntryInspector
            key={effectiveSelectedKey}
            workspace={workspace}
            name={name}
            entryKey={effectiveSelectedKey}
            onEdit={() => setSelectedKey(effectiveSelectedKey)}
            onDeleted={() => setSelectedKey(null)}
          />
        ) : null}
      </div>
    </div>
  );
}

function MapEntryInspector({
  workspace,
  name,
  entryKey,
  onDeleted,
  onEdit,
}: {
  workspace: string;
  name: string;
  entryKey: string;
  onDeleted: () => void;
  onEdit: () => void;
}) {
  const client = useQueryClient();
  const value = useQuery(mapValueQueryOptions(workspace, name, entryKey));
  const [editing, setEditing] = useState<Schemas["MapEntry"] | null>(null);
  if (editing)
    return (
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open) setEditing(null);
        }}
      >
        <DialogContent className="max-h-[90vh] overflow-y-auto" aria-describedby={undefined}>
          <DialogHeader>
            <DialogTitle>Edit value</DialogTitle>
          </DialogHeader>
          <CollectionValueForm
            key={editing.revision}
            workspace={workspace}
            kind="maps"
            name={name}
            entry={editing}
            onCancel={() => setEditing(null)}
            onDone={() => setEditing(null)}
            onReload={setEditing}
          />
        </DialogContent>
      </Dialog>
    );
  if (value.isPending) return <PreviewSkeleton />;
  if (value.isError) return <PanelError message={value.error.message} />;
  const current = value.data;
  if (current === null) {
    return (
      <PanelEmpty
        message="This key is gone"
        detail="It was deleted or it expired."
        className="p-3"
      />
    );
  }
  const editable = editableJson(current) !== null;
  return (
    <div className="content-transition min-w-0">
      <p className="font-mono mb-2 break-all text-xs font-medium">{entryKey}</p>
      <EncodedValuePreview valueBase64={current.value} />
      <p className="mt-2 text-xs text-muted-foreground">
        {current.expires_at ? `Expires ${exactTime(current.expires_at)}` : "No expiry"}
      </p>
      {!editable ? (
        <p className="mt-2 text-xs text-muted-foreground">
          Only JSON values can be edited in the dashboard.
        </p>
      ) : null}
      <div className="mt-3 flex flex-wrap gap-2">
        <Button
          size="sm"
          variant="outline"
          disabled={!editable}
          onClick={() => {
            onEdit();
            setEditing(current);
          }}
        >
          Edit value
        </Button>
        <ConfirmCollectionAction
          label="Delete key"
          description={`Delete key "${entryKey}" from "${name}"? This cannot be undone.`}
          action={async () => {
            await deleteMapKey(workspace, name, entryKey, current.revision);
            onDeleted();
            forgetMapKey(client, workspace, name, entryKey);
            await refreshCollection(client, workspace, "maps", name);
          }}
        />
      </div>
    </div>
  );
}

function InspectorHeader({
  label,
  count,
  singular,
}: {
  label: string;
  count: number;
  singular: string;
}) {
  return (
    <div className="flex min-w-0 items-center justify-between gap-3">
      <p className="micro-label truncate">{label}</p>
      <p className="shrink-0 text-2xs text-muted-foreground">{countLabel(count, singular)}</p>
    </div>
  );
}

function CollectionStats({ items }: { items: Array<{ label: string; value: string }> }) {
  return (
    <dl
      className="mt-3 grid gap-2 rounded-sm bg-muted/45 p-2.5 text-xs text-foreground"
      style={{ gridTemplateColumns: `repeat(${items.length}, minmax(0, 1fr))` }}
    >
      {items.map((item) => (
        <Fact key={item.label} label={item.label} value={item.value} mono />
      ))}
    </dl>
  );
}

function InspectorSkeleton({ withControl = false }: { withControl?: boolean }) {
  return (
    <div aria-hidden="true" className="px-4 py-3">
      <div className="flex items-center justify-between gap-3">
        <Skeleton className="h-3 w-20" />
        <Skeleton className="h-3 w-24" />
      </div>
      <div className="mt-3 border-t border-border/60 pt-3">
        {withControl ? <Skeleton className="mb-3 h-8 w-full sm:w-64" /> : null}
        <PreviewSkeleton />
      </div>
    </div>
  );
}

function PreviewSkeleton() {
  return (
    <div className="space-y-2">
      <Skeleton className="h-3 w-4/5" />
      <Skeleton className="h-3 w-3/5" />
    </div>
  );
}
