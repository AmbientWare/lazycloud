import { CodeBlock } from "@/components/ui/code-block";
import { LANGUAGES } from "@/lib/languages";
import { useLanguageChoice } from "@/lib/languages/choice";

import { LanguagePanel, LanguageStack, LanguageTabs, LanguageTabsList } from "./LanguageTabs";
import { MarketingCard, SectionHeading, StatusDot, shell } from "./MarketingPrimitives";
import { MarketingReveal } from "./MarketingReveal";
import { SAMPLES } from "./samples";
import { GeneratedPackagePanel, TypedImportPanel, useTypedClientClock } from "./TypedClientPreview";
import { usePreviewActivity } from "./usePreviewActivity";

function PhaseHeader({ title, caption }: { title: string; caption: string }) {
  return (
    <div className="mb-2 flex flex-wrap items-baseline gap-x-2.5 gap-y-1 sm:mb-3 sm:gap-x-3">
      <h3 className="text-xl leading-none font-medium tracking-tight text-foreground">{title}</h3>
      <span className="min-w-0 text-sm leading-snug text-muted-foreground">{caption}</span>
    </div>
  );
}

function TypedExportStory({ active }: { active: boolean }) {
  const runtime = useLanguageChoice((state) => state.runtime);
  const { typedClient } = SAMPLES[runtime];
  const { clock, phase } = useTypedClientClock(active, {
    sample: typedClient,
    language: LANGUAGES[runtime],
  });

  return (
    <div className={shell}>
      <SectionHeading
        place="right"
        title={
          <>
            Export a typed package <em>for your app.</em>
          </>
        }
        body="Call deployed functions, endpoints, and web app routes from another project with autocomplete and type checking. Route types come from OpenAPI."
      />

      <div className="grid grid-cols-[1.02fr_0.98fr] gap-4 sm:gap-6 lg:gap-7 max-lg:grid-cols-1">
        <MarketingReveal className="relative flex min-w-0 flex-col">
          <PhaseHeader caption="your app" title="Define" />
          <MarketingCard surface="frame" className="flex flex-1 flex-col p-4 sm:p-5">
            <LanguageTabs className="flex flex-1 flex-col">
              <div className="mb-4 flex items-center justify-between font-mono text-2xs">
                <span>{typedClient.source.file}</span>
                <LanguageTabsList />
              </div>
              <LanguagePanel className="flex-1">
                {({ samples, language }) => (
                  <MarketingCard surface="inset" asChild>
                    <CodeBlock
                      syntax={language.syntax}
                      className="flex flex-1 flex-col"
                      bodyClassName="flex-1 p-3 text-2xs leading-loose max-sm:overflow-x-auto max-sm:whitespace-pre sm:p-4 sm:text-xs lg:leading-relaxed"
                      footer={
                        <div className="flex min-h-11 min-w-0 flex-wrap items-center gap-x-2 gap-y-1 py-2">
                          <span className="text-brand">$</span>
                          <span className="grow">lazycloud deploy</span>
                          <strong className="ml-auto inline-flex shrink-0 items-center gap-1.5 font-medium text-positive">
                            <StatusDot /> 2 workloads deployed
                          </strong>
                        </div>
                      }
                    >
                      {samples.typedClient.source.code}
                    </CodeBlock>
                  </MarketingCard>
                )}
              </LanguagePanel>
            </LanguageTabs>
          </MarketingCard>
        </MarketingReveal>

        <div className="flex min-w-0 flex-col gap-4 sm:gap-5 lg:gap-7">
          <MarketingReveal className="relative flex min-w-0 grow flex-col" delay={80}>
            <PhaseHeader caption="a typed package" title="Generate" />
            <LanguageStack>
              {({ samples, language, active: shown }) => (
                <GeneratedPackagePanel
                  active={phase === "generate"}
                  clock={shown ? clock : Infinity}
                  sample={samples.typedClient}
                  language={language}
                />
              )}
            </LanguageStack>
          </MarketingReveal>

          <MarketingReveal className="relative flex min-w-0 grow flex-col" delay={140}>
            <PhaseHeader caption="from another project" title="Import" />
            <LanguageStack>
              {({ samples, language, active: shown }) => (
                <TypedImportPanel
                  active={phase === "import"}
                  clock={shown ? clock : Infinity}
                  sample={samples.typedClient}
                  language={language}
                />
              )}
            </LanguageStack>
          </MarketingReveal>
        </div>
      </div>
    </div>
  );
}

export function TypedExportSection() {
  const { active, previewRef, animationState } = usePreviewActivity<HTMLElement>({
    rootMargin: "0px 0px -15% 0px",
    threshold: 0.1,
  });

  return (
    <section
      id="typed-export"
      className="border-t border-input bg-background py-14 sm:py-20 lg:py-28"
      data-animation-state={animationState}
      ref={previewRef}
    >
      <TypedExportStory active={active} />
    </section>
  );
}
