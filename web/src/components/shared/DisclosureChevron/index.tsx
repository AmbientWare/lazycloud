import { ChevronRight } from "lucide-react";

import { cn } from "@/lib/utils";

export function DisclosureChevron({ open, className }: { open?: boolean; className?: string }) {
  return (
    <ChevronRight
      aria-hidden="true"
      className={cn(
        "size-3.5 shrink-0 text-muted-foreground transition-transform motion-reduce:transition-none",
        open && "rotate-90 text-brand",
        className,
      )}
    />
  );
}
