import type { ReactNode } from "react";

import { Wordmark } from "@/components/shared/Wordmark";
import { cn } from "@/lib/utils";

export function PreShellScreen({
  title,
  description,
  icon,
  actions,
  children,
  width = "md",
  role,
}: {
  title?: ReactNode;
  description?: ReactNode;
  icon?: ReactNode;
  actions?: ReactNode;
  children?: ReactNode;
  width?: "md" | "lg";
  role?: "alert";
}) {
  return (
    <main className="flex h-dvh items-start justify-center overflow-auto bg-background p-4">
      <section
        role={role}
        className={cn(
          "panel my-auto w-full rounded-md p-5",
          width === "lg" ? "max-w-lg" : "max-w-md",
        )}
      >
        <Wordmark className="mb-4" />
        {title ? (
          <div className="flex items-start gap-2.5">
            {icon}
            <div className="min-w-0">
              <h1 className="text-xl font-semibold">{title}</h1>
              {description ? (
                <p className="mt-1 break-words text-sm text-muted-foreground">{description}</p>
              ) : null}
            </div>
          </div>
        ) : null}
        {actions ? <div className="mt-4 flex items-center gap-2">{actions}</div> : null}
        {children}
      </section>
    </main>
  );
}
