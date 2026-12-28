import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";

import type { Schemas } from "@/lib/api/client";

import type { UsagePlace } from "./place";
import { SECTIONS, type Section } from "./sections";

export function UsagePath({
  section,
  place,
  names,
}: {
  section: Section;
  place: UsagePlace;
  names: Schemas["UsageCostRow"] | undefined;
}) {
  const { workspaceId, appId, workloadId } = place;
  const all = SECTIONS[section].all;
  if (section !== "app" || !workspaceId) {
    return <p className="text-xs text-muted-foreground">{all}</p>;
  }
  const app = appId ? (names ? names.app_name || "App deleted" : "App") : "No app";
  return (
    <nav aria-label="Usage path" className="min-w-0">
      <ol className="flex min-w-0 items-center gap-1.5 text-xs">
        <Step to={{ section }}>{all}</Step>
        {workloadId ? <Step to={{ section, workspaceId, appId }}>{app}</Step> : null}
        <li aria-current="page" className="truncate font-medium">
          {workloadId ? (names ? names.workload_name || "Workload deleted" : "Workload") : app}
        </li>
      </ol>
    </nav>
  );
}

function Step({ to, children }: { to: UsagePlace; children: ReactNode }) {
  return (
    <li className="flex min-w-0 items-center gap-1.5">
      <Link
        from="/w/$workspace/usage/"
        to="."
        search={({ range }) => ({ range, ...to })}
        className="interactive-link truncate text-muted-foreground"
      >
        {children}
      </Link>
      <span aria-hidden="true" className="text-muted-foreground">
        /
      </span>
    </li>
  );
}
