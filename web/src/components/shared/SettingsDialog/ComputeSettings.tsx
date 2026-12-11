import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Cloud, CloudCog, Plus, Server, Trash2 } from "lucide-react";

import {
  awsConnectionIsRemoving,
  awsConnectionIsUsable,
  awsConnectionPresentation,
  awsSetupStep,
} from "./AwsConnectionDialog/lifecycle";
import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { CapacityBadge, LifecycleChip } from "@/components/shared/LifecycleChip";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { countLabel, formatCpu, humanize, formatMemoryMib } from "@/lib/format";
import {
  awsConnectionQueryOptions,
  computeSummaryQueryOptions,
  connectionMachinesQueryOptions,
  machinesQueryOptions,
  removeMachine,
} from "@/lib/queries/compute";
import { billingAccountQueryOptions } from "@/lib/queries/billing";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { useWorkspace } from "@/lib/workspace-context";

import { AwsConnectionDialog } from "./AwsConnectionDialog";
import { JoinMachineDialog } from "./JoinMachineDialog";
import { EditMachineWorkspacesDialog } from "./MachineWorkspaces";

type AwsConnection = Schemas["AwsConnection"];
type ComputeInstance = Schemas["ComputeInstance"];
type Machine = Schemas["Machine"];

export function ComputeSettings({ onUpgrade }: { onUpgrade: () => void }) {
  const { workspace } = useWorkspace();
  const connection = useQuery(awsConnectionQueryOptions());
  const billing = useQuery(billingAccountQueryOptions());
  const instances = useQuery(connectionMachinesQueryOptions());
  const summary = useQuery(computeSummaryQueryOptions(workspace.name));
  const machines = useQuery(machinesQueryOptions());
  const [expandedProvider, setExpandedProvider] = useState<"aws" | null>(null);
  const [awsDialogOpen, setAwsDialogOpen] = useState(false);
  const [joinDialogOpen, setJoinDialogOpen] = useState(false);
  const [editingMachine, setEditingMachine] = useState<Machine | null>(null);
  const [removingMachine, setRemovingMachine] = useState<Machine | null>(null);
  const loadError = connection.error ?? instances.error ?? summary.error;

  if (connection.isPending || instances.isPending || summary.isPending || billing.isPending) {
    return <SettingsSkeleton />;
  }

  if (loadError) {
    return (
      <Panel title="Compute" className="min-h-0 flex-1">
        <ApiErrorNotice error={loadError} title="Could not load compute" />
      </Panel>
    );
  }

  const awsInstances = instances.data?.instances ?? [];
  const counts = summary.data?.instances ?? { total: 0, ready: 0, pending: 0, degraded: 0 };
  const selfHostedMachines = machines.data?.machines ?? [];

  return (
    <div className="flex min-h-full flex-col gap-4 sm:min-h-0 sm:flex-1 sm:overflow-hidden">
      <ConnectedCloudsPanel
        connection={connection.data ?? null}
        instances={awsInstances}
        counts={counts}
        expanded={expandedProvider === "aws"}
        onToggle={() => setExpandedProvider((current) => (current === "aws" ? null : "aws"))}
        onManageAws={() => setAwsDialogOpen(true)}
        connectedCloudEnabled={billing.data?.entitlements?.connected_cloud ?? false}
        billingError={billing.error}
        onUpgrade={onUpgrade}
      />
      <SelfHostedPanel
        machines={selfHostedMachines}
        loading={machines.isPending}
        error={machines.error}
        onJoin={() => setJoinDialogOpen(true)}
        onEditWorkspaces={setEditingMachine}
        onRemove={setRemovingMachine}
      />
      <AwsConnectionDialog
        connection={connection.data ?? null}
        open={awsDialogOpen}
        onOpenChange={setAwsDialogOpen}
      />
      <JoinMachineDialog open={joinDialogOpen} onOpenChange={setJoinDialogOpen} />
      <EditMachineWorkspacesDialog
        machine={editingMachine}
        onOpenChange={(open) => {
          if (!open) setEditingMachine(null);
        }}
      />
      {removingMachine ? (
        <RemoveMachineDialog machine={removingMachine} onClose={() => setRemovingMachine(null)} />
      ) : null}
    </div>
  );
}

