import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Plus, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { CopyId } from "@/components/shared/CopyId";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { OpenLink } from "@/components/shared/OpenLink";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import type { Schemas } from "@/lib/api/client";
import {
  customDomainsQueryOptions,
  createCustomDomain,
  deleteCustomDomain,
} from "@/lib/queries/domains";
import { billingAccountQueryOptions } from "@/lib/queries/billing";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

type Domain = Schemas["Domain"];

export function DomainSettings({ onUpgrade }: { onUpgrade: () => void }) {
  const queryClient = useQueryClient();
  const [hostname, setHostname] = useState("");
  const [failure, setFailure] = useState<string | null>(null);
  const domains = useInfiniteQuery(customDomainsQueryOptions());
  const billing = useQuery(billingAccountQueryOptions());

  const invalidate = () => queryClient.invalidateQueries({ queryKey: accountQueryKeys.domains() });

  const register = useMutation({
    mutationFn: (value: string) => createCustomDomain(value),
    onSuccess: () => {
      setHostname("");
      setFailure(null);
      void invalidate();
    },
    onError: (error: Error) => setFailure(error.message),
  });

  const remove = useMutation({
    mutationFn: (value: string) => deleteCustomDomain(value),
    onSuccess: () => {
      setFailure(null);
      void invalidate();
    },
    onError: (error: Error) => setFailure(error.message),
  });

  const pending = register.isPending || remove.isPending;
  const list = selectInfiniteList(domains.data, domains.hasNextPage, (domain) => domain.id);
  const rows = list.items;
  const customDomainsEnabled = billing.data?.entitlements?.custom_domains ?? false;

  return (
    <Panel
      pending={domains.isPending}
      title="Domains"
      className="min-h-0 flex-1"
      headerClassName="flex-wrap"
      contentClassName="flex flex-col overflow-y-auto"
      action={
        billing.isPending || billing.error ? null : customDomainsEnabled ? (
          <form
            className="flex w-full min-w-0 items-center gap-2 sm:w-auto"
            onSubmit={(event) => {
              event.preventDefault();
              if (hostname.trim()) register.mutate(hostname);
            }}
          >
            <Input
              value={hostname}
              onChange={(event) => setHostname(event.target.value)}
              placeholder="app.acme.com"
              aria-label="Domain to create"
              className="h-8 min-w-0 flex-1 sm:w-56"
              disabled={pending}
            />
            <Button
              pending={register.isPending}
              icon={<Plus />}
              size="sm"
              type="submit"
              disabled={pending || !hostname.trim()}
            >
              Create
            </Button>
          </form>
        ) : (
          <Button size="sm" onClick={onUpgrade} disabled={billing.isPending}>
            Upgrade to Team
          </Button>
        )
      }
    >
      {billing.error || (domains.error && !domains.isFetchNextPageError) ? (
        <ApiErrorNotice
          error={billing.error ?? domains.error}
          title="Could not load domains"
          compact
          className="border-b border-border/80"
        />
      ) : (
        <ActionError error={failure} className="border-b border-border/80 px-4 py-2" />
      )}
      {domains.isPending || billing.isPending ? (
        <RowsSkeleton rows={2} height="h-8" />
      ) : rows.length === 0 ? (
        <PanelEmpty
          message="No domains yet"
          detail={
            customDomainsEnabled
              ? "Create one to use it for your workloads."
              : "Custom domains require the Team plan. Workloads still have platform hostnames."
          }
          className="flex-1 p-4"
        />
      ) : (
        <>
          <ul className="divide-y divide-border/80">
            {rows.map((domain) => (
              <DomainRow
                key={domain.id}
                domain={domain}
                disabled={pending}
                removing={remove.isPending && remove.variables === domain.hostname}
                onRemove={() => remove.mutate(domain.hostname)}
              />
            ))}
          </ul>
          <InfiniteScrollBoundary
            nextCursor={list.nextCursor}
            query={domains}
            resourceLabel="domains"
          />
        </>
      )}
    </Panel>
  );
}

function DomainRow({
  domain,
  disabled,
  removing,
  onRemove,
}: {
  domain: Domain;
  disabled: boolean;
  removing: boolean;
  onRemove: () => void;
}) {
  return (
    <li className="flex items-start justify-between gap-3 px-4 py-2.5">
      <div className="min-w-0">
        <div className="flex items-center gap-2">
          <span className="truncate text-sm text-foreground">{domain.hostname}</span>
          <StatusChip status={domain.phase} />
        </div>
        {domain.phase !== "ready" && domain.cname_target ? (
          <DnsInstructions domain={domain} />
        ) : null}
        <ActionError error={domain.error_message} className="mt-0.5" />
      </div>
      <div className="flex shrink-0 items-center gap-1">
        {domain.phase === "ready" ? (
          <OpenLink url={`https://${domain.hostname}`} label={domain.hostname} />
        ) : null}
        <ConfirmButton
          label={`Delete ${domain.hostname}`}
          icon={Trash2}
          disabled={disabled && !removing}
          pending={removing}
          onConfirm={onRemove}
        />
      </div>
    </li>
  );
}

function DnsInstructions({ domain }: { domain: Domain }) {
  return (
    <div className="mt-1.5 space-y-1.5">
      <p className="text-2xs text-muted-foreground">
        Add this record with your DNS provider. Changes may take a few minutes.
      </p>
      <dl className="grid grid-cols-[3.5rem_minmax(0,1fr)] items-center gap-x-2 gap-y-1">
        <dt className="text-2xs text-muted-foreground">Type</dt>
        <dd className="font-mono text-2xs text-foreground">CNAME</dd>
        <dt className="text-2xs text-muted-foreground">Name</dt>
        <dd>
          <CopyId value={domain.hostname} label="record name" />
        </dd>
        <dt className="text-2xs text-muted-foreground">Target</dt>
        <dd>
          <CopyId value={domain.cname_target} label="record target" />
        </dd>
      </dl>
      {domain.required_records.length > 0 ? (
        <div className="space-y-1">
          <p className="text-2xs text-muted-foreground">
            {domain.required_records.length === 1
              ? "Add this record to verify domain ownership:"
              : "Add these records to verify domain ownership:"}
          </p>
          {domain.required_records.map((record) => (
            <dl
              key={`${record.type}:${record.name}:${record.value}`}
              className="grid grid-cols-[3.5rem_minmax(0,1fr)] items-center gap-x-2 gap-y-1"
            >
              <dt className="text-2xs text-muted-foreground">Type</dt>
              <dd className="font-mono text-2xs text-foreground">{record.type}</dd>
              <dt className="text-2xs text-muted-foreground">Name</dt>
              <dd>
                <CopyId value={record.name} label="record name" />
              </dd>
              <dt className="text-2xs text-muted-foreground">Value</dt>
              <dd>
                <CopyId value={record.value} label="record value" />
              </dd>
            </dl>
          ))}
        </div>
      ) : null}
    </div>
  );
}
