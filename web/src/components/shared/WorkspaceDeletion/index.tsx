import type { ReactNode } from "react";
import { useRouter } from "@tanstack/react-router";
import { Trash2 } from "lucide-react";

import { useSession } from "@/components/shared/AuthGate/session";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Input } from "@/components/ui/input";
import { useWorkspaceSelection } from "@/lib/workspace-selection";

import { useWorkspaceDeletionController, type WorkspaceDeletionController } from "./controller";
import { WorkspaceDeletionContext } from "./context";

export function WorkspaceDeletionProvider({ children }: { children: ReactNode }) {
  const router = useRouter();
  const { user, workspaces } = useSession();
  const lastWorkspaceName = useWorkspaceSelection((state) => state.lastWorkspaceName);
  const rememberWorkspaceName = useWorkspaceSelection((state) => state.rememberWorkspaceName);
  const canManage = user.is_admin;
  const controller = useWorkspaceDeletionController({
    canManage,
    lastWorkspaceName,
    rememberWorkspaceName,
    replacePath: (path) => router.history.replace(path),
    workspaces,
  });

  return (
    <WorkspaceDeletionContext.Provider value={controller}>
      {children}
      <WorkspaceDeletionDialog controller={controller} />
    </WorkspaceDeletionContext.Provider>
  );
}

function WorkspaceDeletionDialog({ controller }: { controller: WorkspaceDeletionController }) {
  const workspace = controller.target?.workspace ?? null;
  return (
    <ConfirmDialog
      open={workspace !== null}
      onCancel={controller.close}
      title={`${workspace?.state === "deleting" ? "Resume deleting" : "Delete"} ${workspace?.name}?`}
      description="This permanently deletes the workspace, its access tokens and configuration, and the resources it owns. Enter the workspace name to continue."
      cancelLabel="Keep workspace"
      confirmLabel="Delete permanently"
      icon={<Trash2 />}
      pending={controller.isPending}
      disabled={workspace === null || controller.confirmation !== workspace.name}
      error={controller.error}
      onConfirm={controller.submit}
    >
      <label className="block text-xs font-medium text-muted-foreground">
        Workspace name
        <Input
          autoFocus
          value={controller.confirmation}
          onChange={(event) => controller.setConfirmation(event.target.value)}
          className="font-mono mt-1"
          autoComplete="off"
          disabled={controller.isPending}
        />
      </label>
    </ConfirmDialog>
  );
}
