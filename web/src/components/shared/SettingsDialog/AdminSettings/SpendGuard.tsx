import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { OctagonX, Play } from "lucide-react";
import { useState } from "react";

import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import type { Schemas } from "@/lib/api/client";
import { fleetGuardQueryOptions, resumeFleet, setFleetGuard, stopFleet } from "@/lib/queries/spend";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { cn } from "@/lib/utils";

import { dollarsText, limitMicros, usd } from "./amounts";

type Guard = Schemas["FleetGuard"];

const DAY = 24 * 60;

const wrapDay = (minute: number) => ((minute % DAY) + DAY) % DAY;

const toLocal = (utcMinute: number) => wrapDay(utcMinute - new Date().getTimezoneOffset());

const toUtc = (localMinute: number) => wrapDay(localMinute + new Date().getTimezoneOffset());

const timeText = (minute: number) =>
  [Math.floor(minute / 60), minute % 60].map((part) => String(part).padStart(2, "0")).join(":");

function minuteOf(time: string): number | null {
  const [hours, minutes] = time.split(":").map(Number);
  return hours === undefined || minutes === undefined ? null : hours * 60 + minutes;
}

function savedWindow(settings: Schemas["FleetGuardSettings"]) {
  const neverSet = settings.limit_micros === undefined;
  return {
    start: timeText(neverSet ? 0 : toLocal(settings.start_minute_utc)),
    end: timeText(neverSet ? 8 * 60 : toLocal(settings.end_minute_utc)),
  };
}

export function SpendGuard({ alertEmail }: { alertEmail: string | undefined }) {
  const guard = useQuery(fleetGuardQueryOptions());
  if (guard.error && !guard.data) {
    return <ApiErrorNotice error={guard.error} title="Could not load the spend limit" />;
  }
  if (!guard.data) return <Skeleton className="m-4 h-40" />;
  return (
    <section aria-label="Spend limit" className="border-b border-border">
      <GuardForm guard={guard.data} alertEmail={alertEmail} />
    </section>
  );
}

function useGuardMutation<T = void>(mutationFn: (input: T) => Promise<Guard>) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: async (input: T) => {
      await client.cancelQueries({ queryKey: accountQueryKeys.admin.guard() });
      return mutationFn(input);
    },
    onSuccess: (data) => client.setQueryData(accountQueryKeys.admin.guard(), data),
  });
}

function StopControl({ guard }: { guard: Guard }) {
  const [confirming, setConfirming] = useState(false);
  const resume = useGuardMutation(resumeFleet);
  return (
    <div className="flex flex-wrap items-center gap-3">
      {resume.error ? (
        <ActionError error={resume.error} />
      ) : guard.stopped_at ? (
        <span className="text-xs text-destructive" role="status">
          Stopped <LiveRelativeTime value={guard.stopped_at} />
          {guard.stopped_micros === undefined ? null : ` at ${usd(guard.stopped_micros)}`}
        </span>
      ) : null}
      <Button
        type="button"
        size="sm"
        variant={guard.stopped_at ? "default" : "outline"}
        icon={guard.stopped_at ? <Play /> : <OctagonX />}
        pending={resume.isPending}
        onClick={() => (guard.stopped_at ? resume.mutate(undefined) : setConfirming(true))}
      >
        {guard.stopped_at ? "Resume" : "Stop now"}
      </Button>
      {confirming ? <StopDialog onClose={() => setConfirming(false)} /> : null}
    </div>
  );
}

