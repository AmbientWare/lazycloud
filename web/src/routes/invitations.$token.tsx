import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { toast } from "sonner";

import { AuthGate } from "@/components/shared/AuthGate";
import { Notice } from "@/components/shared/Notice";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { ApiError, type Schemas } from "@/lib/api/client";
import { currentSessionQueryOptions } from "@/lib/queries/auth";
import {
  acceptInvitation,
  declineInvitation,
  invitationPreviewQueryOptions,
} from "@/lib/queries/members";

const ROLE_PHRASES: Record<Schemas["InvitationRole"], string> = {
  administrator: "an administrator",
  member: "a member",
  viewer: "a viewer of the apps they chose for you",
};

export const Route = createFileRoute("/invitations/$token")({
  component: () => (
    <AuthGate>
      <InvitationPage />
    </AuthGate>
  ),
  head: () => ({
    meta: [{ title: "Invitation | LazyCloud" }],
  }),
});

function InvitationPage() {
  const { token } = Route.useParams();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const preview = useQuery(invitationPreviewQueryOptions(token));

  const settle = async () => {
    await queryClient.invalidateQueries({ queryKey: currentSessionQueryOptions().queryKey });
  };

  const accept = useMutation({
    mutationFn: () => acceptInvitation(token),
    onSuccess: async ({ workspace }) => {
      toast.success(`You joined ${workspace.name}`);
      await settle();
      await navigate({ to: "/w/$workspace", params: { workspace: workspace.name } });
    },
    onError: (error) => toast.error("Could not accept", { description: error.message }),
  });

  const decline = useMutation({
    mutationFn: () => declineInvitation(token),
    onSuccess: async () => {
      toast.success("Invitation declined");
      await navigate({ to: "/dashboard" });
    },
    onError: (error) => toast.error("Could not decline", { description: error.message }),
  });

  const busy = accept.isPending || decline.isPending;

  return (
    <PreShellScreen>
      {preview.isPending ? (
        <div className="space-y-3" aria-hidden="true">
          <Skeleton className="h-6 w-2/3" />
          <Skeleton className="h-4 w-full" />
          <Skeleton className="h-9 w-full" />
        </div>
      ) : preview.error ? (
        <Unavailable error={preview.error} />
      ) : preview.data.expired ? (
        <>
          <h1 className="text-xl font-semibold">This invitation has expired</h1>
          <p className="mt-2 text-sm text-muted-foreground">
            Ask an administrator of {preview.data.workspace_name} to send it again.
          </p>
          <Button asChild className="mt-5 w-full" variant="outline">
            <a href="/dashboard">Go to the dashboard</a>
          </Button>
        </>
      ) : (
        <>
          <h1 className="text-xl font-semibold">Join {preview.data.workspace_name}</h1>
          <p className="mt-2 text-sm text-muted-foreground">
            {preview.data.invited_by_name
              ? `${preview.data.invited_by_name} invited ${preview.data.email}`
              : `An invitation was sent to ${preview.data.email}`}{" "}
            as {ROLE_PHRASES[preview.data.role]}.
          </p>
          <Notice className="mt-3">
            You will join as the account you are signed in as, which may not be the address this was
            sent to.
          </Notice>
          <div className="mt-5 flex gap-2">
            <Button
              pending={decline.isPending}
              className="flex-1"
              disabled={busy}
              onClick={() => decline.mutate()}
              variant="outline"
            >
              Decline
            </Button>
            <Button
              pending={accept.isPending}
              className="flex-1"
              disabled={busy}
              onClick={() => accept.mutate()}
            >
              Accept
            </Button>
          </div>
        </>
      )}
    </PreShellScreen>
  );
}

function Unavailable({ error }: { error: Error }) {
  const missing = error instanceof ApiError && error.status === 404;
  return (
    <>
      <h1 className="text-xl font-semibold">
        {missing ? "This invitation is no longer open" : "Could not open this invitation"}
      </h1>
      <p className="mt-2 text-sm text-muted-foreground">
        {missing
          ? "It may have been accepted, declined, withdrawn, or replaced by a newer one. Ask whoever invited you to send another."
          : error.message}
      </p>
      <Button asChild className="mt-5 w-full" variant="outline">
        <a href="/dashboard">Go to the dashboard</a>
      </Button>
    </>
  );
}
