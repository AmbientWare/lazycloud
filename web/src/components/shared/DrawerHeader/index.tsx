import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

export function DrawerHeader({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <header className={cn("shrink-0 border-b border-border bg-card px-4 py-3 pr-12", className)}>
      {children}
    </header>
  );
}

export function DrawerHeaderSkeleton({ children }: { children: ReactNode }) {
  return <DrawerHeader className="flex min-h-14 items-center gap-2.5">{children}</DrawerHeader>;
}
