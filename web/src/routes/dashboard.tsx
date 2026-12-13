import { useState } from "react";
import { createFileRoute, Navigate } from "@tanstack/react-router";

import { CreateWorkspaceDialog } from "@/components/shared/AppShell/CreateWorkspaceDialog";
import { AuthGate } from "@/components/shared/AuthGate";
import { useSession } from "@/components/shared/AuthGate/session";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { useWorkspaceSelection } from "@/lib/workspace-selection";

export const Route = createFileRoute("/dashboard")({
  component: () => (
    <AuthGate>
      <DashboardEntry />
    </AuthGate>
  ),
  head: () => ({
    meta: [{ title: "Dashboard | LazyCloud" }],
  }),
});

function DashboardEntry() {
  const { workspaces } = useSession();
  const lastWorkspaceName = useWorkspaceSelection((state) => state.lastWorkspaceName);
  const remembered = workspaces.find((item) => item.name === lastWorkspaceName);
  const target = remembered ?? workspaces[0];
  if (!target) return <NoWorkspace />;
  return <Navigate to="/w/$workspace" params={{ workspace: target.name }} replace />;
}

function NoWorkspace() {
  const { logout } = useSession();
  const [creating, setCreating] = useState(false);
  return (
    <PreShellScreen
      title="No workspace yet"
      description="Apps, tasks and databases live in a workspace. Create one, or open an invitation to join one."
      actions={
        <>
          <Button size="sm" onClick={() => setCreating(true)}>
            Create workspace
          </Button>
          <Button variant="outline" size="sm" onClick={logout}>
            Sign out
          </Button>
        </>
      }
    >
      {creating ? <CreateWorkspaceDialog onClose={() => setCreating(false)} /> : null}
    </PreShellScreen>
  );
}
