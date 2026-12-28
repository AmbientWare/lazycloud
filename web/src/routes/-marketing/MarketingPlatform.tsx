import { useState } from "react";

import { CodeBlock } from "@/components/ui/code-block";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { cn } from "@/lib/utils";

import { ComputePlacement } from "./ComputePlacement";
import { computeDestinations } from "./computeDestinations";
import { DevboxSection } from "./DevboxSection";
import { LanguagePanel, LanguageTabs, LanguageTabsList } from "./LanguageTabs";
import { LazyStackSection } from "./LazyStack";
import { MarketingLayout } from "./MarketingLayout";
import {
  FinalCta,
  GetStartedButton,
  MarketingCard,
  MarketingHero,
  shell,
  sectionPadding,
} from "./MarketingPrimitives";
import { RunModePreview } from "./RunModePreview";
import { runModeExamples } from "./runModeExamples";
import { useSamples } from "./samples";
import { TypedExportSection } from "./TypedExportSection";
import { useComputeScroll } from "./useComputeScroll";

const parityModes = [
  {
    key: "local",
    title: "Develop locally",
  },
  {
    key: "cloud",
    title: "Test in the cloud",
  },
  {
    key: "production",
    title: "Deploy your app",
  },
] as const;

function ParitySection() {
  const [example, setExample] = useState(runModeExamples[0]);
  return (
    <section className={cn("marketing-parity bg-background", sectionPadding)}>
      <div className={shell}>
        <div className="flex flex-col items-center gap-8 sm:gap-10">
          <div className="text-center">
            <h2 className="mx-auto max-w-4xl text-title text-balance">
              Develop, test and deploy <em>the same code.</em>
            </h2>
          </div>
          <Tabs
            className="w-full min-w-0"
            value={example.key}
            onValueChange={(key) => {
              const selected = runModeExamples.find((item) => item.key === key);
              if (selected) setExample(selected);
            }}
          >
            <TabsList
              className="mx-auto flex h-9 w-full max-w-2xl gap-0 border-0 max-[400px]:grid max-[400px]:h-auto max-[400px]:grid-cols-3"
              aria-label="Workload examples"
            >
              {runModeExamples.map((example) => (
                <TabsTrigger
                  className="definition-tab m-0 h-9 flex-auto px-1 text-2xs sm:text-sm"
                  key={example.key}
                  value={example.key}
                >
                  <span>{example.label}</span>
                </TabsTrigger>
              ))}
            </TabsList>
            <TabsContent value={example.key} className="definition-content mt-8 sm:mt-10">
              <div className="grid gap-5 lg:grid-cols-3 lg:gap-6">
                {parityModes.map((mode) => (
                  <article className="flex min-w-0 flex-col" key={mode.key}>
                    <h3 className="mb-4 text-xl font-medium tracking-tight">{mode.title}</h3>
                    <MarketingCard surface="frame" className="run-mode-card flex-1">
                      <div className="run-mode-copy">
                        <p className="max-w-xs text-sm leading-relaxed text-muted-foreground">
                          {example[mode.key === "production" ? "deployment" : mode.key].description}
                        </p>
                      </div>
                      <RunModePreview mode={mode.key} example={example} />
                    </MarketingCard>
                  </article>
                ))}
              </div>
            </TabsContent>
          </Tabs>
        </div>
      </div>
    </section>
  );
}

export function MarketingPlatform() {
  const { shop } = useSamples();
  return (
    <MarketingLayout>
      <main className="marketing-hero-page" id="marketing-main">
        <MarketingHero>
          <div className="flex min-w-0 flex-col">
            <h1 className="text-display text-balance">
              Local to cloud, <em>one code definition.</em>
            </h1>
            <p className="mt-5 max-w-prose text-base leading-relaxed text-muted-foreground sm:mt-6 sm:text-lg">
              The compute, schedule and retries an app needs sit in the same file as the code that
              runs, from your laptop to production.
            </p>
            <div className="mt-7 flex flex-col gap-2.5 sm:flex-row sm:flex-wrap">
              <GetStartedButton />
            </div>
          </div>
          <MarketingCard surface="frame" className="min-w-0 p-4 sm:p-5">
            <LanguageTabs>
              <div className="mb-4 flex items-center justify-between font-mono text-2xs">
                <span>{shop.file}</span>
                <LanguageTabsList />
              </div>
              <LanguagePanel>
                {({ samples, language }) => (
                  <MarketingCard surface="inset" asChild>
                    <CodeBlock
                      syntax={language.syntax}
                      className="flex-1"
                      bodyClassName="p-3 text-2xs leading-loose max-sm:overflow-x-auto max-sm:whitespace-pre sm:p-4 sm:text-xs"
                    >
                      {samples.shop.code}
                    </CodeBlock>
                  </MarketingCard>
                )}
              </LanguagePanel>
            </LanguageTabs>
          </MarketingCard>
        </MarketingHero>

        <ParitySection />

        <LazyStackSection />

        <DevboxSection />

        <ComputeSection />

        <TypedExportSection />

        <FinalCta
          mascot
          title={
            <>
              Deploy your <em>first workload.</em>
            </>
          }
          body="Take the code you built locally and put it to work in the cloud. Deploy an API, launch a background job, or schedule its next run."
        />
      </main>
    </MarketingLayout>
  );
}

function ComputeSection() {
  const { sectionRef, selectedIndex, selectExample, isDesktop } = useComputeScroll();
  const selected = computeDestinations[selectedIndex];
  return (
    <section id="compute" ref={sectionRef} className="compute-section border-t border-input">
      <div className="compute-sticky">
        <div className={cn(shell, "compute-section-inner")}>
          <div className="compute-section-copy">
            <h2 className="text-title">
              Choose where <em>your code runs.</em>
            </h2>
            <div className="compute-choices" aria-label="Infrastructure choices">
              {computeDestinations.map((path, index) => (
                <div key={path.key}>
                  <button
                    className="compute-choice"
                    type="button"
                    aria-expanded={selected.key === path.key}
                    aria-controls={`compute-description-${path.key}`}
                    onClick={() => selectExample(index)}
                  >
                    {path.title}
                  </button>
                  <div
                    className="compute-choice-description"
                    id={`compute-description-${path.key}`}
                    data-expanded={selected.key === path.key}
                    aria-hidden={selected.key !== path.key}
                  >
                    <div>
                      <p>{path.body}</p>
                    </div>
                  </div>
                </div>
              ))}
            </div>
          </div>
        </div>
        <ComputePlacement selectedIndex={selectedIndex} isDesktop={isDesktop} />
      </div>
    </section>
  );
}
