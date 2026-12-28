import { useMemo, type RefObject } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { Download, Loader2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ContentTransition } from "@/components/shared/ContentTransition";
import {
  FilePreviewBody,
  FilePreviewDialog,
  ImagePreview,
  TextPreview,
} from "@/components/shared/FilePreview";
import { useBlobUrl } from "@/components/shared/FilePreview/useBlobUrl";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { formatBytes, relativeTime } from "@/lib/format";
import {
  CONTAINER_FILE_IMAGE_PREVIEW_BYTES,
  CONTAINER_FILE_PREVIEW_BYTES,
  containerFilePreviewQueryOptions,
  saveContainerFile,
} from "@/lib/queries/container-files";

import {
  describeFileContents,
  formatMode,
  hexDump,
  imageMimeForName,
  type FileContents,
} from "./file-contents";

const HEX_PREVIEW_BYTES = 512;

export type PreviewTarget = { path: string; file: Schemas["ContainerFile"] };

export function ContainerFilePreviewDialog({
  workspace,
  containerId,
  target,
  onClose,
  returnFocus,
}: {
  workspace: string;
  containerId: string;
  target: PreviewTarget;
  onClose: () => void;
  returnFocus: RefObject<HTMLElement | null>;
}) {
  const { path, file } = target;
  const drawable =
    imageMimeForName(file.name) !== undefined &&
    file.size_bytes <= CONTAINER_FILE_IMAGE_PREVIEW_BYTES;
  const query = useQuery(
    containerFilePreviewQueryOptions(
      workspace,
      containerId,
      path,
      drawable ? CONTAINER_FILE_IMAGE_PREVIEW_BYTES : CONTAINER_FILE_PREVIEW_BYTES,
    ),
  );
  const read = useMemo(() => {
    if (!query.data) return undefined;
    const { bytes, truncated } = query.data;
    return { bytes, truncated, contents: describeFileContents(file.name, bytes, !truncated) };
  }, [query.data, file.name]);
  const image = useDecodedImage(read?.contents, read?.bytes);
  const contents: FileContents | undefined =
    image.failed && read ? { kind: "binary", label: read.contents.label } : read?.contents;
  const download = useMutation({
    mutationFn: () => saveContainerFile(workspace, containerId, path, file.name),
  });

  const description = [
    contents?.label,
    formatBytes(file.size_bytes),
    formatMode(file.mode),
    file.owner ? `uid ${file.owner} gid ${file.group || file.owner}` : undefined,
    file.modified_at ? `modified ${relativeTime(file.modified_at)}` : undefined,
  ]
    .filter(Boolean)
    .join(" · ");
  const pending = query.isPending || (contents?.kind === "image" && !image.url);

  return (
    <FilePreviewDialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      title={path}
      description={description}
      returnFocus={returnFocus}
      actions={
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="shrink-0"
          disabled={download.isPending}
          onClick={() => download.mutate()}
        >
          {download.isPending ? (
            <Loader2 className="animate-spin" aria-hidden="true" />
          ) : (
            <Download aria-hidden="true" />
          )}
          Download
        </Button>
      }
    >
      <ActionError error={download.error} className="shrink-0 border-b px-4 py-2" />
      <FilePreviewBody pending={pending}>
        {query.isError ? (
          <div className="m-auto p-4">
            <PanelError message={query.error.message} />
          </div>
        ) : contents && read && !pending ? (
          <ContentTransition pending={false} className="flex min-h-0 flex-1 flex-col">
            {contents.kind === "image" && image.url ? (
              <ImagePreview url={image.url} alt={file.name} />
            ) : contents.kind === "text" ? (
              <TextPreview text={contents.text} />
            ) : (
              <BinaryPreview
                bytes={read.bytes}
                oversizedImage={
                  !drawable && imageMimeForName(file.name) !== undefined && read.truncated
                }
              />
            )}
            {contents.kind === "text" && read.truncated ? (
              <p className="shrink-0 border-t px-4 py-2 text-xs text-muted-foreground">
                Showing the first {formatBytes(read.bytes.length)} of {formatBytes(file.size_bytes)}
                .
              </p>
            ) : null}
          </ContentTransition>
        ) : null}
      </FilePreviewBody>
    </FilePreviewDialog>
  );
}

function BinaryPreview({ bytes, oversizedImage }: { bytes: Uint8Array; oversizedImage: boolean }) {
  const shown = bytes.subarray(0, HEX_PREVIEW_BYTES);
  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-auto p-4">
      <p className="mb-2 text-xs text-muted-foreground">
        {oversizedImage
          ? `Images over ${formatBytes(CONTAINER_FILE_IMAGE_PREVIEW_BYTES)} are not drawn. First ${formatBytes(shown.length)}:`
          : `First ${formatBytes(shown.length)}:`}
      </p>
      <pre className="font-mono text-xs leading-5 whitespace-pre text-foreground">
        {hexDump(shown)}
      </pre>
    </div>
  );
}

function useDecodedImage(
  contents: FileContents | undefined,
  bytes: Uint8Array<ArrayBuffer> | undefined,
): { url: string | undefined; failed: boolean } {
  const mime = contents?.kind === "image" ? contents.mime : undefined;
  const blob = useMemo(
    () => (mime && bytes ? new Blob([bytes], { type: mime }) : undefined),
    [mime, bytes],
  );
  return useBlobUrl(blob, true);
}
