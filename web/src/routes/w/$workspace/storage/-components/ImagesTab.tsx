import { useState } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Button } from "@/components/ui/button";
import { TableCell, TableHead, TableRow } from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { deleteImage, imagesQueryOptions } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { PagedTable } from "./PagedTable";

type Image = Schemas["Image"];

const KIND_LABELS: Record<Image["kind"], string> = {
  built: "Built",
  filesystem: "Sandbox filesystem",
  mirror: "Platform copy",
};

export function ImagesTab({ workspace }: { workspace: string }) {
  const query = useInfiniteQuery(imagesQueryOptions(workspace));
  const [deleting, setDeleting] = useState<Image | null>(null);

  return (
    <>
      <PagedTable
        query={query}
        resourceLabel="images"
        empty={{
          message: "No images",
          detail:
            "Deploying a workload builds its image, and a sandbox can save its filesystem as one.",
        }}
        columns={
          <>
            <TableHead>Image</TableHead>
            <TableHead className="w-40">Kind</TableHead>
            <TableHead className="w-28">Includes</TableHead>
            <TableHead className="w-20">Arch</TableHead>
            <TableHead className="w-24">Status</TableHead>
            <TableHead className="w-24" />
          </>
        }
      >
        {(image) => (
          <TableRow key={image.id}>
            <TableCell>
              <span className="font-mono block truncate text-sm font-medium text-foreground">
                {image.id}
              </span>
              <span className="mt-0.5 block text-2xs text-muted-foreground">
                Created <LiveRelativeTime value={image.created_at} />
              </span>
            </TableCell>
            <TableCell>{KIND_LABELS[image.kind]}</TableCell>
            <TableCell className="font-mono">
              {image.python_version ? `Python ${image.python_version}` : "—"}
            </TableCell>
            <TableCell className="font-mono">{image.architecture}</TableCell>
            <TableCell className="text-muted-foreground">
              {image.ready ? "Ready" : "Not ready"}
            </TableCell>
            <TableCell className="text-right">
              <Button
                type="button"
                variant="outline"
                size="sm"
                icon={<Trash2 />}
                aria-label={`Delete ${image.id}`}
                onClick={() => setDeleting(image)}
              >
                Delete
              </Button>
            </TableCell>
          </TableRow>
        )}
      </PagedTable>
      {deleting ? (
        <DeleteImageDialog
          workspace={workspace}
          image={deleting}
          onClose={() => setDeleting(null)}
        />
      ) : null}
    </>
  );
}

function DeleteImageDialog({
  workspace,
  image,
  onClose,
}: {
  workspace: string;
  image: Image;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteImage(workspace, image.id),
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.storage.images(workspace),
      });
      onClose();
    },
  });
  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Delete ${image.id}?`}
      description={
        image.kind === "filesystem"
          ? "The sandbox filesystem saved in it is removed for good, and nothing in this workspace can start from it again."
          : "Nothing in this workspace can deploy it by ID again. Deploying its definition brings it back."
      }
      confirmLabel="Delete image"
      icon={<Trash2 />}
      pending={remove.isPending}
      error={remove.error}
      onConfirm={() => remove.mutate()}
    />
  );
}
