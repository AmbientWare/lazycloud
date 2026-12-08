import {
  Activity,
  ChartNoAxesCombined,
  Database,
  HardDrive,
  KeyRound,
  LayoutGrid,
  Network,
} from "lucide-react";

export type NavItem = {
  label: string;
  segment: string;
  to:
    | "/w/$workspace/apps"
    | "/w/$workspace/tasks"
    | "/w/$workspace/databases"
    | "/w/$workspace/storage"
    | "/w/$workspace/secrets"
    | "/w/$workspace/usage"
    | "/w/$workspace/map";
  icon: typeof LayoutGrid;
};

export const primaryNav: NavItem[] = [
  { label: "Map", segment: "map", to: "/w/$workspace/map", icon: Network },
  { label: "Apps", segment: "apps", to: "/w/$workspace/apps", icon: LayoutGrid },
  { label: "Tasks", segment: "tasks", to: "/w/$workspace/tasks", icon: Activity },
  { label: "Databases", segment: "databases", to: "/w/$workspace/databases", icon: Database },
  { label: "Storage", segment: "storage", to: "/w/$workspace/storage", icon: HardDrive },
  { label: "Secrets", segment: "secrets", to: "/w/$workspace/secrets", icon: KeyRound },
  { label: "Usage", segment: "usage", to: "/w/$workspace/usage", icon: ChartNoAxesCombined },
];

const topLevelDestinations = new Set(primaryNav.map((item) => item.segment));

export function workspaceLandingPath(
  pathname: string,
  currentBase: string,
  nextBase: string,
): string {
  const relative = pathname.startsWith(currentBase) ? pathname.slice(currentBase.length) : "";
  const segment = relative.split("/").filter(Boolean)[0] ?? "map";
  if (!topLevelDestinations.has(segment)) return `${nextBase}/map`;
  return `${nextBase}/${segment}`;
}
