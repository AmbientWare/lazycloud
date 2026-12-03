import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { countLabel } from "@/lib/format";

export function AppDetailFacts({
  lastDeployedAt,
  workloadCount,
  activeWorkloads,
}: {
  lastDeployedAt: string | undefined;
  workloadCount: number;
  activeWorkloads: number;
}) {
  return (
    <PageFacts
      items={[
        countLabel(workloadCount, "workload"),
        countLabel(activeWorkloads, "active version"),
        lastDeployedAt ? (
          <span>
            Last deployed <LiveRelativeTime value={lastDeployedAt} />
          </span>
        ) : (
          "No deployments yet"
        ),
      ]}
    />
  );
}
