import { Link } from "@tanstack/react-router";
import { X } from "lucide-react";

import { Button } from "@/components/ui/button";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";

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
      >
        <X className="size-3" />
        Show all
      </Link>
    </Button>
  );
}
