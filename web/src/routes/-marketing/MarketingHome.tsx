import { ArrowUpRight } from "lucide-react";

import { EXAMPLES_URL } from "@/lib/env";

import { MarketingLayout } from "./MarketingLayout";
import { AskBento } from "./AskBento";
import { CloudHero } from "./CloudHero";
import { EngineeringBento } from "./EngineeringBento";
import { MarketingReveal } from "./MarketingReveal";
import { FinalCta, MarketingCard, SectionHeading, section, shell } from "./MarketingPrimitives";
import { marketingUseCases } from "./marketingUseCases";
import "./projectExamples.css";

export function MarketingHome() {
  return (
    <MarketingLayout>
      <main className="marketing-hero-page" id="marketing-main">
        <CloudHero />

        <AskBento />

        <EngineeringBento />

        <section id="examples" className={section}>
          <div className={shell}>
            <div className="flex flex-col items-start gap-0 sm:flex-row sm:items-end sm:justify-between sm:gap-10">
              <SectionHeading
                title={
                  <>
                    Example <em>projects</em>
                  </>
                }
              />
              <div className="-mt-6 mb-10 sm:mt-0 sm:mb-14">
                <a
                  className="inline-flex min-h-11 items-center gap-2.5 text-sm font-semibold text-foreground"
                  href={`${EXAMPLES_URL}/index`}
                >
                  Explore examples
                  <ArrowUpRight className="size-4.5 shrink-0" aria-hidden="true" />
                </a>
              </div>
            </div>
            <MarketingReveal
              delay={80}
              className="relative grid grid-cols-1 gap-4 max-sm:mx-auto max-sm:max-w-sm sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-5"
              role="region"
              tabIndex={0}
              aria-label="Runnable examples"
            >
              {marketingUseCases.map((useCase) => (
                <MarketingCard surface="frame" asChild key={useCase.id}>
                  <a
                    className="project-example-card relative isolate flex min-h-72 w-full flex-col text-left text-foreground xl:min-h-84"
                    href={`${EXAMPLES_URL}/${useCase.id}`}
                  >
                    <div className="project-example-art">
                      <img
                        src={useCase.imageSrc}
                        alt=""
                        className="h-full w-full object-contain"
                        width={1254}
                        height={1254}
                        decoding="async"
                        loading="lazy"
                      />
                    </div>
                    <div className="relative z-2 flex flex-1 flex-col px-5 pt-36 pb-5 text-foreground xl:pt-40">
                      <h3 className="max-w-sm text-xl font-medium tracking-tight">
                        {useCase.title}
                      </h3>
                      <p className="mt-3 max-w-sm text-xs leading-normal text-foreground/80">
                        {useCase.cardSummary}
                      </p>
                      <span className="mt-auto inline-flex items-center justify-between gap-3 pt-5 text-xs text-brand">
                        View project
                        <ArrowUpRight className="size-4.5 shrink-0" aria-hidden="true" />
                      </span>
                    </div>
                  </a>
                </MarketingCard>
              ))}
            </MarketingReveal>
          </div>
        </section>

        <FinalCta
          title={
            <>
              Build it with your agent. <em>Ship it today.</em>
            </>
          }
          body="Sign in, install the CLI and tell your agent what you want online."
        />
      </main>
    </MarketingLayout>
  );
}
