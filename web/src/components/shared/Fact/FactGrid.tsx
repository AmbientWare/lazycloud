import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

const COLUMN_CLASSES = {
  2: "grid-cols-2",
  3: "grid-cols-2 sm:grid-cols-3",
  4: "grid-cols-2 sm:grid-cols-4",
} as const;

export function FactGrid({
  columns,
  children,
  className,
}: {
  columns: keyof typeof COLUMN_CLASSES;
  children: ReactNode;
  className?: string;
}) {
  return (
    <dl className={cn("grid min-w-0 gap-x-6 gap-y-4 text-sm", COLUMN_CLASSES[columns], className)}>
      {children}
    </dl>
  );
}
