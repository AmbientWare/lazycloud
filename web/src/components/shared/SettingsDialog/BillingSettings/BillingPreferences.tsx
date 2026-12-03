import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useId, useState } from "react";

import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { CENTS_PER_DOLLAR, dollarsToCents, formatCostNanos, NANOS_PER_DOLLAR } from "@/lib/money";
import {
  billingAccountQueryOptions,
  resumeAutomaticReload,
  saveBillingPreferences,
} from "@/lib/queries/billing";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

import { AmountSelect } from "./AmountSelect";

export function BillingPreferences({ paymentMethodOnFile }: { paymentMethodOnFile: boolean }) {
  const query = useQuery(billingAccountQueryOptions({ balance: true }));
  if (query.isPending) return <Skeleton className="h-24 w-full" />;
  if (query.error)
    return (
      <ApiErrorNotice
        error={query.error}
        title="Could not load spending controls"
        className="p-0"
      />
    );
  return <PreferencesForm account={query.data} paymentMethodOnFile={paymentMethodOnFile} />;
}

function PreferencesForm({
  account,
  paymentMethodOnFile,
}: {
  account: Schemas["BillingAccount"];
  paymentMethodOnFile: boolean;
}) {
  const queryClient = useQueryClient();
  const pricing = useQuery(pricingCatalogQueryOptions());
  const { preferences, automatic_reload: reload, usage_budget: budget } = account;
  const id = useId();
  const [draft, setDraft] = useState<{
    enabled?: boolean;
    threshold?: string;
    amount?: string;
    usageLimit?: string;
  }>({});
  const enabled = draft.enabled ?? preferences.reload_enabled;
  const threshold =
    draft.threshold ?? String(preferences.reload_threshold_cents / CENTS_PER_DOLLAR);
  const amount = draft.amount ?? String(preferences.reload_amount_cents / CENTS_PER_DOLLAR);
  const usageLimit =
    draft.usageLimit ??
    (preferences.monthly_usage_limit_nanos === undefined
      ? ""
      : String(preferences.monthly_usage_limit_nanos / NANOS_PER_DOLLAR));
  const thresholdCents = dollarsToCents(threshold);
  const amountCents = dollarsToCents(amount);
  const usageLimitNanos =
    usageLimit === ""
      ? undefined
      : (dollarsToCents(usageLimit) * NANOS_PER_DOLLAR) / CENTS_PER_DOLLAR;
  const terms = pricing.data?.credit_purchase;
  const valid =
    terms &&
    thresholdCents >= 0 &&
    thresholdCents <= terms.maximum_cents &&
    amountCents >= terms.minimum_cents &&
    amountCents <= terms.maximum_cents &&
    (usageLimitNanos === undefined ||
      (Number.isSafeInteger(usageLimitNanos) && usageLimitNanos >= 0));
  const dirty =
    enabled !== preferences.reload_enabled ||
    thresholdCents !== preferences.reload_threshold_cents ||
    amountCents !== preferences.reload_amount_cents ||
    usageLimitNanos !== preferences.monthly_usage_limit_nanos;
  const save = useMutation({
    mutationFn: saveBillingPreferences,
    onSuccess: (value) => {
      queryClient.setQueryData(accountQueryKeys.billing(), value);
      setDraft({});
    },
  });
  const resume = useMutation({
    mutationFn: resumeAutomaticReload,
    onSuccess: (value) => queryClient.setQueryData(accountQueryKeys.billing(), value),
  });
  const busy = save.isPending || resume.isPending;
  const error = save.error ?? resume.error ?? pricing.error;

  return (
    <form
      className="content-transition space-y-2"
      onSubmit={(event) => {
        event.preventDefault();
        if (valid && dirty && !busy)
          save.mutate({
            reload_enabled: enabled,
            reload_threshold_cents: thresholdCents,
            reload_amount_cents: amountCents,
            monthly_usage_limit_nanos: usageLimitNanos,
          });
      }}
    >
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="min-w-0 space-y-2">
          <label className="flex items-center gap-2 text-sm font-medium">
            <Checkbox
              checked={enabled}
              disabled={busy || (!paymentMethodOnFile && !enabled)}
              onCheckedChange={(value) => {
                setDraft({ ...draft, enabled: value === true });
                save.reset();
              }}
            />
            Automatic reload
          </label>
          <div className="grid grid-cols-2 gap-3">
            {[
              {
                name: "threshold",
                label: "When balance reaches, USD",
                value: threshold,
                presets: [0, 5, 10, 20, 50, 100],
                minimum: 0,
              },
              {
                name: "amount",
                label: "Add, USD",
                value: amount,
                presets: [5, 10, 20, 50, 100, 250, 500, 1000],
                minimum: terms ? terms.minimum_cents / CENTS_PER_DOLLAR : undefined,
              },
            ].map((field) => (
              <div key={field.name} className="flex min-w-0 flex-col gap-1">
                <label
                  htmlFor={`${id}-${field.name}`}
                  className="flex-1 text-xs text-muted-foreground"
                >
                  {field.label}
                </label>
                <AmountSelect
                  id={`${id}-${field.name}`}
                  label={field.label}
                  value={field.value}
                  presets={field.presets}
                  minimum={field.minimum}
                  maximum={terms ? terms.maximum_cents / CENTS_PER_DOLLAR : undefined}
                  disabled={busy || !paymentMethodOnFile}
                  onChange={(value) => {
                    setDraft({ ...draft, [field.name]: value });
                    save.reset();
                  }}
                />
              </div>
            ))}
          </div>
          {reload.pause_reason ? (
            <div className="space-y-2">
              <p role="status" className="text-xs text-warning">
                Reload paused.{" "}
                {reload.pause_reason === "action_required"
                  ? "Your bank needs authentication. Add credit through checkout or update your card."
                  : "Your payment was declined. Update your card before resuming."}
              </p>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={busy || !paymentMethodOnFile || !preferences.reload_enabled}
                pending={resume.isPending}
                onClick={() => resume.mutate()}
              >
                Resume reload
              </Button>
            </div>
          ) : reload.pending_purchase_id ? (
            <p role="status" className="text-xs">
              An automatic payment is processing.
            </p>
          ) : null}
        </div>
        <div className="min-w-0 space-y-2 border-t border-border pt-4 sm:border-t-0 sm:border-l sm:pt-0 sm:pl-4">
          <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
            <label htmlFor={`${id}-usageLimit`} className="text-sm font-medium">
              Monthly usage limit, USD
            </label>
            <span className="text-xs text-muted-foreground">
              {formatCostNanos(budget.spent_nanos)} used this month
            </span>
          </div>
          <AmountSelect
            id={`${id}-usageLimit`}
            label="Monthly usage limit, USD"
            value={usageLimit}
            presets={[0, 25, 50, 100, 250, 500, 1000]}
            allowNoLimit
            disabled={busy}
            onChange={(value) => {
              setDraft({ ...draft, usageLimit: value });
              save.reset();
            }}
          />
        </div>
      </div>
      <div className="flex flex-wrap items-center justify-end gap-3 border-t border-border pt-2">
        <ActionError error={error} className="mr-auto" />
        {save.isSuccess ? (
          <p role="status" className="text-sm text-muted-foreground">
            Changes saved.
          </p>
        ) : null}
        <Button
          type="submit"
          size="sm"
          disabled={!valid || !dirty || busy}
          pending={save.isPending}
        >
          Save changes
        </Button>
      </div>
    </form>
  );
}