function ConnectedCloudsPanel({
  connection,
  instances,
  counts,
  expanded,
  onToggle,
  onManageAws,
  connectedCloudEnabled,
  billingError,
  onUpgrade,
}: {
  connection: AwsConnection | null;
  instances: ComputeInstance[];
  counts: Schemas["ComputeSummary"]["instances"];
  expanded: boolean;
  onToggle: () => void;
  onManageAws: () => void;
  connectedCloudEnabled: boolean;
  billingError: Error | null;
  onUpgrade: () => void;
}) {
  const usable = connection ? awsConnectionIsUsable(connection) : false;
  return (
    <Panel
      title="Connected clouds"
      action={
        <ConnectAwsButton
          connection={connection}
          connectedCloudEnabled={connectedCloudEnabled}
          billingError={billingError}
          onConnect={onManageAws}
          onUpgrade={onUpgrade}
        />
      }
      className="min-h-56 shrink-0 sm:min-h-0 sm:flex-1"
      contentClassName="overflow-y-auto"
    >
      {!connection ? (
        <PanelEmpty
          icon={CloudCog}
          message="No connected clouds"
          detail={
            billingError
              ? billingError.message
              : connectedCloudEnabled
                ? "Connect AWS to run workloads in your account."
                : "Connected cloud accounts are available on the Business plan."
          }
          className="min-h-full p-4"
        />
      ) : (
        <div>
          <CloudProviderRow
            connection={connection}
            instances={instances}
            counts={counts}
            expanded={expanded && usable}
            onToggle={onToggle}
            onManage={onManageAws}
          />
          {expanded && usable ? (
            <div
              role="region"
              aria-label="AWS connection details"
              className="border-t border-border bg-background/35"
            >
              <CloudInstances instances={instances} />
            </div>
          ) : null}
        </div>
      )}
    </Panel>
  );
}

function ConnectAwsButton({
  connection,
  connectedCloudEnabled,
  billingError,
  onConnect,
  onUpgrade,
}: {
  connection: AwsConnection | null;
  connectedCloudEnabled: boolean;
  billingError: Error | null;
  onConnect: () => void;
  onUpgrade: () => void;
}) {
  if (connection || billingError) return null;
  if (!connectedCloudEnabled) {
    return (
      <Button size="sm" onClick={onUpgrade}>
        Upgrade to Business
      </Button>
    );
  }
  return (
    <Button size="sm" className="whitespace-nowrap" icon={<Plus />} onClick={onConnect}>
      Connect AWS
    </Button>
  );
}

function CloudProviderRow({
  connection,
  instances,
  counts,
  expanded,
  onToggle,
  onManage,
}: {
  connection: AwsConnection;
  instances: ComputeInstance[];
  counts: Schemas["ComputeSummary"]["instances"];
  expanded: boolean;
  onToggle: () => void;
  onManage: () => void;
}) {
  const { ready, pending } = counts;
  const presentation = awsConnectionPresentation(connection);
  const usable = awsConnectionIsUsable(connection);
  const removing = awsConnectionIsRemoving(connection);
  const actionLabel = connectionActionLabel(connection);
  const settingUp = !connection.active_authorization && awsSetupStep(connection) !== null;

  return (
    <div className="interactive-row group grid min-w-0 gap-3 px-4 py-3 sm:grid-cols-[minmax(15rem,1fr)_auto_minmax(9rem,auto)_auto] sm:items-center">
      <button
        type="button"
        aria-expanded={usable ? expanded : undefined}
        disabled={!usable}
        className="flex min-w-0 items-center gap-3 text-left outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-default"
        onClick={onToggle}
      >
        <span className="flex size-4 shrink-0 items-center justify-center">
          {usable ? <DisclosureChevron open={expanded} /> : null}
        </span>
        <span className="flex min-w-0 items-center gap-3">
          <span className="flex size-9 shrink-0 items-center justify-center border border-border bg-muted/30 text-brand">
            <Cloud className="size-4" aria-hidden="true" />
          </span>
          <span className="min-w-0">
            <span className="block text-sm font-medium">Amazon Web Services</span>
            <span className="font-mono mt-0.5 block truncate text-2xs text-muted-foreground">
              {connection.account_id}
            </span>
          </span>
        </span>
      </button>
      <span className="sm:justify-self-end">
        <StatusChip status={presentation.label} live={presentation.live} />
      </span>
      {usable ? (
        <span className="min-w-24 text-left sm:text-right">
          <span className="font-mono block text-xs text-foreground">
            {countLabel(instances.length, "instance")}
          </span>
          <span className="mt-0.5 block text-2xs text-muted-foreground">
            {ready} ready{pending > 0 ? ` · ${pending} pending` : ""}
          </span>
        </span>
      ) : settingUp ? (
        <span />
      ) : (
        <span className="max-w-72 text-xs leading-5 text-muted-foreground sm:text-right">
          {connection.detail}
        </span>
      )}
      {actionLabel && !removing ? (
        <Button type="button" variant="outline" size="sm" onClick={onManage}>
          {actionLabel}
        </Button>
      ) : (
        <span />
      )}
    </div>
  );
}

