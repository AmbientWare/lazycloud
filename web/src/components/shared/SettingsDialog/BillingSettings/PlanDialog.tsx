import { Check, CreditCard } from "lucide-react";

import { EnterpriseContact } from "@/components/shared/EnterpriseContact";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Notice } from "@/components/shared/Notice";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import type { Schemas } from "@/lib/api/client";
import { planAdditions } from "@/lib/entitlements";
import { countLabel } from "@/lib/format";
import { formatCostNanos } from "@/lib/money";
import { cn } from "@/lib/utils";

import type { BillingSettingsController, PlanOffer } from "./controller";

export function PlanDialog({ controller }: { controller: BillingSettingsController }) {
  return (
    <Dialog
      open={controller.planOpen}
      onOpenChange={(next) => (next ? undefined : controller.closePlan())}
    >
      {controller.planOpen ? <PlanDialogBody controller={controller} /> : null}
    </Dialog>
  );
}

function PlanDialogBody({ controller }: { controller: BillingSettingsController }) {
  const { summary, confirmingChangeTo } = controller;

  return (
    <>
      <DialogContent
        aria-describedby={undefined}
        className="flex max-h-[min(46rem,calc(100svh-2rem))] max-w-3xl flex-col gap-0 overflow-hidden p-0 sm:max-w-3xl"
      >
        <DialogHeader className="shrink-0 border-b border-border bg-muted/20 px-5 py-4 pr-12 text-left">
          <DialogTitle className="text-base">Change plan</DialogTitle>
        </DialogHeader>

        <div className="min-h-0 flex-1 overflow-y-auto p-5">
          {controller.complimentary ? (
            <p className="mb-4 rounded-sm border-l-2 border-border bg-muted/30 px-3 py-2 text-xs">
              Usage on this account is tracked but not billed, so there is no plan to change.
            </p>
          ) : controller.settling ? (
            <p className="mb-4 rounded-sm border-l-2 border-warning bg-warning/5 px-3 py-2 text-xs">
              Your plan change is processing. You can make another change when it finishes.
            </p>
          ) : null}
          {summary?.plan.scheduled_change_at ? (
            <div className="mb-4 space-y-2 rounded-sm border border-border p-3 text-xs">
              <p>
                Your scheduled plan change takes effect{" "}
                <LiveRelativeTime value={summary.plan.scheduled_change_at} upcoming />. Your current
                price and benefits remain active until then.
              </p>
              <Button
                size="sm"
                variant="outline"
                disabled={controller.busy || controller.settling || controller.complimentary}
                onClick={controller.cancelScheduledChange}
              >
                Keep current plan
              </Button>
            </div>
          ) : null}
          {controller.changeError && !confirmingChangeTo ? (
            <Notice tone="danger" className="mb-4">
              {controller.changeError.message}
            </Notice>
          ) : null}
          <div className="grid items-stretch gap-4 sm:grid-cols-3">
            {controller.offers.map((offer, n) => (
              <PlanCard
                key={offer.terms_version}
                offer={offer}
                previous={controller.offers[n - 1]}
                controller={controller}
              />
            ))}
          </div>
          <section className="mt-4 flex flex-col gap-3 rounded-md border border-border bg-card p-4 sm:flex-row sm:items-center sm:justify-between">
            <div className="min-w-0">
              <h3 className="text-base font-semibold">Enterprise</h3>
              <p className="mt-1 text-xs leading-5 text-muted-foreground">
                Need more than {controller.offers.at(-1)?.name ?? "these plans"}? We&apos;ll work
                out limits and a price with you.
              </p>
            </div>
            <EnterpriseContact size="sm" className="shrink-0" />
          </section>
        </div>
      </DialogContent>

      {confirmingChangeTo ? (
        <ChangeConfirmation
          offer={confirmingChangeTo}
          summary={summary}
          pending={controller.changingTo !== null}
          error={controller.changeError}
          onConfirm={controller.confirmChange}
          onCancel={controller.dismissChange}
        />
      ) : null}
    </>
  );
}

