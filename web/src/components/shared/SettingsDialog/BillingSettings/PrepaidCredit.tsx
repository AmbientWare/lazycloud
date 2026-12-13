import { useId, useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { billingAccountQueryOptions, purchaseCredit } from "@/lib/queries/billing";
import { CENTS_PER_DOLLAR, dollarsToCents, formatCostNanos } from "@/lib/money";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";

import type { Schemas } from "@/lib/api/client";

import { AmountSelect } from "./AmountSelect";

const CREDIT_LABELS: Record<Schemas["CreditKind"], string> = {
  trial: "trial credit",
  subscription: "plan credit",
  purchased: "purchased credit",
};

export function PrepaidCredit({ paymentMethodOnFile }: { paymentMethodOnFile: boolean }) {
  const pricing = useQuery(pricingCatalogQueryOptions());
  const balance = useQuery(billingAccountQueryOptions({ balance: true }));
  const [amount, setAmount] = useState<string | null>(null);
  const [requestKey, setRequestKey] = useState(() => crypto.randomUUID());
  const inputId = useId();
  const purchase = useMutation({ mutationFn: purchaseCredit });
  const terms = pricing.data?.credit_purchase;
  const dollars = amount ?? (terms ? String(terms.minimum_cents / CENTS_PER_DOLLAR) : "");
  const cents = dollarsToCents(dollars);
  const valid =
    paymentMethodOnFile && terms && cents >= terms.minimum_cents && cents <= terms.maximum_cents;

  return (
    <section
      className="grid gap-3 sm:grid-cols-2 sm:items-start sm:gap-4"
      aria-label="Prepaid credit"
    >
      <div className="min-w-0">
        <h3 className="text-sm font-medium">Available balance</h3>
        {balance.data ? (
          <p className="content-transition readout mt-1 text-figure" aria-live="polite">
            {formatCostNanos(balance.data.balance_nanos)}
          </p>
        ) : balance.isPending ? (
          <Skeleton className="my-2 h-8 w-28" aria-label="Loading balance" />
        ) : null}
        {balance.data && balance.data.balance_nanos <= 0 ? (
          <p className="mt-1 text-xs text-destructive">
            Add credit to resume work. New credit covers any negative balance first.
          </p>
        ) : null}
        {balance.data && balance.data.credits.length > 0 ? (
          <ul className="mt-2 space-y-1 text-xs text-muted-foreground" aria-label="Credits">
            {balance.data.credits.map((credit) => (
              <li key={`${credit.kind}-${credit.effective_at}`} className="flex gap-1.5">
                <span className="readout text-foreground">
                  {formatCostNanos(credit.remaining_nanos)}
                </span>
                <span>{CREDIT_LABELS[credit.kind]}</span>
                <span aria-hidden="true">·</span>
                {credit.expires_at ? (
                  <span>
                    expires <LiveRelativeTime value={credit.expires_at} upcoming />
                  </span>
                ) : (
                  <span>never expires</span>
                )}
              </li>
            ))}
          </ul>
        ) : null}
      </div>
      <form
        className="flex min-w-0 flex-col gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          if (valid && balance.data && !purchase.isPending) {
            purchase.mutate({ requestKey, amountCents: cents });
          }
        }}
      >
        <label htmlFor={inputId} className="text-sm font-medium">
          Amount in USD
        </label>
        <div className="flex items-start gap-2">
          <AmountSelect
            id={inputId}
            label="Amount in USD"
            value={dollars}
            presets={[5, 10, 20, 50, 100, 250, 500, 1000]}
            minimum={terms ? terms.minimum_cents / CENTS_PER_DOLLAR : undefined}
            maximum={terms ? terms.maximum_cents / CENTS_PER_DOLLAR : undefined}
            disabled={!paymentMethodOnFile || !terms || purchase.isPending}
            onChange={(value) => {
              setAmount(value);
              setRequestKey(crypto.randomUUID());
              purchase.reset();
            }}
          />
          <Button
            type="submit"
            className="shrink-0"
            disabled={!valid || !balance.data}
            pending={purchase.isPending}
          >
            Add credits
          </Button>
        </div>
        <ActionError error={purchase.error ?? pricing.error ?? balance.error} />
        {purchase.data && !purchase.data.checkout_url ? (
          <p role="status" className="text-sm">
            {purchase.data.status === "succeeded"
              ? "Credit added."
              : `Payment ${purchase.data.status.replace("_", " ")}.`}
          </p>
        ) : null}
      </form>
    </section>
  );
}