function CloudInstances({ instances }: { instances: ComputeInstance[] }) {
  return (
    <section className="min-w-0 p-4">
      {instances.length === 0 ? (
        <PanelEmpty message="No AWS instances running" className="border-y border-border p-4" />
      ) : (
        <ul
          aria-label="AWS compute instances"
          className="divide-y divide-border border-y border-border"
        >
          {instances.map((instance) => (
            <li
              key={instance.id}
              className="interactive-row grid gap-2 px-3 py-3 sm:grid-cols-[minmax(10rem,1fr)_auto_auto] sm:items-center"
            >
              <div className="min-w-0">
                <code className="font-mono block truncate text-xs">
                  {instance.instance_id || instance.id}
                </code>
                <p className="mt-0.5 truncate text-2xs text-muted-foreground">
                  {[
                    instance.instance_type || "AWS instance",
                    instance.availability_zone || instance.region,
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                </p>
                <p
                  className="mt-0.5 truncate text-2xs text-muted-foreground"
                  title={instance.lifecycle_message}
                >
                  {instance.lifecycle === "failed" && instance.lifecycle_failure
                    ? `${humanize(instance.lifecycle_failure)}: ${instance.lifecycle_message}`
                    : instance.lifecycle_message}
                </p>
              </div>
              <span className="flex flex-wrap items-center gap-1.5">
                <LifecycleChip lifecycle={instance.lifecycle} />
                <CapacityBadge
                  lifecycle={instance.lifecycle}
                  connected={instance.connected}
                  capacityState={instance.capacity_state}
                />
              </span>
              <div className="text-left text-2xs text-muted-foreground sm:text-right">
                <p className="font-mono text-foreground">
                  {formatCpu(instance.cpu_millicores)} · {formatMemoryMib(instance.memory_mb)}
                </p>
                <LiveRelativeTime value={instance.launched_at ?? instance.created_at} />
              </div>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function SelfHostedPanel({
  machines,
  loading,
  error,
  onJoin,
  onEditWorkspaces,
  onRemove,
}: {
  machines: Machine[];
  loading: boolean;
  error: Error | null;
  onJoin: () => void;
  onEditWorkspaces: (machine: Machine) => void;
  onRemove: (machine: Machine) => void;
}) {
  return (
    <Panel
      title="Self-hosted machines"
      pending={loading}
      action={
        <Button size="sm" variant="outline" icon={<Server />} onClick={onJoin}>
          Join machine
        </Button>
      }
      className="min-h-56 shrink-0 sm:min-h-0 sm:flex-1"
      contentClassName="overflow-y-auto"
    >
      {loading ? (
        <RowsSkeleton rows={2} height="h-10" />
      ) : error ? (
        <ApiErrorNotice error={error} title="Could not load self-hosted machines" />
      ) : machines.length === 0 ? (
        <PanelEmpty
          message="No self-hosted machines connected"
          detail="Join a machine to run workloads on your own hardware."
          className="min-h-full p-4"
        />
      ) : (
        <ul aria-label="Self-hosted machines" className="divide-y divide-border">
          {machines.map((machine) => (
            <li
              key={machine.id}
              className="interactive-row grid gap-2 px-4 py-3 sm:grid-cols-[minmax(10rem,1fr)_auto_auto_auto] sm:items-center"
            >
              <div className="min-w-0">
                <code className="font-mono block truncate text-xs">
                  {machine.name || machine.id}
                </code>
                <p
                  className="mt-0.5 truncate text-2xs text-muted-foreground"
                  title={machine.lifecycle_message}
                >
                  {machine.lifecycle === "failed" && machine.lifecycle_failure
                    ? `${humanize(machine.lifecycle_failure)}: ${machine.lifecycle_message}`
                    : machine.lifecycle_message}
                </p>
                <p
                  className="font-mono mt-0.5 truncate text-2xs text-muted-foreground"
                  title={machine.workspaces.join(", ")}
                >
                  {machine.workspaces.length === 0
                    ? "Serves no workspaces"
                    : `Serves ${machine.workspaces.join(", ")}`}
                </p>
              </div>
              <span className="flex flex-wrap items-center gap-1.5">
                <LifecycleChip lifecycle={machine.lifecycle} />
                <CapacityBadge
                  lifecycle={machine.lifecycle}
                  connected={machine.connected}
                  capacityState={machine.capacity_state}
                />
              </span>
              <p className="font-mono text-2xs text-muted-foreground sm:text-right">
                {formatCpu(machine.cpu)} · {formatMemoryMib(machine.memory)}
              </p>
              <span className="flex flex-wrap items-center gap-2">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => onEditWorkspaces(machine)}
                >
                  Workspaces
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  icon={<Trash2 />}
                  aria-label={`Remove ${machine.name || machine.id}`}
                  onClick={() => onRemove(machine)}
                >
                  Remove
                </Button>
              </span>
            </li>
          ))}
        </ul>
      )}
    </Panel>
  );
}

function RemoveMachineDialog({ machine, onClose }: { machine: Machine; onClose: () => void }) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => removeMachine(machine.id),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: accountQueryKeys.compute.machines() });
      onClose();
    },
  });
  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Remove ${machine.name || machine.id}?`}
      description={
        machine.lifecycle === "requested"
          ? "Its install command stops working. Generate a new one to join the host."
          : "Its containers stop and their running tasks retry elsewhere. The host's credential is revoked, so the agent on it stops. Join the host again to bring it back."
      }
      confirmLabel="Remove machine"
      icon={<Trash2 />}
      pending={remove.isPending}
      error={remove.error}
      onConfirm={() => remove.mutate()}
    />
  );
}

function SettingsSkeleton() {
  return (
    <div className="flex min-h-full flex-col gap-4 sm:min-h-0 sm:flex-1 sm:overflow-hidden">
      <Panel pending title="Connected clouds" className="min-h-56 shrink-0 sm:min-h-0 sm:flex-1">
        <RowsSkeleton rows={2} height="h-10" />
      </Panel>
      <Panel
        pending
        title="Self-hosted machines"
        className="min-h-56 shrink-0 sm:min-h-0 sm:flex-1"
      >
        <RowsSkeleton rows={2} height="h-10" />
      </Panel>
    </div>
  );
}

function connectionActionLabel(connection: AwsConnection): string | null {
  if (connection.available_actions.length === 0) return null;
  switch (connection.active_authorization ? null : awsSetupStep(connection)) {
    case "waiting_for_stack":
      return "Resume setup";
    case "stack_creating":
      return "View";
    case "stack_failed":
      return "Resolve";
    case null:
  }
  if (connection.available_actions.includes("authorize")) return "Resume setup";
  if (
    connection.available_actions.includes("retry") ||
    connection.phase === "degraded" ||
    connection.phase === "action_required"
  ) {
    return "Resolve";
  }
  if (connection.phase === "reconnect_pending" || connection.phase === "retiring_authorization") {
    return "Review";
  }
  return "Manage";
}
