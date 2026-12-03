import { useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import {
  FileBreadcrumbs,
  FileTable,
  FileUploadButton,
  type FileEntry,
} from "@/components/shared/FileList";
import {
  CONTAINER_FILE_LIST_LIMIT,
  containerFilesQueryOptions,
  deleteContainerFileMutationOptions,
  saveContainerFile,
  uploadContainerFileMutationOptions,
} from "@/lib/queries/container-files";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { cn, asError } from "@/lib/utils";
import { useWorkspace } from "@/lib/workspace-context";

import { ContainerFilePreviewDialog, type PreviewTarget } from "./FilePreviewDialog";

export function ContainerFileBrowser({
  containerId,
  rootPath,
  writable,
  className,
}: {
  containerId: string;
  rootPath: string;
  writable: boolean;
  className?: string;
}) {
  const { workspace } = useWorkspace();
  const queryClient = useQueryClient();
  const [path, setPath] = useState(rootPath);
  const [preview, setPreview] = useState<PreviewTarget | null>(null);
  const previewOpener = useRef<HTMLElement | null>(null);
  const [downloadError, setDownloadError] = useState<Error | null>(null);

  const navigateDirectory = (target: string) => {
    setPath(target);
    setDownloadError(null);
  };

  const query = useQuery(containerFilesQueryOptions(workspace.name, containerId, path));
  const invalidateFiles = () =>
    queryClient.invalidateQueries({
      queryKey: workspaceQueryKeys.containers.files(workspace.name, containerId),
    });
  const upload = useMutation({
    ...uploadContainerFileMutationOptions(workspace.name, containerId),
    onSuccess: invalidateFiles,
  });
  const remove = useMutation({
    ...deleteContainerFileMutationOptions(workspace.name, containerId),
    onSuccess: invalidateFiles,
  });

  const entries = (query.data?.files ?? []).map((file) => ({
    path: joinPath(path, file.name),
    name: file.name,
    is_dir: file.is_dir,
    size: file.size,
    modified: file.mod_time,
    file,
  }));

  const downloadFile = async (entry: FileEntry) => {
    setDownloadError(null);
    try {
      await saveContainerFile(workspace.name, containerId, entry.path, entry.name);
    } catch (error) {
      setDownloadError(asError(error, "Failed to download file"));
    }
  };

  return (
    <div className={cn("flex min-h-0 flex-col overflow-hidden", className)}>
      <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
        <div className="flex min-h-10 items-center gap-1 border-b border-border px-3 py-2 text-xs">
          <FileBreadcrumbs
            path={path}
            root={{ label: "/", path: "/" }}
            onNavigate={navigateDirectory}
          />
          {writable ? (
            <FileUploadButton
              pending={upload.isPending}
              onFile={(file) => upload.mutate({ path: joinPath(path, file.name), file })}
            />
          ) : null}
        </div>
        <ActionError
          error={downloadError ?? upload.error ?? remove.error}
          className="border-b border-border px-3 py-2"
        />
        <FileTable
          pending={query.isPending}
          error={query.error}
          entries={entries}
          onNavigate={navigateDirectory}
          onPreview={(entry, opener) => {
            previewOpener.current = opener;
            setPreview({ path: entry.path, file: entry.file });
          }}
          onDownload={(entry) => void downloadFile(entry)}
          onDelete={writable ? (entry) => remove.mutate(entry.path) : undefined}
          deletingPath={remove.isPending ? remove.variables : null}
          className="overflow-y-auto"
          footer={
            query.data?.truncated ? (
              <p className="px-3 py-2 text-xs text-muted-foreground">
                Showing the first {CONTAINER_FILE_LIST_LIMIT.toLocaleString()} entries.
              </p>
            ) : null
          }
        />
      </div>

      {preview ? (
        <ContainerFilePreviewDialog
          key={preview.path}
          workspace={workspace.name}
          containerId={containerId}
          target={preview}
          onClose={() => setPreview(null)}
          returnFocus={previewOpener}
        />
      ) : null}
    </div>
  );
}

function joinPath(base: string, name: string): string {
  return `${base.replace(/\/+$/, "")}/${name}`;
}
