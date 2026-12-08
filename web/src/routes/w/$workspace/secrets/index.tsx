import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { NewButton } from "@/components/shared/NewButton";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { countLabel } from "@/lib/format";
import { secretsQueryOptions } from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";

import { SecretDialog } from "./-components/SecretDialog";
import { SecretList } from "./-components/SecretList";

export const Route = createFileRoute("/w/$workspace/secrets/")({
  component: SecretsPage,
  errorComponent: RouteErrorFallback,
});

function SecretsPage() {
  const { workspace } = useWorkspace();
  const secrets = useQuery(secretsQueryOptions(workspace.name));
  const [creating, setCreating] = useState(false);

  return (
    <WorkspacePage
      title="Secrets"
      description={
        secrets.data ? <PageFacts items={[countLabel(secrets.data.length, "secret")]} /> : null
      }
      actions={
        <NewButton label="New secret" disabled={creating} onClick={() => setCreating(true)} />
      }
    >
      <section className="panel h-full min-h-0 overflow-y-auto rounded-md">
        <SecretList key={workspace.name} workspace={workspace.name} />
      </section>
      {creating ? (
        <SecretDialog workspace={workspace.name} onClose={() => setCreating(false)} />
      ) : null}
    </WorkspacePage>
  );
}
