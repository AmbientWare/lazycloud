import type { ReactNode } from "react";

import { EnterpriseContact } from "@/components/shared/EnterpriseContact";
import type { Schemas } from "@/lib/api/client";
import { planAdditions } from "@/lib/entitlements";
import { formatWholeDollars } from "@/lib/money";
import { cn } from "@/lib/utils";

const frame = "surface-frame min-w-0 overflow-hidden rounded-md border p-4 sm:p-5";

export function PlanCards<Plan extends Schemas["PublishedPlan"]>({
  plans,
  seatNanos,
  isCurrent,
  action,
}: {
  plans: readonly Plan[];
  seatNanos: number;
  isCurrent?: (plan: Plan) => boolean;
  action: (plan: Plan) => ReactNode;
}) {
  return (
    <div className="@container">
      <div className="grid grid-cols-1 gap-4 @4xl:grid-cols-3">
        {plans.map((plan, n) => (
          <PlanCard
            key={plan.terms_version}
            plan={plan}
            previous={plans[n - 1]}
            seatNanos={seatNanos}
            current={isCurrent?.(plan) ?? false}
            action={action(plan)}
          />
        ))}
      </div>
      <article
        className={cn(
          frame,
          "mt-4 flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between sm:gap-8",
        )}
      >
        <div className="min-w-0">
          <h3 className="text-xl font-medium tracking-tight">Enterprise</h3>
          <p className="mt-1.5 max-w-prose text-sm leading-relaxed text-muted-foreground">
            For teams that need more than {plans.at(-1)?.name} allows. Tell us the containers, GPUs
            and regions you need, and we&apos;ll work out limits and a price with you.
          </p>
        </div>
        <EnterpriseContact
          size="lg"
          className="shrink-0 max-sm:w-full [@media(pointer:coarse)]:min-h-11"
        />
      </article>
    </div>
  );
}

function PlanCard({
  plan,
  previous,
  seatNanos,
  current,
  action,
}: {
  plan: Schemas["PublishedPlan"];
  previous: Schemas["PublishedPlan"] | undefined;
  seatNanos: number;
  current: boolean;
  action: ReactNode;
}) {
  return (
    <article className={cn(frame, "flex flex-col", current && "border-brand/70")}>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h3 className="text-xl font-medium tracking-tight">{plan.name}</h3>
        <p className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
          <span className="text-4xl font-medium tracking-tight tabular-nums">
            {formatWholeDollars(plan.monthly_nanos)}
          </span>
          <span className="text-xs text-muted-foreground">per month</span>
        </p>
      </div>
      <dl className="surface-raised my-4 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 overflow-hidden rounded-md border px-3 py-2.5 text-sm">
        <dt className="text-muted-foreground">Monthly usage credit</dt>
        <dd className="font-mono font-medium text-brand">
          {formatWholeDollars(plan.included_nanos)}
        </dd>
      </dl>
      <div className="surface-inset overflow-hidden rounded-md border px-3 py-1 text-sm [--surface-grain-blend:soft-light]">
        {previous ? (
          <p className="border-b border-border/50 py-1.5 text-muted-foreground">
            Everything in {previous.name}, plus
          </p>
        ) : null}
        <dl>
          {planAdditions(plan.entitlements, previous?.entitlements, seatNanos).map((point) => (
            <div
              key={point.key}
              className="flex items-baseline justify-between gap-3 border-b border-border/50 py-1.5 last:border-b-0"
            >
              <dt className="min-w-0 text-muted-foreground">{point.label}</dt>
              <dd className="min-w-0 text-right font-mono text-xs font-medium">{point.figure}</dd>
            </div>
          ))}
        </dl>
      </div>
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
      <div className="mt-3">{action}</div>
    </article>
  );
}
