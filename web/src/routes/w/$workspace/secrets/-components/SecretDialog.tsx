import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import type { Schemas } from "@/lib/api/client";
import { setSecret } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

export function SecretDialog({
  workspace,
  secret,
  onClose,
}: {
  workspace: string;
  secret?: Schemas["Secret"];
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState(secret?.name ?? "");
  const [value, setValue] = useState("");
  const save = useMutation({
    mutationFn: () =>
      secret
        ? setSecret(workspace, secret.name, value, true)
        : setSecret(workspace, name.trim(), value, false),
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.storage.secrets(workspace),
      });
      onClose();
    },
  });
  const ready = Boolean(value) && (secret !== undefined || Boolean(name.trim()));
  const users = secret?.used_by.map((workload) => workload.name) ?? [];

  return (
    <Dialog open onOpenChange={(next) => (next || save.isPending ? undefined : onClose())}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{secret ? `Rotate ${secret.name}` : "New secret"}</DialogTitle>
          <DialogDescription>
            {secret
              ? users.length > 0
                ? `Redeploy ${users.join(", ")} so new containers get the new value.`
                : "No workload uses it yet."
              : "A workload that lists it gets an environment variable of the same name."}
          </DialogDescription>
        </DialogHeader>
        <form
          className="flex min-w-0 flex-col gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            if (ready && !save.isPending) save.mutate();
          }}
        >
          <fieldset disabled={save.isPending} className="flex min-w-0 flex-col gap-4">
            {secret ? null : (
              <label className="block text-xs font-medium text-muted-foreground">
                Name
                <Input
                  autoFocus
                  value={name}
                  onChange={(event) => setName(event.target.value)}
                  placeholder="SECRET_NAME"
                  autoComplete="off"
                  spellCheck={false}
                  className="font-mono mt-1"
                />
                <span className="mt-1 block font-normal">
                  Letters, digits and underscores, not starting with a digit or LAZYCLOUD_.
                </span>
              </label>
            )}
            <label className="block text-xs font-medium text-muted-foreground">
              {secret ? "New value" : "Value"}
              <Input
                autoFocus={secret !== undefined}
                value={value}
                onChange={(event) => setValue(event.target.value)}
                type="password"
                autoComplete="new-password"
                className="font-mono mt-1"
              />
            </label>
          </fieldset>
          <div className="flex items-center gap-2">
            <Button pending={save.isPending} type="submit" size="sm" disabled={!ready}>
              {secret ? "Rotate secret" : "Create secret"}
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={save.isPending}
              onClick={onClose}
            >
              Cancel
            </Button>
          </div>
          <ActionError error={save.error} />
        </form>
      </DialogContent>
    </Dialog>
  );
}
