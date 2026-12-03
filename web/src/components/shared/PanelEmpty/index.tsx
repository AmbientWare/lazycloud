import type { ReactNode } from "react";
import type { LucideIcon } from "lucide-react";

import { cn } from "@/lib/utils";

export function PanelEmpty({
  message,
  detail,
  icon: Icon,
  className,
}: {
  message: ReactNode;
  detail?: ReactNode;
  icon?: LucideIcon;
  className?: string;
}) {
  return (
    <div
      className={cn(
        "content-transition flex flex-col items-center justify-center gap-1 px-4 text-center",
        className,
      )}
    >
      {Icon ? <Icon className="mb-2 size-5 text-muted-foreground" aria-hidden="true" /> : null}
      <p
        className={cn("text-sm", detail ? "font-medium text-foreground" : "text-muted-foreground")}
      >
        {message}
      </p>
      {detail ? <p className="max-w-sm text-xs leading-5 text-muted-foreground">{detail}</p> : null}
    </div>
  );
}
