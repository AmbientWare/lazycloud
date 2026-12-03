import { Link } from "@tanstack/react-router";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { DiskFailure } from "@/components/shared/DiskFailure";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { formatBytes } from "@/lib/format";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { deleteDisk, disksQueryOptions } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

const STATUS_LABELS: Record<Schemas["DiskStatus"], string> = {
  attached: "In use",
  saving: "Saving",
  detached: "Idle",
};

export function DisksTab({ workspace }: { workspace: string }) {
  const query = useInfiniteQuery(disksQueryOptions(workspace));
  const { items: disks, nextCursor } = selectInfiniteList(query.data, query.hasNextPage);

  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      {query.isPending ? (
        <TitledRowsSkeleton rows={3} />
      ) : query.isError && !query.isFetchNextPageError ? (
        <PanelError message={query.error.message} />
      ) : disks.length === 0 ? (
        <PanelEmpty
          message="No disks"
          detail="A devbox or a pod with disks=[Disk(...)] creates its disks when it first starts."
          className="p-6"
        />
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <Table className="table-fixed text-xs">
            <TableHeader>
              <TableRow>
                <TableHead>Disk</TableHead>
                <TableHead>Used by</TableHead>
                <TableHead className="w-20 text-right">Size</TableHead>
                <TableHead className="w-24 text-right">Stored</TableHead>
                <TableHead className="w-24">Status</TableHead>
                <TableHead className="w-14" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {disks.map((disk) => (
                <DiskRow key={disk.id} workspace={workspace} disk={disk} />
              ))}
            </TableBody>
          </Table>
          <InfiniteScrollBoundary
            nextCursor={nextCursor}
            loading={query.isFetchingNextPage}
            error={query.isFetchNextPageError}
            onLoadMore={() => void query.fetchNextPage()}
            resourceLabel="disks"
          />
        </div>
      )}
    </ContentTransition>
  );
}

function DiskRow({ workspace, disk }: { workspace: string; disk: Schemas["Disk"] }) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteDisk(workspace, disk.name),
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.storage.disks(workspace) }),
  });
  const deletable = disk.status === "detached";

  return (
    <TableRow className="group">
      <TableCell>
        <span className="font-mono block truncate text-sm font-medium text-foreground">
          {disk.name}
        </span>
        <span className="mt-0.5 block text-2xs text-muted-foreground">
          Updated <LiveRelativeTime value={disk.updated_at} />
        </span>
        {disk.failure ? <DiskFailure failure={disk.failure} /> : null}
        <ActionError error={remove.error} className="mt-2" />
      </TableCell>
      <TableCell>
        <DiskWorkload workspace={workspace} holder={disk.holder} />
      </TableCell>
      <TableCell className="font-mono text-right">{formatBytes(disk.size_bytes)}</TableCell>
      <TableCell className="font-mono text-right text-muted-foreground">
        {formatBytes(disk.stored_bytes)}
      </TableCell>
      <TableCell className="text-muted-foreground">{STATUS_LABELS[disk.status]}</TableCell>
      <TableCell
        className="text-right"
        title={deletable ? undefined : "Stop the workload using this disk to delete it"}
      >
        <ConfirmButton
          label={`Delete disk ${disk.name} and every file on it`}
          icon={Trash2}
          disabled={!deletable}
          pending={remove.isPending}
          onConfirm={() => remove.mutate()}
          className="opacity-70 focus-within:opacity-100 data-[armed=true]:opacity-100 md:opacity-0 md:group-hover:opacity-100"
        />
      </TableCell>
    </TableRow>
  );
}

function DiskWorkload({
  workspace,
  holder,
}: {
  workspace: string;
  holder: Schemas["WorkloadRef"] | undefined;
}) {
  if (!holder) return <span className="text-muted-foreground">None</span>;
  return (
    <Link
      to="/w/$workspace/apps/$app/workloads/$kind/$name"
      params={{ workspace, app: holder.app, kind: holder.kind, name: holder.name }}
      className="block min-w-0 truncate hover:text-foreground hover:underline"
    >
      <span className="font-mono text-foreground">{holder.name}</span>{" "}
      <span className="text-muted-foreground">pod in {holder.app}</span>
    </Link>
  );
}
