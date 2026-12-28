import type { Schemas } from "@/lib/api/client";

export type Section = Schemas["UsageCostSection"];
type Component = Schemas["UsageCostComponentKind"];

export const SECTIONS = {
  app: { label: "Apps", all: "All apps", row: "App" },
  database: { label: "Databases", all: "All databases", row: "Database" },
  storage: { label: "Storage", all: "All storage", row: "Name" },
  "image-build": { label: "Image builds", all: "All image builds", row: "Build" },
  seats: { label: "Extra members", all: "All extra members", row: "Name" },
} as const satisfies Record<Section, { label: string; all: string; row: string }>;

export const SECTION_KEYS = Object.keys(SECTIONS) as Section[];

export const COMPONENTS = {
  gpu: { label: "GPU", color: "var(--cost-gpu)" },
  cpu: { label: "CPU", color: "var(--cost-cpu)" },
  memory: { label: "Memory", color: "var(--cost-memory)" },
  egress: { label: "Egress", color: "var(--cost-egress)" },
  volume_storage: { label: "Volume", color: "var(--cost-stored)" },
  artifacts: { label: "Artifacts", color: "var(--cost-stored)" },
  backup: { label: "Backups", color: "var(--cost-stored)" },
  disk: { label: "Disk", color: "var(--cost-disk)" },
  container_time: { label: "Container", color: "var(--cost-other)" },
  seats: { label: "Extra members", color: "var(--cost-other)" },
} as const satisfies Record<Component, { label: string; color: string }>;

const STACK_ORDER = Object.keys(COMPONENTS) as Component[];

export type ComponentCost = { component: Component; cost: number };

export function componentCosts(
  parts: readonly { component: Component; cost_nanos: number }[],
): ComponentCost[] {
  return STACK_ORDER.map((component) => ({
    component,
    cost: parts
      .filter((part) => part.component === component)
      .reduce((sum, part) => sum + part.cost_nanos, 0),
  })).filter(({ cost }) => cost > 0);
}
