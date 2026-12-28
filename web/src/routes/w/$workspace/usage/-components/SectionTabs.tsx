import { Link } from "@tanstack/react-router";

import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { formatCostNanos } from "@/lib/money";

import { SECTIONS, type Section } from "./sections";

export function SectionTabs({
  sections,
  selected,
  series,
}: {
  sections: Section[];
  selected: Section;
  series: Schemas["UsageCostSeries"];
}) {
  return (
    <nav
      aria-label="Parts of the bill"
      className="grid shrink-0 grid-cols-3 border-b border-border lg:flex"
    >
      {sections.map((section) => (
        <Link
          key={section}
          from="/w/$workspace/usage/"
          to="."
          search={({ range }) => ({ range, section })}
          aria-current={section === selected ? "page" : undefined}
          className="group -mb-px h-14 min-w-0 border-b-2 border-transparent px-3 pt-2 text-xs text-muted-foreground outline-none transition-[color,border-color] hover:text-foreground focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring aria-[current=page]:border-brand aria-[current=page]:text-foreground lg:w-44"
        >
          <span className="block truncate group-aria-[current=page]:font-medium">
            {SECTIONS[section].label}
          </span>
          <span className="font-mono mt-0.5 block truncate text-sm tabular-nums">
            {formatCostNanos(
              series.sections.find((total) => total.section === section)?.cost_nanos ?? 0,
              series.currency,
            )}
          </span>
        </Link>
      ))}
    </nav>
  );
}

export function SectionTabsSkeleton() {
  return (
    <div aria-hidden="true" className="flex h-14 shrink-0 border-b border-border">
      {Array.from({ length: 3 }, (_, index) => (
        <div key={index} className="flex-1 space-y-2 px-3 pt-2.5 lg:w-44 lg:flex-none">
          <Skeleton className="h-3 w-16" />
          <Skeleton className="h-4 w-20" />
        </div>
      ))}
    </div>
  );
}
