import { useId, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { createLazyFileRoute } from "@tanstack/react-router";
import { ArrowDown, CornerDownRight } from "lucide-react";

import { EnterpriseContact } from "@/components/shared/EnterpriseContact";
import type { Schemas } from "@/lib/api/client";
import { planAdditions } from "@/lib/entitlements";
import { DOCS_URL } from "@/lib/env";
import { countLabel } from "@/lib/format";
import { formatCostNanos, formatWholeDollars } from "@/lib/money";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";

import { DatabasePrices } from "./-marketing/DatabasePrices";
import { MarketingLayout } from "./-marketing/MarketingLayout";
import { MarketingReveal } from "./-marketing/MarketingReveal";
import {
  FinalCta,
  GetStartedButton,
  MarketingButton,
  MarketingCard,
  MarketingHero,
  shell,
} from "./-marketing/MarketingPrimitives";
import {
  automaticPlacement,
  platformFleetGroups,
  RateList,
  type Meter,
  type RateGroup,
} from "./-marketing/UsageRates";

export const Route = createLazyFileRoute("/pricing")({
  component: MarketingPricing,
});

type PricingCatalog = Schemas["PricingCatalog"];

const meters = [
  { value: "hour", label: "Per hour" },
  { value: "second", label: "Per second" },
] as const satisfies readonly { value: Meter; label: string }[];

function platformGroups(catalog: PricingCatalog): readonly RateGroup[] {
  return [
    {
      heading: "Storage and infrastructure",
      lines: [
        {
          label: "Volumes",
          figure: catalog.platform_rate.nanos_per_volume_gib_month,
          unit: "/ GiB / 30 days",
        },
        ...(catalog.disk_rate
          ? [
              {
                label: "Disk data",
                figure: catalog.disk_rate.nanos_per_stored_gib_month,
                unit: "/ GiB stored / 30 days",
              },
              {
                label: "Disk attached",
                figure: catalog.disk_rate.nanos_per_attached_gib_month,
                unit: "/ GiB of size / 30 days attached",
              },
            ]
          : []),
        {
          label: "Egress",
          figure: catalog.platform_rate.nanos_per_egress_gib,
          unit: "/ GiB",
        },
        {
          label: "Bring your own cloud",
          figure: `${catalog.connected_cloud_management_fee_percent}%`,
          unit: "management fee",
        },
      ],
    },
  ];
}

function accountTerm(catalog: PricingCatalog): string {
  const terms = catalog.no_payment_method;
  return `New accounts get ${formatCostNanos(catalog.trial.amount_nanos)} in one-time trial credit, valid for ${catalog.trial.duration_days} days. Without a saved card, the limit is ${countLabel(terms.max_concurrent_cpu_containers, "CPU container")} and ${countLabel(terms.max_concurrent_gpus, "GPU card")} at once, using ${terms.gpu_types.join(", ")}. Add a card and credit to use all offered GPU models on any plan, subject to availability. Monthly plan credit expires at the end of the billing period. Purchased credit never expires.`;
}

function MarketingPricing() {
  const [meter, setMeter] = useState<Meter>("hour");
  const fleetRatesId = useId();
  const pricing = useQuery(pricingCatalogQueryOptions());
  const catalog = pricing.data;

  const placement = catalog && automaticPlacement(catalog);
  if (catalog && !placement) throw new Error("the pricing catalog has no base compute rates");

  return (
    <MarketingLayout>
      <main className="marketing-hero-page" id="marketing-main">
        <MarketingHero className="pricing-hero">
          <div className="flex min-w-0 flex-col">
            <h1 className="max-w-2xl text-display text-balance">
              Compute pricing <em>by the second.</em>
            </h1>
            <p className="mt-5 max-w-prose text-base leading-relaxed text-muted-foreground sm:mt-6 sm:text-lg">
              Pay for compute while your container is running.
            </p>
            <div className="mt-7 flex flex-col gap-2.5 sm:flex-row sm:flex-wrap">
              <GetStartedButton />
              <MarketingButton
                endIcon={<ArrowDown aria-hidden="true" />}
                hash="plans"
                to="/pricing"
              >
                Compare plans
              </MarketingButton>
            </div>
          </div>

          <MarketingCard surface="frame" className="flex min-w-0 flex-col p-4 sm:p-6">
            <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-4">
              <h2 className="text-heading">Usage rates</h2>
              <MeterToggle
                controls={fleetRatesId}
                disabled={!catalog}
                meter={meter}
                onChange={setMeter}
              />
            </div>
            <div className="mt-4" id={fleetRatesId} aria-busy={pricing.isPending}>
              {catalog && placement ? (
                <RateList
                  groups={[
                    ...platformFleetGroups(placement, catalog.gpu_rates, meter),
                    ...platformGroups(catalog),
                  ]}
                />
              ) : (
                <div className="border-t border-border py-5">
                  <p
                    className={
                      pricing.error ? "text-sm text-destructive" : "text-sm text-muted-foreground"
                    }
                    role={pricing.error ? "alert" : "status"}
                  >
                    {pricing.error?.message ?? "Loading current pricing…"}
                  </p>
                </div>
              )}
            </div>
            <a
              className="interactive-link mt-5 text-xs text-muted-foreground underline underline-offset-4"
              href={new URL("/platform/plans#compute-pricing", DOCS_URL).href}
            >
              Pricing details
            </a>
          </MarketingCard>
        </MarketingHero>

        {catalog && catalog.database_sizes.length > 0 ? (
          <section className="border-b border-border bg-background py-6">
            <div className={shell}>
              <MarketingReveal className="mx-auto mb-5 max-w-3xl text-center">
                <h2 className="text-heading text-balance">Managed Postgres and Valkey</h2>
              </MarketingReveal>
              <MarketingReveal className="mx-auto max-w-3xl" delay={100}>
                <DatabasePrices sizes={catalog.database_sizes} />
              </MarketingReveal>
            </div>
          </section>
        ) : null}

        <section
          className="pricing-plans border-b border-border bg-background-subtle py-6"
          id="plans"
        >
          <div className={shell}>
            <MarketingReveal className="mb-5 max-w-2xl">
              <h2 className="text-heading text-balance">Pricing plans</h2>
            </MarketingReveal>
            {catalog ? (
              <>
                <MarketingReveal className="grid grid-cols-1 gap-4 lg:grid-cols-3" delay={100}>
                  {catalog.plans.map((plan, n) => (
                    <MarketingCard surface="frame" asChild key={plan.terms_version}>
                      <article className="flex min-w-0 flex-col p-4 sm:p-5">
                        <div className="flex flex-wrap items-center justify-between gap-3">
                          <h3 className="text-xl font-medium tracking-tight">{plan.name}</h3>
                          <p className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
                            <span className="text-4xl font-medium tracking-tight tabular-nums">
                              {formatWholeDollars(plan.monthly_nanos)}
                            </span>
                            <span className="text-xs text-muted-foreground">per month</span>
                          </p>
                        </div>
                        <MarketingCard surface="raised" className="my-4 px-3 py-2.5" asChild>
                          <dl className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 text-sm">
                            <dt className="text-muted-foreground">Monthly usage credit</dt>
                            <dd className="font-mono font-medium text-brand">
                              {formatWholeDollars(plan.included_nanos)}
                            </dd>
                          </dl>
                        </MarketingCard>
                        <MarketingCard
                          surface="inset"
                          className="px-3 py-1 text-sm [--surface-grain-blend:soft-light]"
                        >
                          {n > 0 ? (
                            <p className="border-b border-border/50 py-1.5 text-muted-foreground">
                              Everything in {catalog.plans[n - 1]?.name}, plus
                            </p>
                          ) : null}
                          <dl>
                            {planAdditions(
                              plan.entitlements,
                              catalog.plans[n - 1]?.entitlements,
                              catalog.platform_rate.nanos_per_seat_month,
                            ).map((point) => (
                              <PlanLimit key={point.key} label={point.label} value={point.figure} />
                            ))}
                          </dl>
                        </MarketingCard>
                        <details className="mt-auto pt-3 text-xs text-muted-foreground">
                          <summary className="cursor-pointer py-1.5 underline-offset-4 hover:text-foreground hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-brand">
                            {plan.name} plan terms
                          </summary>
                          <ul className="mt-2 mb-3 grid list-disc gap-2 pl-4 leading-relaxed">
                            {plan.terms.map((term) => (
                              <li key={term}>{term}</li>
                            ))}
                          </ul>
                        </details>
                        <GetStartedButton variant="secondary" className="mt-3 w-full" />
                      </article>
                    </MarketingCard>
                  ))}
                </MarketingReveal>

                <MarketingReveal className="mt-4" delay={100}>
                  <MarketingCard surface="frame" asChild>
                    <article className="flex flex-col gap-4 p-4 sm:flex-row sm:items-center sm:justify-between sm:gap-8 sm:p-5">
                      <div className="min-w-0">
                        <h3 className="text-xl font-medium tracking-tight">Enterprise</h3>
                        <p className="mt-1.5 max-w-prose text-sm leading-relaxed text-muted-foreground">
                          For teams that need more than {catalog.plans.at(-1)?.name} allows. Tell us
                          the containers, GPUs and regions you need, and we&apos;ll work out limits
                          and a price with you.
                        </p>
                      </div>
                      <EnterpriseContact
                        size="lg"
                        className="shrink-0 max-sm:w-full [@media(pointer:coarse)]:min-h-11"
                      />
                    </article>
                  </MarketingCard>
                </MarketingReveal>

                <p className="mt-4 flex items-start gap-2.5 text-xs leading-relaxed text-muted-foreground">
                  <span className="mt-0.5 shrink-0 text-brand">
                    <CornerDownRight className="size-4 shrink-0" aria-hidden="true" />
                  </span>
                  <span>{accountTerm(catalog)}</span>
                </p>
              </>
            ) : (
              <p className="text-sm text-muted-foreground">
                {pricing.error ? "Plan pricing is unavailable." : "Loading plans…"}
              </p>
            )}
          </div>
        </section>

        <FinalCta
          mascot
          title={
            <>
              Choose a plan <em>and start deploying.</em>
            </>
          }
          body="Workload usage draws from your account balance. Paid plans include monthly usage credit."
        />
      </main>
    </MarketingLayout>
  );
}

function PlanLimit({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex items-baseline justify-between gap-3 border-b border-border/50 py-1.5 last:border-b-0">
      <dt className="min-w-0 text-muted-foreground">{label}</dt>
      <dd className="min-w-0 text-right font-mono text-xs font-medium">{value}</dd>
    </div>
  );
}

function MeterToggle({
  meter,
  onChange,
  controls,
  disabled,
}: {
  meter: Meter;
  onChange: (next: Meter) => void;
  controls: string;
  disabled: boolean;
}) {
  return (
    <fieldset className="shrink-0" disabled={disabled}>
      <legend className="sr-only">Read every rate per hour or per second</legend>
      <MarketingCard surface="inset" className="flex p-1">
        {meters.map((option) => (
          <label className="cursor-pointer" key={option.value}>
            <input
              aria-controls={controls}
              checked={option.value === meter}
              className="peer sr-only"
              name="rate-meter"
              onChange={() => onChange(option.value)}
              type="radio"
              value={option.value}
            />
            <span className="inline-flex min-h-8 items-center rounded-md px-3.5 text-xs font-medium text-muted-foreground transition-colors hover:text-foreground peer-checked:bg-brand peer-checked:font-semibold peer-checked:text-brand-foreground peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-brand [@media(pointer:coarse)]:min-h-11">
              {option.label}
            </span>
          </label>
        ))}
      </MarketingCard>
    </fieldset>
  );
}