function PlanCard({
  offer,
  previous,
  controller,
}: {
  offer: PlanOffer;
  previous: PlanOffer | undefined;
  controller: BillingSettingsController;
}) {
  const current = offer.action === "current";
  const pending = controller.changingTo === offer.terms_version;

  return (
    <section
      className={cn(
        "flex h-full flex-col rounded-md border bg-card p-4",
        current ? "border-brand/70" : "border-border",
      )}
    >
      <div className="flex items-center justify-between gap-3">
        <h3 className="text-base font-semibold">{offer.name}</h3>
        {current ? <span className="text-xs font-medium text-brand">Current</span> : null}
      </div>
      <p className="readout mt-3 text-figure">
        {formatCostNanos(offer.monthly_nanos)}
        <span className="ml-1 font-sans text-xs font-normal text-muted-foreground">/ month</span>
      </p>
      <ul className="mt-4 flex-1 space-y-2 border-t border-border/80 pt-4 text-xs leading-5">
        <PlanPoint>
          {offer.included_nanos > 0
            ? `${formatCostNanos(offer.included_nanos)} usage credit each month`
            : "Pay for usage with prepaid credit"}
        </PlanPoint>
        {previous ? (
          <li className="text-muted-foreground">Everything in {previous.name}, plus</li>
        ) : null}
        {planAdditions(offer.entitlements, previous?.entitlements, controller.seatNanos).map(
          (point) => (
            <PlanPoint key={point.key}>{point.phrase}</PlanPoint>
          ),
        )}
        {offer.terms.map((term) => (
          <PlanPoint key={term}>{term}</PlanPoint>
        ))}
      </ul>
      {!current ? (
        <div className="mt-5 border-t border-border/80 pt-4">
          <Button
            size="sm"
            variant={offer.action === "downgrade" ? "outline" : "default"}
            className="w-full"
            disabled={controller.busy || controller.settling || controller.complimentary}
            pending={pending || (offer.action === "card" && controller.leaving === "card")}
            icon={offer.action === "card" ? <CreditCard /> : undefined}
            onClick={() => controller.choose(offer)}
          >
            {offer.action === "card"
              ? `Add payment method for ${offer.name}`
              : offer.action === "downgrade"
                ? `Move to ${offer.name}`
                : `Switch to ${offer.name}`}
          </Button>
        </div>
      ) : null}
    </section>
  );
}

function PlanPoint({ children }: { children: React.ReactNode }) {
  return (
    <li className="flex gap-2">
      <Check className="mt-0.5 size-3.5 shrink-0 text-positive" aria-hidden="true" />
      <span className="min-w-0">{children}</span>
    </li>
  );
}

function ChangeConfirmation({
  offer,
  summary,
  pending,
  error,
  onConfirm,
  onCancel,
}: {
  offer: PlanOffer;
  summary: Schemas["BillingAccount"] | undefined;
  pending: boolean;
  error: Error | null;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const movingDown = offer.action === "downgrade";

  return (
    <ConfirmDialog
      open
      onCancel={onCancel}
      title={`Move to the ${offer.name} plan?`}
      description={
        movingDown
          ? "The change takes effect at your next renewal. Your current benefits stay active until then."
          : offer.monthly_nanos > 0
            ? "Your payment method will be charged the prorated difference for the rest of this billing period."
            : "Your subscription will switch to these terms without a monthly charge."
      }
      cancelLabel="Keep my plan"
      confirmLabel={`Move to ${offer.name}`}
      destructive={movingDown}
      pending={pending}
      onConfirm={onConfirm}
    >
      <ul className="space-y-2 text-xs leading-5 text-muted-foreground">
        {movingDown ? (
          <>
            <li>
              Your next monthly price will be {formatCostNanos(offer.monthly_nanos)}. This period
              isn&apos;t refunded.
            </li>
            <li>You can cancel the scheduled change before renewal.</li>
            <li>Existing credits keep their original expiry dates.</li>
          </>
        ) : (
          <li>
            Future months cost {formatCostNanos(offer.monthly_nanos)} and include{" "}
            {formatCostNanos(offer.included_nanos)} of usage credit.
          </li>
        )}
        {summary ? (
          <li>
            Your limits change {movingDown ? "at renewal" : "after payment succeeds"} to{" "}
            {countLabel(offer.entitlements.max_concurrent_cpu_containers, "CPU container")} and{" "}
            {countLabel(offer.entitlements.max_concurrent_gpus, "GPU card")} at once.
          </li>
        ) : null}
        <li>Your workloads keep running and usage remains billable.</li>
      </ul>
      {error ? (
        <Notice tone="danger" className="mt-3">
          {error.message}
        </Notice>
      ) : null}
    </ConfirmDialog>
  );
}
