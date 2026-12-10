import type { ReactNode } from "react";

import { highlight } from "@/components/ui/code-syntax";
import { cn } from "@/lib/utils";

export function CodeBlock({
  children,
  header,
  footer,
  className,
  bodyClassName,
}: {
  children: string;
  header?: ReactNode;
  footer?: ReactNode;
  className?: string;
  bodyClassName?: string;
}) {
  return (
    <div
      className={cn(
        "panel flex min-w-0 flex-col overflow-hidden rounded-md text-card-foreground",
        className,
      )}
    >
      {header}
      <pre
        className={cn(
          "m-0 min-h-0 flex-1 overflow-x-hidden overflow-y-auto p-6 font-mono text-2xs leading-relaxed whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere]",
          bodyClassName,
        )}
        tabIndex={0}
        role="region"
        aria-label="Code example"
      >
        <code>{highlight(children)}</code>
      </pre>
      {footer ? (
        <div className="min-h-11 border-t border-border px-3.5 font-mono text-2xs text-muted-foreground">
          {footer}
        </div>
      ) : null}
    </div>
  );
}
