import type { Schemas } from "@/lib/api/client";
import { countLabel } from "@/lib/format";
import { formatWholeDollars } from "@/lib/money";

type Entitlements = Schemas["PlanEntitlements"];
type Ceiling = number | undefined;

const UNLIMITED = "Unlimited";

function limitFigure(limit: Ceiling): string {
  return limit === undefined ? UNLIMITED : limit.toLocaleString();
}

function limitPhrase(limit: Ceiling, singular: string, plural = `${singular}s`): string {
  return limit === undefined ? `${UNLIMITED} ${plural}` : countLabel(limit, singular, plural);
}

function seatPrice(e: Entitlements, seatNanos: number): string | undefined {
  return e.extra_members && seatNanos > 0 ? formatWholeDollars(seatNanos) : undefined;
}

function memberLimit(e: Entitlements, seatNanos: number): { figure: string; phrase: string } {
  if (e.max_members === 1 && !e.extra_members) return { figure: "Just you", phrase: "Just you" };
  const included = countLabel(e.max_members, "member");
  const seat = seatPrice(e, seatNanos);
  if (!seat) return { figure: e.max_members.toLocaleString(), phrase: `${included} included` };
  return {
    figure: `${e.max_members.toLocaleString()}, then ${seat}/mo each`,
    phrase: `${included} included, then ${seat} a month for each extra`,
  };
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

type PlanPoint = { key: string; label: string; figure: string; phrase: string };

function planPoints(e: Entitlements, seatNanos: number): PlanPoint[] {
  const members = memberLimit(e, seatNanos);
  const points: PlanPoint[] = [
    {
      key: "cpu",
      label: COUNTED_LABELS.cpu,
      figure: e.max_concurrent_cpu_containers.toLocaleString(),
      phrase: `${countLabel(e.max_concurrent_cpu_containers, "CPU container")} running at once`,
    },
    {
      key: "gpu",
      label: COUNTED_LABELS.gpu,
      figure: e.max_concurrent_gpus.toLocaleString(),
      phrase: `${countLabel(e.max_concurrent_gpus, "GPU card")} allocated at once`,
    },
    {
      key: "workspaces",
      label: COUNTED_LABELS.workspaces,
      figure: limitFigure(e.max_workspaces),
      phrase: limitPhrase(e.max_workspaces, "workspace"),
    },
    {
      key: "members",
      label: COUNTED_LABELS.members,
      figure: members.figure,
      phrase: members.phrase,
    },
  ];
  if (e.max_workspace_disk_gib > 0) {
    const size = diskAllowanceFigure(e.max_workspace_disk_gib);
    points.push({
      key: "disks",
      label: "Disks per workspace",
      figure: size,
      phrase: `${size} of disks per workspace`,
    });
    points.push({
      key: "database-backups",
      label: "Daily backups kept per database",
      figure: e.database_backups.toLocaleString(),
      phrase: `${countLabel(e.database_backups, "daily backup")} kept per database`,
    });
  }
  const capabilities = [
    {
      key: "connected-cloud",
      held: e.connected_cloud,
      label: "Connected cloud",
      phrase: "Connected cloud accounts",
    },
    {
      key: "custom-domains",
      held: e.custom_domains,
      label: "Custom domains",
      phrase: "Custom domains",
    },
    {
      key: "self-hosted",
      held: e.self_hosted,
      label: "Self-hosted",
      phrase: "Self-hosted compute",
    },
  ];
  for (const { key, held, label, phrase } of capabilities) {
    if (held) points.push({ key, label, figure: "Included", phrase });
  }
  points.push({
    key: "retention",
    label: "Log and artifact retention",
    figure: countLabel(e.retention_days, "day"),
    phrase: `${e.retention_days}-day log and artifact retention`,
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
