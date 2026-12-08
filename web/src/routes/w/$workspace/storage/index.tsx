import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute } from "@tanstack/react-router";
import { Plus } from "lucide-react";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { Button } from "@/components/ui/button";
import { CollectionAccordion } from "./-components/CollectionAccordion";
import { DatabasesTab } from "./-components/DatabasesTab";
import { DisksTab } from "./-components/DisksTab";
import { SecretsTab } from "./-components/SecretsTab";
import { VolumesTab } from "./-components/VolumesTab";
import { Artifacts } from "@/components/shared/Artifacts";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { countLabel } from "@/lib/format";
import { databaseOptionsQueryOptions } from "@/lib/queries/databases";
import { secretsQueryOptions, volumesQueryOptions } from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";
import { pickOption } from "@/lib/utils";

const STORAGE_TABS = [
  { key: "volumes", title: "Volumes" },
  { key: "disks", title: "Disks" },
  { key: "databases", title: "Databases" },
  { key: "artifacts", title: "Artifacts" },
  { key: "secrets", title: "Secrets" },
  { key: "queues", title: "Queues" },
  { key: "maps", title: "Maps" },
] as const;
type StorageTab = (typeof STORAGE_TABS)[number]["key"];
const COLLECTION_KINDS = ["queues", "maps"] as const;

type StorageSearch = {
  view: StorageTab;
};

export const Route = createFileRoute("/w/$workspace/storage/")({
  validateSearch: (search: Record<string, unknown>): StorageSearch => ({
    view:
      pickOption(
        search.view,
        STORAGE_TABS.map((tab) => tab.key),
      ) ?? "volumes",
  }),
  component: StoragePage,
  errorComponent: RouteErrorFallback,
});

function StoragePage() {
  const { workspace } = useWorkspace();
  const volumes = useQuery(volumesQueryOptions(workspace.name));
  const secrets = useQuery(secretsQueryOptions(workspace.name));
  const search = Route.useSearch();
  const navigate = Route.useNavigate();
  const [creating, setCreating] = useState<Exclude<StorageTab, "artifacts" | "disks"> | null>(null);
  const databaseOptions = useQuery({
    ...databaseOptionsQueryOptions(workspace.name),
    enabled: search.view === "databases",
  });
  const createView =
    search.view === "artifacts" ||
    search.view === "disks" ||
    (search.view === "databases" && databaseOptions.data?.available !== true)
      ? null
      : search.view;
  const createLabel =
    createView === "volumes"
      ? "New volume"
      : createView === "databases"
        ? "New database"
        : createView === "secrets"
          ? "New secret"
          : createView === "maps"
            ? "New map"
            : "New queue";

  return (
    <WorkspacePage
      title="Storage"
      description={
        volumes.data || secrets.data ? (
          <PageFacts
            items={[
              volumes.data ? countLabel(volumes.data.length, "volume") : null,
              secrets.data ? countLabel(secrets.data.length, "secret") : null,
            ]}
          />
        ) : null
      }
    >
      <section className="panel flex h-full min-h-0 flex-col overflow-hidden rounded-md">
        <Tabs
          value={search.view}
          onValueChange={(view) => {
            setCreating(null);
            void navigate({ search: { view: view as StorageTab }, replace: true });
          }}
          className="flex h-full min-h-0 w-full flex-col overflow-hidden"
        >
          <LinearTabsList
            ariaLabel="Storage resources"
            className="px-3 py-2"
            listClassName="sm:flex-none"
            action={
              createView ? (
                <Button
                  size="sm"
                  className="px-2 sm:px-3"
                  aria-label={createLabel}
                  title={createLabel}
                  disabled={creating === createView}
                  onClick={() => setCreating(createView)}
                >
                  <Plus />
                  <span className="hidden sm:inline">{createLabel}</span>
                </Button>
              ) : null
            }
          >
            {STORAGE_TABS.map((tab) => (
              <LinearTab key={tab.key} value={tab.key}>
                {tab.title}
              </LinearTab>
            ))}
          </LinearTabsList>

          <TabsContent
            value="volumes"
            className="min-h-0 flex-1 overflow-y-auto lg:overflow-hidden"
          >
            <VolumesTab
              workspace={workspace.name}
              creating={creating === "volumes"}
              onCreatingChange={(open) => setCreating(open ? "volumes" : null)}
            />
          </TabsContent>
          <TabsContent value="disks" className="min-h-0 flex-1 overflow-hidden">
            <DisksTab key={workspace.name} workspace={workspace.name} />
          </TabsContent>
          <TabsContent value="databases" className="min-h-0 flex-1 overflow-y-auto">
            <DatabasesTab
              key={workspace.name}
              workspace={workspace.name}
              creating={creating === "databases"}
              onCreatingChange={(open) => setCreating(open ? "databases" : null)}
            />
          </TabsContent>
          <TabsContent
            value="secrets"
            className="min-h-0 flex-1 overflow-y-auto lg:overflow-hidden"
          >
            <SecretsTab
              workspace={workspace.name}
              creating={creating === "secrets"}
              onCreatingChange={(open) => setCreating(open ? "secrets" : null)}
            />
          </TabsContent>
          {COLLECTION_KINDS.map((kind) => (
            <TabsContent
              key={kind}
              value={kind}
              className="min-h-0 flex-1 overflow-y-auto lg:overflow-hidden"
            >
              <CollectionAccordion
                key={`${workspace.name}:${kind}`}
                kind={kind}
                workspace={workspace.name}
                creating={creating === kind}
                onCreatingChange={(open) => setCreating(open ? kind : null)}
              />
            </TabsContent>
          ))}
          <TabsContent value="artifacts" className="min-h-0 flex-1 overflow-hidden">
            <Artifacts key={workspace.name} />
          </TabsContent>
        </Tabs>
      </section>
    </WorkspacePage>
  );
}
