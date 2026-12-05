import { Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import type { Schemas } from "@/lib/api/client";

import { TimeCell } from "../TimeCell";

import { useConnectedAppsController, type ConnectedAppsController } from "./controller";

export function ConnectedApps() {
  const controller = useConnectedAppsController();

  return (
    <Panel pending={controller.isLoading} title="Connected apps" className="max-h-1/2 shrink-0">
      {controller.isLoading ? (
        <RowsSkeleton rows={2} height="h-9" className="space-y-3" />
      ) : controller.loadError ? (
        <ApiErrorNotice error={controller.loadError} title="Could not load connected apps" />
      ) : controller.connectors.length === 0 && !controller.nextCursor ? (
        <PanelEmpty message="No apps are connected." className="p-4" />
      ) : (
        <ConnectorTable controller={controller} />
      )}
      {!controller.isLoading && !controller.loadError ? (
        <InfiniteScrollBoundary
          nextCursor={controller.nextCursor}
          query={controller.nextPage}
          resourceLabel="connected apps"
        />
      ) : null}
    </Panel>
  );
}

function ConnectorTable({ controller }: { controller: ConnectedAppsController }) {
  return (
    <div>
      <div
        className="micro-label sticky top-0 z-10 hidden h-9 grid-cols-12 items-center gap-3 border-b border-border bg-card px-3 lg:grid"
        aria-hidden="true"
      >
        <span className="col-span-4">App</span>
        <span className="col-span-3">Workspaces</span>
        <span className="col-span-2">Connected</span>
        <span className="col-span-2">Last active</span>
        <span className="col-span-1 text-right">Actions</span>
      </div>
      <ul aria-label="Connected apps">
        {controller.connectors.map((connector) => (
          <ConnectorRow key={connector.id} connector={connector} controller={controller} />
        ))}
      </ul>
    </div>
  );
}

function ConnectorRow({
  connector,
  controller,
}: {
  connector: Schemas["Connector"];
  controller: ConnectedAppsController;
}) {
  const running = controller.removingId === connector.id;
  const failure =
    controller.removalError?.connectorId === connector.id ? controller.removalError.error : null;

  return (
    <li className="interactive-row grid grid-cols-2 gap-x-6 gap-y-4 border-b border-border px-4 py-3 last:border-b-0 lg:grid-cols-12 lg:items-center lg:gap-3 lg:px-3 lg:py-2">
      <div className="col-span-2 min-w-0 truncate text-sm font-medium lg:col-span-4">
        {connector.client_name}
      </div>
      <div className="col-span-2 min-w-0 text-xs text-muted-foreground lg:col-span-3">
        <div className="micro-label mb-1 lg:hidden">Workspaces</div>
        <div className="truncate">{connector.workspaces.join(", ")}</div>
      </div>
      <TimeCell label="Connected" value={connector.created_at} />
      <TimeCell label="Last active" value={connector.refreshed_at} />
      <div className="col-span-2 flex min-w-0 flex-col items-end justify-center gap-1 border-t border-border/70 pt-2 lg:col-span-1 lg:border-0 lg:pt-0">
        <ConfirmButton
          label={`Remove ${connector.client_name} from ${connector.workspaces.join(", ")}`}
          icon={Trash2}
          disabled={controller.removingId !== null && !running}
          pending={running}
          onConfirm={() => controller.remove(connector)}
        />
        <ActionError error={failure} className="text-right" />
      </div>
    </li>
  );
}
