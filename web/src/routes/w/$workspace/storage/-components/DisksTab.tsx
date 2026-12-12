import { Link } from "@tanstack/react-router";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { DiskFailure } from "@/components/shared/DiskFailure";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { TableCell, TableHead, TableRow } from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { workloadRouteParams } from "@/lib/workload-route";
import { diskStatusLabel, formatBytes } from "@/lib/format";
import { deleteDisk, disksQueryOptions } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { PagedTable } from "./PagedTable";

export function DisksTab({ workspace }: { workspace: string }) {
  const query = useInfiniteQuery(disksQueryOptions(workspace));
  return (
    <PagedTable
      query={query}
      resourceLabel="disks"
      empty={{
        message: "No disks",
        detail: "A devbox or a pod with disks=[Disk(...)] creates its disks when it first starts.",
      }}
      columns={
        <>
          <TableHead>Disk</TableHead>
          <TableHead>Used by</TableHead>
          <TableHead className="w-20 text-right">Size</TableHead>
          <TableHead className="w-24 text-right">Stored</TableHead>
          <TableHead className="w-24">Status</TableHead>
          <TableHead className="w-24" />
        </>
      }
    >
      {(disk) => <DiskRow key={disk.id} workspace={workspace} disk={disk} />}
    </PagedTable>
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
      <TableCell className="text-muted-foreground">{diskStatusLabel(disk.status)}</TableCell>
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
      params={workloadRouteParams(workspace, holder)}
      className="block min-w-0 truncate hover:text-foreground hover:underline"
    >
      <span className="font-mono text-foreground">{holder.name}</span>{" "}
      <span className="text-muted-foreground">pod in {holder.app}</span>
    </Link>
  );
}
