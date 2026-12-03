import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

import { MarketingLayout } from "./MarketingLayout";
import { shell } from "./MarketingPrimitives";

export type LegalSection = {
  id: string;
  title: string;
  content: ReactNode;
};

export function LegalDocument({
  title,
  summary,
  effectiveDate,
  sections,
}: {
  title: string;
  summary: ReactNode;
  effectiveDate: string;
  sections: readonly LegalSection[];
}) {
  return (
    <MarketingLayout>
      <main id="marketing-main">
        <section
          className="marketing-legal-hero relative overflow-hidden border-b border-border bg-background"
          aria-labelledby="legal-document-title"
        >
          <div className="marketing-grid-field" aria-hidden="true" />
          <div
            className={cn(
              shell,
              "relative z-2 flex min-h-80 flex-col justify-center py-10 sm:min-h-90 sm:py-12 lg:min-h-100 lg:py-14",
            )}
          >
            <h1 className="max-w-4xl text-display text-balance" id="legal-document-title">
              {title}
            </h1>
            <p className="mt-5 max-w-prose text-base leading-relaxed text-muted-foreground sm:text-lg">
              {summary}
            </p>
            <p className="mt-6 font-mono text-xs text-muted-foreground">
              Effective and last updated {effectiveDate}
            </p>
          </div>
        </section>

        <div
          className={cn(
            shell,
            "grid grid-cols-[13rem_minmax(0,47rem)] justify-between gap-x-16 gap-y-12 py-12 sm:py-16 lg:py-20 max-lg:grid-cols-1",
          )}
        >
          <nav className="self-start lg:sticky lg:top-28" aria-label={`${title} sections`}>
            <p className="text-sm font-medium text-foreground">On this page</p>
            <ol className="mt-3 grid gap-x-5 sm:grid-cols-2 lg:grid-cols-1">
              {sections.map((section) => (
                <li key={section.id}>
                  <a
                    className="flex min-h-9 items-start py-1.5 text-sm leading-snug text-muted-foreground transition-colors hover:text-foreground [@media(pointer:coarse)]:min-h-11"
                    href={`#${section.id}`}
                  >
                    {section.title}
                  </a>
                </li>
              ))}
            </ol>
          </nav>

          <article className="min-w-0 text-base leading-relaxed text-muted-foreground">
            {sections.map((section) => (
              <section
                className="scroll-mt-28 border-t border-border pt-10 first:border-0 first:pt-0 [&+section]:mt-12 sm:[&+section]:mt-14"
                id={section.id}
                key={section.id}
              >
                <h2 className="text-heading text-foreground">{section.title}</h2>
                <div className="mt-5 space-y-4 [&_a]:font-medium [&_a]:text-foreground [&_a]:underline [&_a]:decoration-border [&_a]:underline-offset-4 hover:[&_a]:decoration-foreground [&_h3]:pt-2 [&_h3]:text-base [&_h3]:font-semibold [&_h3]:text-foreground [&_li]:pl-1 [&_strong]:font-semibold [&_strong]:text-foreground [&_ul]:list-disc [&_ul]:space-y-2 [&_ul]:pl-6">
                  {section.content}
                </div>
              </section>
            ))}
          </article>
        </div>
      </main>
    </MarketingLayout>
  );
}
