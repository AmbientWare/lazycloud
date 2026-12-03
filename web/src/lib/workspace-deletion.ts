import type { Schemas } from "@/lib/api/client";

type DeleteAvailability = { allowed: true } | { allowed: false; reason: string };

export function workspaceDeleteAvailability(
  candidate: Schemas["Workspace"],
  workspaceCount: number,
): DeleteAvailability {
  if (candidate.name === "default") {
    return { allowed: false, reason: "The default workspace is protected" };
  }
  if (workspaceCount <= 1) {
    return { allowed: false, reason: "The final workspace is protected" };
  }
  return { allowed: true };
}
