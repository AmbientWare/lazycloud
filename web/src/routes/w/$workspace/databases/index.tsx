import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";
import { Plus } from "lucide-react";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { Button } from "@/components/ui/button";
import { countLabel } from "@/lib/format";
import { databaseOptionsQueryOptions, databasesQueryOptions } from "@/lib/queries/databases";
import { useWorkspace } from "@/lib/workspace-context";

import { DatabaseList } from "./-components/DatabaseList";

export const Route = createFileRoute("/w/$workspace/databases/")({
  component: DatabasesPage,
  errorComponent: RouteErrorFallback,
});

function DatabasesPage() {
  const { workspace } = useWorkspace();
  const databases = useQuery(databasesQueryOptions(workspace.name));
  const options = useQuery(databaseOptionsQueryOptions(workspace.name));
  const [creating, setCreating] = useState(false);

  return (
    <WorkspacePage
      title="Databases"
      description={
        databases.data ? (
          <PageFacts items={[countLabel(databases.data.length, "database")]} />
        ) : null
      }
      actions={
        options.data?.available === true ? (
          <Button
            size="sm"
            className="px-2 sm:px-3"
            aria-label="New database"
            title="New database"
            disabled={creating}
            onClick={() => setCreating(true)}
          >
            <Plus />
            <span className="hidden sm:inline">New database</span>
          </Button>
        ) : null
      }
    >
      <section className="panel h-full min-h-0 overflow-y-auto rounded-md">
        <DatabaseList
          key={workspace.name}
          workspace={workspace.name}
          creating={creating}
          onCreatingChange={setCreating}
        />
      </section>
    </WorkspacePage>
  );
}
