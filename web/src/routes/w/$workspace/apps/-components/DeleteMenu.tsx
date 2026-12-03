import { useState, type MouseEvent } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { MoreHorizontal, Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { invalidateAppLists } from "@/lib/queries/apps";

export function DeleteMenu({
  workspace,
  name,
  noun,
  description,
  cancelLabel,
  remove: removeResource,
  triggerClassName,
  insideLink = false,
}: {
  workspace: string;
  name: string;
  noun: "app" | "workload";
  description: string;
  cancelLabel: string;
  remove: () => Promise<unknown>;
  triggerClassName?: string;
  insideLink?: boolean;
}) {
  const [confirming, setConfirming] = useState(false);
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: removeResource,
    onSuccess: async () => {
      setConfirming(false);
      await invalidateAppLists(queryClient, workspace);
    },
  });
  const stop = insideLink
    ? (event: MouseEvent) => {
        event.preventDefault();
        event.stopPropagation();
      }
    : undefined;
  const label = `Delete ${noun}`;
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            className={triggerClassName}
            aria-label={`Open actions for ${name}`}
            title={noun === "app" ? "App actions" : "Workload actions"}
            onClick={stop}
          >
            <MoreHorizontal className="size-3.5" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-48" onClick={stop}>
          <DropdownMenuItem variant="destructive" onSelect={() => setConfirming(true)}>
            <Trash2 />
            {label}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <ConfirmDialog
        open={confirming}
        onCancel={() => setConfirming(false)}
        title={`Delete ${name}?`}
        description={description}
        cancelLabel={cancelLabel}
        confirmLabel={label}
        icon={<Trash2 />}
        pending={remove.isPending}
        error={remove.error}
        onConfirm={() => remove.mutate()}
      />
    </>
  );
}
