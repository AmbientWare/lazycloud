import { Link } from "@tanstack/react-router";
import { X } from "lucide-react";

import { Button } from "@/components/ui/button";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";

/** Clears the task or container the pane is narrowed to. */
export function AllActivityLink({
  workspace,
  workload: { app, kind, name },
}: {
  workspace: string;
  workload: WorkloadRef;
}) {
  return (
    <Button asChild variant="ghost" size="sm">
      <Link
        to="/w/$workspace/apps/$app/workloads/$kind/$name"
        params={{ workspace, app, kind, name }}
        search={true}
      >
        <X className="size-3" />
        Show all
      </Link>
    </Button>
  );
}
