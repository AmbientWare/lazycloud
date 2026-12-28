import type { Schemas } from "@/lib/api/client";
import { countLabel } from "@/lib/format";
import { formatWholeDollars } from "@/lib/money";

type Entitlements = Schemas["PlanEntitlements"];
type Ceiling = number | undefined;

const UNLIMITED = "Unlimited";

function limitFigure(limit: Ceiling): string {
  return limit === undefined ? UNLIMITED : limit.toLocaleString();
}

function seatPrice(e: Entitlements, seatNanos: number): string | undefined {
  return e.extra_members && seatNanos > 0 ? formatWholeDollars(seatNanos) : undefined;
}

function memberFigure(e: Entitlements, seatNanos: number): string {
  if (e.max_members === 1 && !e.extra_members) return "Just you";
  const included = e.max_members.toLocaleString();
  const seat = seatPrice(e, seatNanos);
  return seat ? `${included}, then ${seat}/mo each` : included;
}

function diskAllowanceFigure(gib: number): string {
  return gib % 1024 === 0 ? `${(gib / 1024).toLocaleString()} TiB` : `${gib.toLocaleString()} GiB`;
}

const COUNTED_LABELS = {
  cpu: "CPU containers at once",
  gpu: "GPU cards at once",
  workspaces: "Workspaces",
  members: "Members",
} as const;

type PlanPoint = { key: string; label: string; figure: string };

function planPoints(e: Entitlements, seatNanos: number): PlanPoint[] {
  const points: PlanPoint[] = [
    {
      key: "cpu",
      label: COUNTED_LABELS.cpu,
      figure: e.max_concurrent_cpu_containers.toLocaleString(),
    },
    {
      key: "gpu",
      label: COUNTED_LABELS.gpu,
      figure: e.max_concurrent_gpus.toLocaleString(),
    },
    {
      key: "workspaces",
      label: COUNTED_LABELS.workspaces,
      figure: limitFigure(e.max_workspaces),
    },
    {
      key: "members",
      label: COUNTED_LABELS.members,
      figure: memberFigure(e, seatNanos),
    },
  ];
  if (e.max_workspace_disk_gib > 0) {
    const size = diskAllowanceFigure(e.max_workspace_disk_gib);
    points.push({
      key: "disks",
      label: "Disks per workspace",
      figure: size,
    });
    points.push({
      key: "database-backups",
      label: "Backups kept per database",
      figure: e.database_backups.toLocaleString(),
    });
  }
  const capabilities = [
    {
      key: "connected-cloud",
      held: e.connected_cloud,
      label: "Connected cloud",
    },
    {
      key: "custom-domains",
      held: e.custom_domains,
      label: "Custom domains",
    },
    {
      key: "self-hosted",
      held: e.self_hosted,
      label: "Your machines",
    },
  ];
  for (const { key, held, label } of capabilities) {
    if (held) points.push({ key, label, figure: "Included" });
  }
  points.push({
    key: "retention",
    label: "Log and artifact retention",
    figure: countLabel(e.retention_days, "day"),
  });
  return points;
}

/** What a plan grants: all of it for the first plan, and for a later plan only what differs from the plan before it. */
export function planAdditions(
  plan: Entitlements,
  previous: Entitlements | undefined,
  seatNanos: number,
): PlanPoint[] {
  const points = planPoints(plan, seatNanos);
  if (!previous) return points;
  const before = new Map(planPoints(previous, seatNanos).map((point) => [point.key, point.figure]));
  return points.filter((point) => before.get(point.key) !== point.figure);
}

/** How many of its included members an account has, and what the ones past that cost. */
export function memberUsagePhrase(used: number, e: Entitlements, seatNanos: number): string {
  const seat = seatPrice(e, seatNanos);
  if (!seat) return `${used.toLocaleString()} of ${countLabel(e.max_members, "account member")}`;
  const held = `${used.toLocaleString()} of ${countLabel(e.max_members, "included account member")}`;
  return `${held}. Each member past that costs ${seat} a month, billed for the time they are a member.`;
}

type CountedLimit = { key: string; label: string; used: string; limit: string };

export function countedLimits(e: Entitlements, usage: Schemas["EntitlementUsage"]): CountedLimit[] {
  const members = e.max_members.toLocaleString();
  const rows = [
    {
      key: "cpu",
      used: usage.concurrent_cpu_containers,
      limit: limitFigure(e.max_concurrent_cpu_containers),
    },
    { key: "gpu", used: usage.concurrent_gpus, limit: limitFigure(e.max_concurrent_gpus) },
    {
      key: "workspaces",
      used: usage.workspaces,
      limit: limitFigure(e.max_workspaces).toLowerCase(),
    },
    {
      key: "members",
      used: usage.members,
      limit: e.extra_members ? `${members} included` : members,
    },
  ] as const;
  return rows.map(({ key, used, limit }) => ({
    key,
    label: COUNTED_LABELS[key],
    used: used.toLocaleString(),
    limit,
  }));
}
