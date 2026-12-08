import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";
import { Plus } from "lucide-react";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { Button } from "@/components/ui/button";
import { countLabel } from "@/lib/format";
import { secretsQueryOptions } from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";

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
        <Button
          size="sm"
          className="px-2 sm:px-3"
          aria-label="New secret"
          title="New secret"
          disabled={creating}
          onClick={() => setCreating(true)}
        >
          <Plus />
          <span className="hidden sm:inline">New secret</span>
        </Button>
      }
    >
      <section className="panel flex h-full min-h-0 flex-col overflow-y-auto rounded-md lg:overflow-hidden">
        <SecretList
          key={workspace.name}
          workspace={workspace.name}
          creating={creating}
          onCreatingChange={setCreating}
        />
      </section>
    </WorkspacePage>
  );
}
