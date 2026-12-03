import { Activity, ChartNoAxesCombined, Database, LayoutGrid } from "lucide-react";

export type NavItem = {
  label: string;
  segment: string;
  to:
    "/w/$workspace/apps" | "/w/$workspace/tasks" | "/w/$workspace/storage" | "/w/$workspace/usage";
  icon: typeof LayoutGrid;
};

export const primaryNav: NavItem[] = [
  { label: "Apps", segment: "apps", to: "/w/$workspace/apps", icon: LayoutGrid },
  { label: "Tasks", segment: "tasks", to: "/w/$workspace/tasks", icon: Activity },
  { label: "Storage", segment: "storage", to: "/w/$workspace/storage", icon: Database },
  { label: "Usage", segment: "usage", to: "/w/$workspace/usage", icon: ChartNoAxesCombined },
];

const topLevelDestinations = new Set(primaryNav.map((item) => item.segment));

export function workspaceLandingPath(
  pathname: string,
  currentBase: string,
  nextBase: string,
): string {
  const relative = pathname.startsWith(currentBase) ? pathname.slice(currentBase.length) : "";
  const segment = relative.split("/").filter(Boolean)[0] ?? "apps";
  if (!topLevelDestinations.has(segment)) return `${nextBase}/apps`;
  return `${nextBase}/${segment}`;
}
