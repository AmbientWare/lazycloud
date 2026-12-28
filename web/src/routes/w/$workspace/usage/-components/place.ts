import type { Schemas } from "@/lib/api/client";
import type { UsageCostFilter } from "@/lib/queries/usage";

import type { Section } from "./sections";

export type UsagePlace = {
  section?: Section;
  workspaceId?: string;
  appId?: string;
  workloadId?: string;
};

export type UsageLevel = "section" | "app" | "workload" | "no-app";

type PlaceRead = {
  level: UsageLevel;
  filter: UsageCostFilter;
  groupBy: Schemas["UsageCostGroup"];
};

export function readPlace(section: Section, place: UsagePlace): PlaceRead {
  if (section !== "app" || !place.workspaceId) {
    const groupBy = section === "image-build" ? "task" : "app";
    return { level: "section", filter: { section }, groupBy };
  }
  const { workspaceId: workspace_id, appId: app_id, workloadId: workload_id } = place;
  if (!app_id) {
    return {
      level: "no-app",
      filter: { section, workspace_id, without_app: true },
      groupBy: "task",
    };
  }
  if (!workload_id) {
    return { level: "app", filter: { section, workspace_id, app_id }, groupBy: "workload" };
  }
  return {
    level: "workload",
    filter: { section, workspace_id, app_id, workload_id },
    groupBy: "task",
  };
}
