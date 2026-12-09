import { useState } from "react";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { NewButton } from "@/components/shared/NewButton";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { useWorkspace } from "@/lib/workspace-context";

import { SecretDialog } from "./-components/SecretDialog";
import { SecretList } from "./-components/SecretList";

export const Route = createFileRoute("/w/$workspace/secrets/")({
  component: SecretsPage,
  errorComponent: RouteErrorFallback,
});

function SecretsPage() {
  const { workspace } = useWorkspace();
  const [creating, setCreating] = useState(false);

  return (
    <WorkspacePage
      title="Secrets"
      actions={
        <NewButton label="New secret" disabled={creating} onClick={() => setCreating(true)} />
      }
    >
      <section className="panel max-h-full min-h-0 overflow-y-auto rounded-md">
        <SecretList key={workspace.name} workspace={workspace.name} />
      </section>
      {creating ? (
        <SecretDialog workspace={workspace.name} onClose={() => setCreating(false)} />
      ) : null}
    </WorkspacePage>
  );
}
