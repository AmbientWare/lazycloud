import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createFileRoute, redirect } from "@tanstack/react-router";

import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { NewButton } from "@/components/shared/NewButton";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { CollectionAccordion } from "./-components/CollectionAccordion";
import { DisksTab } from "./-components/DisksTab";
import { VolumesTab } from "./-components/VolumesTab";
import { Artifacts } from "@/components/shared/Artifacts";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { countLabel } from "@/lib/format";
import { volumesQueryOptions } from "@/lib/queries/storage";
import { useWorkspace } from "@/lib/workspace-context";
import { pickOption } from "@/lib/utils";

const STORAGE_TABS = [
  { key: "volumes", title: "Volumes" },
  { key: "disks", title: "Disks" },
  { key: "artifacts", title: "Artifacts" },
  { key: "queues", title: "Queues" },
  { key: "maps", title: "Maps" },
] as const;
type StorageTab = (typeof STORAGE_TABS)[number]["key"];
const COLLECTION_KINDS = ["queues", "maps"] as const;

type StorageSearch = {
  view: StorageTab | "databases" | "secrets";
};

export const Route = createFileRoute("/w/$workspace/storage/")({
  beforeLoad: ({ search, params }) => {
    if (search.view === "databases") {
      throw redirect({ to: "/w/$workspace/databases", params, replace: true });
    }
    if (search.view === "secrets") {
      throw redirect({ to: "/w/$workspace/secrets", params, replace: true });
    }
  },
  validateSearch: (search: Record<string, unknown>): StorageSearch => ({
    view:
      pickOption(search.view, [
        ...STORAGE_TABS.map((tab) => tab.key),
        "databases" as const,
        "secrets" as const,
      ]) ?? "volumes",
  }),
  component: StoragePage,
  errorComponent: RouteErrorFallback,
});

function StoragePage() {
  const { workspace } = useWorkspace();
  const volumes = useQuery(volumesQueryOptions(workspace.name));
  const view = Route.useSearch({ select: (search) => search.view as StorageTab });
  const navigate = Route.useNavigate();
  const [creating, setCreating] = useState<Exclude<StorageTab, "artifacts" | "disks"> | null>(null);
  const createView = view === "artifacts" || view === "disks" ? null : view;
  const createLabel =
    createView === "volumes" ? "New volume" : createView === "maps" ? "New map" : "New queue";

  return (
    <WorkspacePage
      title="Storage"
      description={
        volumes.data ? <PageFacts items={[countLabel(volumes.data.length, "volume")]} /> : null
      }
    >
      <section className="panel flex h-full min-h-0 flex-col overflow-hidden rounded-md">
        <Tabs
          value={view}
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
                <NewButton
                  label={createLabel}
                  disabled={creating === createView}
                  onClick={() => setCreating(createView)}
                />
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
