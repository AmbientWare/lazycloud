import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { NewButton } from "@/components/shared/NewButton";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { countLabel } from "@/lib/format";
import { databaseOptionsQueryOptions, databasesQueryOptions } from "@/lib/queries/databases";
import { useWorkspace } from "@/lib/workspace-context";

import { CreateDatabaseDialog } from "./-components/CreateDatabaseDialog";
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
          <NewButton label="New database" disabled={creating} onClick={() => setCreating(true)} />
        ) : null
      }
    >
      <section className="panel h-full min-h-0 overflow-y-auto rounded-md">
        <DatabaseList key={workspace.name} workspace={workspace.name} />
      </section>
      {creating ? (
        <CreateDatabaseDialog workspace={workspace.name} onClose={() => setCreating(false)} />
      ) : null}
    </WorkspacePage>
  );
}
