import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute, useRouter } from "@tanstack/react-router";

import { AuthGate } from "@/components/shared/AuthGate";
import { useSession } from "@/components/shared/AuthGate/session";
import { Notice } from "@/components/shared/Notice";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { WorkspaceChecklist } from "@/components/shared/SettingsDialog/MachineWorkspaces";
import { Skeleton } from "@/components/ui/skeleton";
import { ApiError, type Schemas } from "@/lib/api/client";
import {
  approveConnectorMutationOptions,
  connectorPreviewQueryOptions,
} from "@/lib/queries/connectors";
import { useWorkspaceSelection } from "@/lib/workspace-selection";

export const Route = createFileRoute("/authorize")({
  component: AuthorizePage,
  head: () => ({
    meta: [{ title: "Connect an app | LazyCloud" }],
  }),
});

type ConnectorRequest = Schemas["ConnectorRequest"];

function connectorRequest(search: string): ConnectorRequest | null {
  const params = new URLSearchParams(search);
  const responseType = params.get("response_type");
  const request = {
    client_id: params.get("client_id"),
    redirect_uri: params.get("redirect_uri"),
    code_challenge: params.get("code_challenge"),
    code_challenge_method: params.get("code_challenge_method"),
  };
  if (
    (responseType !== null && responseType !== "code") ||
    !request.client_id ||
    !request.redirect_uri ||
    !request.code_challenge ||
    !request.code_challenge_method
  ) {
    return null;
  }
  const state = params.get("state");
  return {
    client_id: request.client_id,
    redirect_uri: request.redirect_uri,
    code_challenge: request.code_challenge,
    code_challenge_method: request.code_challenge_method,
    ...(state === null ? {} : { state }),
  };
}

function deniedUrl(request: ConnectorRequest): string {
  const url = new URL(request.redirect_uri);
  url.searchParams.append("error", "access_denied");
  if (request.state !== undefined) url.searchParams.append("state", request.state);
  url.searchParams.append("iss", window.location.origin);
  return url.toString();
}

function AuthorizePage() {
  // Read from the history, not the router's parsed search: parsing rewrites
  // values such as state=1e3, and the app must get back the state it sent.
  const router = useRouter();
  const [request] = useState(() => connectorRequest(router.history.location.search));

  return request ? (
    <AuthGate>
      <PreShellScreen>
        <div className="mb-5">
          <h1 className="text-xl font-semibold">Connect an app</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            An app is asking to work in your workspaces.
          </p>
        </div>
        <ConnectorPanel request={request} />
      </PreShellScreen>
    </AuthGate>
  ) : (
    <PreShellScreen>
      <h1 className="mb-5 text-xl font-semibold">Connect an app</h1>
      <Notice tone="danger">
        This link is incomplete, so nothing was connected. Start again from the app.
      </Notice>
    </PreShellScreen>
  );
}

function ConnectorPanel({ request }: { request: ConnectorRequest }) {
  const preview = useQuery(connectorPreviewQueryOptions(request));

  if (preview.isPending) {
    return (
      <div className="space-y-3" aria-hidden="true">
        <Skeleton className="h-20 w-full" />
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-full" />
      </div>
    );
  }
  if (preview.isError) {
    const status = preview.error instanceof ApiError ? preview.error.status : 0;
    return (
      <Notice tone="danger">
        {status === 403 ? (
          ACCOUNT_SIGN_IN_NEEDED
        ) : status === 400 ? (
          <>
            LazyCloud did not accept this request, so nothing was connected. Start again from the
            app.
            <span className="mt-1 block text-xs">{preview.error.message}</span>
          </>
        ) : (
          "Could not check this request. Reload the page to try again."
        )}
      </Notice>
    );
  }
  return <ConnectorDecision request={request} preview={preview.data} />;
}

const ACCOUNT_SIGN_IN_NEEDED =
  "Sign in with an account to connect an app. Workspace tokens cannot connect one.";

function ConnectorDecision({
  request,
  preview,
}: {
  request: ConnectorRequest;
  preview: Schemas["ConnectorPreview"];
}) {
  const { workspaces } = useSession();
  const lastWorkspaceName = useWorkspaceSelection((state) => state.lastWorkspaceName);
  const [selected, setSelected] = useState<Set<string>>(() => {
    const first = workspaces.find((item) => item.name === lastWorkspaceName) ?? workspaces.at(0);
    return new Set(first ? [first.name] : []);
  });

  const queryClient = useQueryClient();
  const mutationKey = [...connectorPreviewQueryOptions(request).queryKey, "approval"];
  const approve = useMutation({
    ...approveConnectorMutationOptions(),
    mutationKey,
    onSuccess: ({ redirect_url }) => window.location.assign(redirect_url),
  });
  const [denied, setDenied] = useState(false);
  const leaving = approve.isSuccess || denied;

  const onApprove = () => {
    if (leaving || selected.size === 0 || queryClient.isMutating({ mutationKey, exact: true }))
      return;
    approve.mutate({ ...request, workspaces: [...selected] });
  };
  const onDeny = () => {
    if (leaving || queryClient.isMutating({ mutationKey, exact: true })) return;
    setDenied(true);
    window.location.assign(deniedUrl(request));
  };

  return (
    <div className="space-y-4">
      <div className="rounded-md border border-border bg-muted/40 p-3">
        <div className="micro-label">Sends you back to</div>
        <div className="font-mono mt-1 text-base break-all text-foreground">
          {preview.redirect_host}
        </div>
        <p className="mt-2 text-sm text-muted-foreground">
          The app calls itself{" "}
          <span className="font-medium text-foreground">{preview.client_name}</span>. LazyCloud does
          not check that name, so approve only if you trust this address.
        </p>
      </div>

      <div className="grid gap-1.5">
        <span className="micro-label">Workspaces</span>
        <WorkspaceChecklist
          workspaces={workspaces}
          selected={selected}
          onChange={setSelected}
          disabled={approve.isPending || leaving}
        />
        {selected.size === 0 ? (
          <p className="text-xs text-muted-foreground">Select at least one workspace.</p>
        ) : null}
      </div>

      {approve.error ? (
        <Notice tone="danger">
          {approve.error instanceof ApiError && approve.error.status === 403
            ? ACCOUNT_SIGN_IN_NEEDED
            : approve.error.message}
        </Notice>
      ) : null}

      <p className="text-sm text-muted-foreground">
        The app will be able to deploy, run and delete code in the selected workspaces. You can
        remove it in Settings, under Tokens.
      </p>

      <div className="flex gap-2">
        <Button
          pending={approve.isPending || approve.isSuccess}
          className="flex-1"
          disabled={denied || selected.size === 0}
          onClick={onApprove}
        >
          Approve
        </Button>
        <Button
          pending={denied}
          variant="outline"
          className="flex-1"
          disabled={approve.isPending || approve.isSuccess}
          onClick={onDeny}
        >
          Deny
        </Button>
      </div>
    </div>
  );
}
