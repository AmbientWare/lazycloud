import type { ReactNode } from "react";

import type { BadgeTone } from "@/components/ui/badge";
import { cn } from "@/lib/utils";

type NoticeTone = Exclude<BadgeTone, "success">;

const tones: Record<NoticeTone, string> = {
  muted: "border-border bg-muted/40 text-muted-foreground",
  warning: "border-warning/30 bg-warning/5 text-foreground",
  danger: "border-destructive/40 bg-destructive/10 text-destructive",
};

export function Notice({
  tone = "muted",
  children,
  className,
}: {
  tone?: NoticeTone;
  children: ReactNode;
  className?: string;
}) {
  return (
    <div
      role={tone === "danger" ? "alert" : undefined}
      className={cn("rounded-md border px-3 py-2 text-sm", tones[tone], className)}
    >
      {children}
    </div>
  );
}