function GuardForm({ guard, alertEmail }: { guard: Guard; alertEmail: string | undefined }) {
  const saved = guard.settings;
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone.replaceAll("_", " ");
  const before = savedWindow(saved);
  const [enabled, setEnabled] = useState(saved.enabled);
  const [start, setStart] = useState(before.start);
  const [end, setEnd] = useState(before.end);
  const [limit, setLimit] = useState(dollarsText(saved.limit_micros));
  const save = useGuardMutation(setFleetGuard);

  const micros = limitMicros(limit);
  const missing = enabled && micros === undefined;
  const changed =
    enabled !== saved.enabled ||
    start !== before.start ||
    end !== before.end ||
    micros !== saved.limit_micros;
  const from = minuteOf(start);
  const to = minuteOf(end);

  return (
    <form
      aria-label="Spend limit"
      className="grid gap-4 p-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (from === null || to === null) return;
        save.mutate({
          enabled,
          limit_micros: micros ?? undefined,
          start_minute_utc: toUtc(from),
          end_minute_utc: toUtc(to),
        });
      }}
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <label className="flex cursor-pointer items-center gap-3">
          <Switch checked={enabled} disabled={save.isPending} onCheckedChange={setEnabled} />
          <span className="text-sm font-medium">Stop LazyCloud at a spend limit</span>
        </label>
        <StopControl guard={guard} />
      </div>

      <div className={cn("grid gap-3 sm:grid-cols-3", !enabled && "opacity-60")}>
        <TimeField label="From" value={start} onChange={setStart} disabled={save.isPending} />
        <TimeField label="To" value={end} onChange={setEnd} disabled={save.isPending} />
        <label className="grid gap-1.5">
          <span className="micro-label">Limit $</span>
          <Input
            inputMode="decimal"
            value={limit}
            disabled={save.isPending}
            placeholder="Amount"
            aria-invalid={micros === null || missing}
            onChange={(event) => setLimit(event.target.value)}
            className="h-8 font-mono"
          />
        </label>
        <DayStrip start={from ?? 0} end={to ?? 0} active={enabled} />
      </div>

      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="min-w-0 flex-1 text-xs text-muted-foreground">
          Times are in {zone}.
          {guard.window_micros !== undefined && saved.limit_micros !== undefined ? (
            <>
              {" "}
              <span className="font-mono text-foreground">{usd(guard.window_micros)}</span> of{" "}
              {usd(saved.limit_micros)} spent in this window.
            </>
          ) : null}
          {enabled && alertEmail === "" ? " Add an alert email below to hear when it stops." : null}
        </p>
        <div className="flex items-center gap-3">
          {save.error ? (
            <ActionError error={save.error} />
          ) : save.isSuccess && !changed ? (
            <span className="text-xs text-muted-foreground" role="status">
              Saved
            </span>
          ) : null}
          <Button
            type="submit"
            size="sm"
            pending={save.isPending}
            disabled={micros === null || missing || from === null || to === null || !changed}
          >
            Save limit
          </Button>
        </div>
      </div>
    </form>
  );
}

function TimeField({
  label,
  value,
  onChange,
  disabled,
}: {
  label: string;
  value: string;
  onChange: (time: string) => void;
  disabled: boolean;
}) {
  return (
    <label className="grid gap-1.5">
      <span className="micro-label">{label}</span>
      <Input
        type="time"
        required
        value={value}
        disabled={disabled}
        aria-invalid={value === ""}
        onChange={(event) => onChange(event.target.value)}
        className="h-8 font-mono"
      />
    </label>
  );
}

function DayStrip({ start, end, active }: { start: number; end: number; active: boolean }) {
  const spans =
    start < end
      ? [[start, end]]
      : [
          [0, end],
          [start, DAY],
        ];
  const percent = (minutes: number) => `${(minutes / DAY) * 100}%`;
  return (
    <div aria-hidden="true" className="sm:col-span-3">
      <div className="relative h-2 bg-muted">
        {spans.map(([from = 0, to = 0], n) => (
          <span
            key={n}
            className={cn("absolute inset-y-0", active ? "bg-brand" : "bg-muted-foreground")}
            style={{ left: percent(from), width: percent(to - from) }}
          />
        ))}
      </div>
      <div className="mt-1 flex justify-between font-mono text-2xs text-muted-foreground">
        {["12 AM", "6 AM", "12 PM", "6 PM", "12 AM"].map((tick, n) => (
          <span key={n}>{tick}</span>
        ))}
      </div>
    </div>
  );
}

function StopDialog({ onClose }: { onClose: () => void }) {
  const stop = useGuardMutation(stopFleet);
  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title="Stop LazyCloud for every customer?"
      description="Every running container stops and new work is refused until you resume. Interrupted tasks queue again. Databases, connected AWS accounts and joined machines keep running."
      confirmLabel="Stop LazyCloud"
      icon={<OctagonX />}
      pending={stop.isPending}
      error={stop.error}
      onConfirm={() => stop.mutate(undefined, { onSuccess: onClose })}
    />
  );
}
