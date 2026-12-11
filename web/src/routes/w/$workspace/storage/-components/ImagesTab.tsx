import { useState } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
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
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { deleteImage, imagesQueryOptions } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

type Image = Schemas["Image"];

const KIND_LABELS: Record<Image["kind"], string> = {
  built: "Built",
  filesystem: "Sandbox filesystem",
  mirror: "Platform copy",
};

export function ImagesTab({ workspace }: { workspace: string }) {
  const query = useInfiniteQuery(imagesQueryOptions(workspace));
  const { items: images, nextCursor } = selectInfiniteList(query.data, query.hasNextPage);
  const [deleting, setDeleting] = useState<Image | null>(null);

  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      {query.isPending ? (
        <TitledRowsSkeleton />
      ) : query.isError && !query.isFetchNextPageError ? (
        <PanelError message={query.error.message} />
      ) : images.length === 0 ? (
        <PanelEmpty
          message="No images"
          detail="Deploying a workload builds its image, and a sandbox's create_image_from_filesystem() saves one."
          className="p-6"
        />
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <Table className="table-fixed text-xs">
            <TableHeader>
              <TableRow>
                <TableHead>Image</TableHead>
                <TableHead className="w-40">Kind</TableHead>
                <TableHead className="w-20">Python</TableHead>
                <TableHead className="w-20">Type</TableHead>
                <TableHead className="w-24">Status</TableHead>
                <TableHead className="w-24" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {images.map((image) => (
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
                  <TableCell className="font-mono">{image.python_version}</TableCell>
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
              ))}
            </TableBody>
          </Table>
          <InfiniteScrollBoundary nextCursor={nextCursor} query={query} resourceLabel="images" />
        </div>
      )}
      {deleting ? (
        <DeleteImageDialog
          workspace={workspace}
          image={deleting}
          onClose={() => setDeleting(null)}
        />
      ) : null}
    </ContentTransition>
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
