import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import {
  FileBreadcrumbs,
  FileTable,
  FileUploadButton,
  type FileEntry,
} from "@/components/shared/FileList";
import { PanelError } from "@/components/shared/PanelError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
import type { Schemas } from "@/lib/api/client";
import { downloadUrl } from "@/lib/files";
import { formatBytes } from "@/lib/format";
import {
  createVolume,
  deleteVolume,
  deleteVolumePath,
  refreshVolumes,
  uploadVolumeFile,
  volumeDownloadUrl,
  volumeFilesQueryOptions,
  volumesQueryOptions,
} from "@/lib/queries/storage";
import { asError } from "@/lib/utils";
import { ResourceWorkloadLinks } from "@/components/shared/ResourceWorkloadLinks";

export function VolumesTab({
  workspace,
  creating,
  onCreatingChange,
}: {
  workspace: string;
  creating: boolean;
  onCreatingChange: (open: boolean) => void;
}) {
  const query = useQuery(volumesQueryOptions(workspace));
  const [selectedName, setSelectedName] = useState("");
  const selectedVolume =
    query.data?.find((volume) => volume.name === selectedName) ?? query.data?.[0];

  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      <div className="grid min-h-[28rem] flex-1 overflow-visible lg:min-h-0 lg:grid-cols-[15rem_minmax(0,1fr)] lg:overflow-hidden">
        <aside className="min-h-0 overflow-visible border-b border-border lg:overflow-y-auto lg:border-b-0 lg:border-r">
          {creating ? (
            <VolumeForm
              workspace={workspace}
              onCreated={(name) => {
                onCreatingChange(false);
                setSelectedName(name);
              }}
              onCancel={() => onCreatingChange(false)}
            />
          ) : null}
          {query.isPending ? (
            <TitledRowsSkeleton />
          ) : query.isError ? (
            <PanelError message={query.error.message} />
          ) : query.data.length === 0 && !creating ? (
            <PanelEmpty
              message="No volumes"
              detail="Create one to mount in a workload."
              className="p-6"
            />
          ) : (
            <div className="divide-y divide-border/60">
              {query.data.map((volume) => (
                <VolumeRow
                  key={volume.id}
                  workspace={workspace}
                  volume={volume}
                  selected={selectedVolume?.name === volume.name}
                  onSelect={() => setSelectedName(volume.name)}
                />
              ))}
            </div>
          )}
        </aside>
        {selectedVolume ? (
          <VolumeBrowser key={selectedVolume.id} workspace={workspace} volume={selectedVolume} />
        ) : (
          <div className="hidden place-items-center text-sm text-muted-foreground md:grid">
            Select a volume
          </div>
        )}
      </div>
    </ContentTransition>
  );
}

function VolumeRow({
  workspace,
  volume,
  selected,
  onSelect,
}: {
  workspace: string;
  volume: Schemas["Volume"];
  selected: boolean;
  onSelect: () => void;
}) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteVolume(workspace, volume.name),
    onSuccess: () => refreshVolumes(queryClient, workspace),
  });

  return (
    <div className="interactive-row group px-3 py-2.5" data-selected={selected}>
      <div className="flex min-w-0 items-center gap-2">
        <button type="button" className="min-w-0 flex-1 text-left" onClick={onSelect}>
          <span className="font-mono block truncate text-sm font-medium text-foreground">
            {volume.name}
          </span>
          <span className="mt-0.5 block text-2xs text-muted-foreground">
            {volume.size_measured_at ? formatBytes(volume.size_bytes) : "Not measured yet"}
          </span>
        </button>
        <ConfirmButton
          label={`Delete volume ${volume.name}`}
          icon={Trash2}
          pending={remove.isPending}
          onConfirm={() => remove.mutate()}
          className="opacity-70 focus-within:opacity-100 data-[armed=true]:opacity-100 md:opacity-0 md:group-hover:opacity-100"
        />
      </div>
      <div className="mt-1">
        <ResourceWorkloadLinks workspace={workspace} workloads={volume.used_by} limit={1} />
      </div>
      <ActionError error={remove.error} className="mt-2" />
    </div>
  );
}

function VolumeBrowser({ workspace, volume }: { workspace: string; volume: Schemas["Volume"] }) {
  const queryClient = useQueryClient();
  const [path, setPath] = useState("");
  const [transferError, setTransferError] = useState<Error | null>(null);
  const query = useQuery(volumeFilesQueryOptions(workspace, volume.name, path));
  const upload = useMutation({
    mutationFn: (file: File) => uploadVolumeFile(workspace, volume.name, path, file),
    onSuccess: () => refreshVolumes(queryClient, workspace, volume.name),
    onError: (error) => setTransferError(error),
  });
  const remove = useMutation({
    mutationFn: (targetPath: string) => deleteVolumePath(workspace, volume.name, targetPath),
    onSuccess: () => refreshVolumes(queryClient, workspace, volume.name),
  });

  const download = async (entry: FileEntry) => {
    setTransferError(null);
    try {
      downloadUrl(entry.name, await volumeDownloadUrl(workspace, volume.name, entry.path));
    } catch (error) {
      setTransferError(asError(error, "Download failed"));
    }
  };

  const entries = (query.data ?? []).map((item) => ({
    path: item.path,
    name: fileName(item.path),
    is_dir: item.is_dir,
    size: item.size_bytes,
    modified: item.modified_at,
  }));

  return (
    <section className="flex min-h-0 flex-col overflow-visible lg:overflow-hidden">
      <div className="flex min-h-11 flex-wrap items-center gap-2 border-b border-border px-3 py-2">
        <FileBreadcrumbs path={path} root={{ label: volume.name, path: "" }} onNavigate={setPath} />
        <FileUploadButton
          pending={upload.isPending}
          label="Upload"
          onFile={(file) => {
            setTransferError(null);
            upload.mutate(file);
          }}
        />
      </div>

      <ActionError error={transferError} className="border-b border-border px-3 py-2" />
      <FileTable
        pending={query.isPending}
        error={query.error}
        entries={entries}
        onNavigate={setPath}
        onDownload={(entry) => void download(entry)}
        onDelete={(entry) => remove.mutate(entry.path)}
        deleteDirectories
        interactiveRows
        emptyClassName="p-8"
        deletingPath={remove.isPending ? remove.variables : null}
        className="overflow-visible lg:overflow-y-auto"
      />
      <ActionError error={remove.error} className="border-t border-border px-3 py-2" />
    </section>
  );
}

function VolumeForm({
  workspace,
  onCreated,
  onCancel,
}: {
  workspace: string;
  onCreated: (name: string) => void;
  onCancel: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const create = useMutation({
    mutationFn: () => createVolume(workspace, name.trim()),
    onSuccess: (volume) => {
      void refreshVolumes(queryClient, workspace);
      onCreated(volume.name);
    },
  });

  return (
    <form
      className="space-y-2 border-b border-border bg-muted/25 p-3"
      onSubmit={(event) => {
        event.preventDefault();
        create.mutate();
      }}
    >
      <Input
        autoFocus
        value={name}
        onChange={(event) => setName(event.target.value)}
        placeholder="volume-name"
        className="font-mono h-8 px-2.5"
      />
      <div className="flex items-center gap-1.5">
        <Button type="submit" size="sm" pending={create.isPending} disabled={!name.trim()}>
          Create volume
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>
      <ActionError error={create.error} />
    </form>
  );
}

function fileName(path: string): string {
  return path.split("/").filter(Boolean).at(-1) ?? path;
}
