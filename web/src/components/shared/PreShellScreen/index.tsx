import type { ReactNode } from "react";

import { Wordmark } from "@/components/shared/Wordmark";
import { cn } from "@/lib/utils";

export function PreShellScreen({
  children,
  width = "md",
  role,
}: {
  children: ReactNode;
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
        {children}
      </section>
    </main>
  );
}
