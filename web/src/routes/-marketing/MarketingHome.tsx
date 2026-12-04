import { ArrowUpRight } from "lucide-react";

import { EXAMPLES_URL } from "@/lib/env";

import { MarketingLayout } from "./MarketingLayout";
import { AskBento } from "./AskBento";
import { CloudHero } from "./CloudHero";
import { DemandCost } from "./DemandCost";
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

        <DemandCost />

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
              className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3"
              role="region"
              tabIndex={0}
              aria-label="Runnable examples"
            >
              {marketingUseCases.map((useCase) => (
                <MarketingCard surface="frame" asChild key={useCase.id}>
                  <a
                    className="project-example-card grid grid-cols-[auto_1fr_auto] items-center gap-4 p-3 pr-4 text-left text-foreground"
                    href={`${EXAMPLES_URL}/${useCase.id}`}
                  >
                    <div className="size-20 overflow-hidden">
                      <img
                        src={useCase.imageSrc}
                        alt=""
                        className="size-full scale-150 object-cover"
                        width={1254}
                        height={1254}
                        decoding="async"
                        loading="lazy"
                      />
                    </div>
                    <div className="min-w-0">
                      <h3 className="text-base font-medium tracking-tight">{useCase.title}</h3>
                      <p className="mt-1 text-xs leading-normal text-muted-foreground">
                        {useCase.cardSummary}
                      </p>
                    </div>
                    <ArrowUpRight
                      className="project-example-arrow size-4.5 shrink-0 self-start text-muted-foreground"
                      aria-hidden="true"
                    />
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
