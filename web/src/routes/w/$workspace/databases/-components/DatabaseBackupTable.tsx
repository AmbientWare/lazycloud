import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { StatusChip } from "@/components/shared/StatusChip";
import { Button } from "@/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { exactTime, formatBytes } from "@/lib/format";
import { deleteDatabaseBackup, refreshDatabases } from "@/lib/queries/databases";

import { CreateDatabaseDialog } from "./CreateDatabaseDialog";
import { engineLabel } from "@/lib/database-labels";

type Backup = Schemas["DatabaseBackup"];

const KIND_LABELS: Record<Schemas["DatabaseBackupKind"], string> = {
  scheduled: "Daily",
  manual: "Manual",
  final: "Taken on delete",
};

export function DatabaseBackupTable({
  workspace,
  backups,
  showDatabase = false,
}: {
  workspace: string;
  backups: Backup[];
  showDatabase?: boolean;
}) {
  const [restoring, setRestoring] = useState<Backup | null>(null);

  return (
    <>
      <div className="overflow-x-auto">
        <Table className="min-w-[44rem] table-fixed text-xs">
          <TableHeader>
            <TableRow>
              {showDatabase ? <TableHead>Database</TableHead> : null}
              <TableHead>Taken</TableHead>
              <TableHead className="w-24">Status</TableHead>
              <TableHead className="w-24 text-right">Size</TableHead>
              <TableHead className="w-32">Expires</TableHead>
              <TableHead className="w-40" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {backups.map((backup) => (
              <BackupRow
                key={backup.id}
                workspace={workspace}
                backup={backup}
                showDatabase={showDatabase}
                onRestore={() => setRestoring(backup)}
              />
            ))}
          </TableBody>
        </Table>
      </div>
      {restoring ? (
        <CreateDatabaseDialog
          workspace={workspace}
          backup={restoring}
          onClose={() => setRestoring(null)}
        />
      ) : null}
    </>
  );
}

function BackupRow({
  workspace,
  backup,
  showDatabase,
  onRestore,
}: {
  workspace: string;
  backup: Backup;
  showDatabase: boolean;
  onRestore: () => void;
}) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteDatabaseBackup(workspace, backup.id),
    onSuccess: () => refreshDatabases(queryClient, workspace),
  });

  return (
    <TableRow className="group">
      {showDatabase ? (
        <TableCell>
          <span className="font-mono block truncate text-sm font-medium text-foreground">
            {backup.database_name}
          </span>
          <span className="mt-0.5 block text-2xs text-muted-foreground">{engineLabel(backup)}</span>
        </TableCell>
      ) : null}
      <TableCell>
        <LiveRelativeTime value={backup.taken_at} className="block truncate text-foreground" />
        <span className="mt-0.5 block text-2xs text-muted-foreground">
          {KIND_LABELS[backup.kind]}
        </span>
        <ActionError error={remove.error} className="mt-2" />
      </TableCell>
      <TableCell>
        <StatusChip status={backup.state} />
      </TableCell>
      <TableCell className="font-mono text-right text-muted-foreground">
        {backup.bytes === undefined ? "None" : formatBytes(backup.bytes)}
      </TableCell>
      <TableCell className="text-muted-foreground">
        {backup.expires_at ? <LiveRelativeTime value={backup.expires_at} /> : "Never"}
      </TableCell>
      <TableCell>
        <span className="flex items-center justify-end gap-1">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={backup.state !== "ready"}
            title={backup.state === "ready" ? undefined : "Only a ready backup can be restored"}
            onClick={onRestore}
          >
            Restore
          </Button>
          <ConfirmButton
            label={`Delete the backup of ${backup.database_name} taken ${exactTime(backup.taken_at)}`}
            icon={Trash2}
            pending={remove.isPending}
            onConfirm={() => remove.mutate()}
          />
        </span>
      </TableCell>
    </TableRow>
  );
}
