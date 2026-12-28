import type { ReactNode } from "react";

import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { LANGUAGES } from "@/lib/languages";
import { runtimes, useLanguageChoice } from "@/lib/languages/choice";
import type { Language } from "@/lib/languages/language";
import { cn } from "@/lib/utils";

import { SAMPLES } from "./samples";
import type { LanguageSamples } from "./samples/sample";

type Shown = { samples: LanguageSamples; language: Language; active: boolean };

export function LanguageTabs({ className, children }: { className?: string; children: ReactNode }) {
  const { runtime, choose } = useLanguageChoice();
  return (
    <Tabs className={className} value={runtime} onValueChange={choose}>
      {children}
    </Tabs>
  );
}

export function LanguageTabsList() {
  return (
    <TabsList aria-label="Code language" className="h-5 shrink-0 gap-4 border-b-0 font-mono">
      {runtimes.map((runtime) => (
        <TabsTrigger
          className="relative mb-0 h-5 px-0 text-2xs after:absolute after:-inset-x-2 after:-inset-y-3 focus-visible:ring-0 data-[state=active]:font-normal"
          key={runtime}
          value={runtime}
        >
          {LANGUAGES[runtime].name}
        </TabsTrigger>
      ))}
    </TabsList>
  );
}

export function LanguagePanel({
  className,
  children,
}: {
  className?: string;
  children: (shown: Shown) => ReactNode;
}) {
  const runtime = useLanguageChoice((state) => state.runtime);
  return (
    <TabsContent className={cn("flex min-w-0 flex-col", className)} value={runtime} tabIndex={-1}>
      <LanguageStack>{children}</LanguageStack>
    </TabsContent>
  );
}

export function LanguageStack({ children }: { children: (shown: Shown) => ReactNode }) {
  const chosen = useLanguageChoice((state) => state.runtime);
  return (
    <div className="grid min-w-0 flex-1 grid-cols-[minmax(0,1fr)]">
      {runtimes.map((runtime) => {
        const active = runtime === chosen;
        return (
          <div
            className={cn(
              "col-start-1 row-start-1 flex min-w-0 flex-col",
              active ? "view-enter" : "invisible",
            )}
            key={runtime}
          >
            {children({ samples: SAMPLES[runtime], language: LANGUAGES[runtime], active })}
          </div>
        );
      })}
    </div>
  );
}
