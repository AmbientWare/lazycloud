import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Loader2, MailPlus, MailX, RefreshCw, UserMinus } from "lucide-react";
import { toast } from "sonner";

import { useSession } from "@/components/shared/AuthGate/session";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { NameChecklist } from "@/components/shared/NameChecklist";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { memberUsagePhrase } from "@/lib/entitlements";
import { appsQueryOptions } from "@/lib/queries/apps";
import { currentSessionQueryOptions } from "@/lib/queries/auth";
import { billingAccountQueryOptions } from "@/lib/queries/billing";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";
import {
  inviteWorkspaceMember,
  removeWorkspaceMember,
  resendWorkspaceInvitation,
  revokeWorkspaceInvitation,
  setViewerApps,
  setWorkspaceMemberRole,
  workspaceInvitationsQueryOptions,
  workspaceMembersQueryOptions,
} from "@/lib/queries/members";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { useWorkspaceSelection } from "@/lib/workspace-selection";

type Workspace = Schemas["Workspace"];
type InvitableRole = Schemas["InvitationRole"];

const DELIVERY_NOTES: Partial<Record<Schemas["DeliveryState"], string>> = {
  bounced: "Email bounced",
  complained: "Marked as spam",
  failed: "Email could not be sent",
};

const ROLE_LABELS: Record<Schemas["WorkspaceRole"], string> = {
  owner: "Owner",
  administrator: "Administrator",
  member: "Member",
  viewer: "Viewer",
};

const INVITABLE_ROLES: InvitableRole[] = ["member", "administrator", "viewer"];

export function WorkspaceMembersDialog({
  workspace,
  onClose,
}: {
  workspace: Workspace;
  onClose: () => void;
}) {
  const { user } = useSession();
  const viewing = workspace.role === "viewer" && !user.is_admin;
  const members = useQuery({
    ...workspaceMembersQueryOptions(workspace.name),
    enabled: !viewing,
  });
  const me = members.data?.members.find((member) => member.user_id === user.id);
  const manages = me?.role === "owner" || me?.role === "administrator";
  const owner = me?.role === "owner";
  const invitations = useQuery({
    ...workspaceInvitationsQueryOptions(workspace.name),
    enabled: manages,
  });
  const billing = useQuery({ ...billingAccountQueryOptions(), enabled: owner });
  const catalog = useQuery({ ...pricingCatalogQueryOptions(), enabled: owner });

  return (
    <Dialog open onOpenChange={(open) => (open ? undefined : onClose())}>
      <DialogContent aria-describedby={undefined} className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{workspace.name} members</DialogTitle>
        </DialogHeader>
        {owner && billing.data?.entitlements ? (
          <p className="rounded-md border border-border bg-muted/30 px-3 py-2 text-xs text-muted-foreground">
            {memberUsagePhrase(
              billing.data.usage.members,
              billing.data.entitlements,
              catalog.data?.platform_rate.nanos_per_seat_month ?? 0,
            )}
          </p>
        ) : null}
        {manages ? <InviteForm workspace={workspace} /> : null}
        {viewing ? (
          <ul className="border-y border-border">
            <MemberRow
              workspace={workspace}
              member={{
                user_id: user.id,
                display_name: user.display_name,
                email: user.email,
                role: "viewer",
                created_at: workspace.created_at,
              }}
              self
              manages={false}
              choosesApps={false}
              onLeft={onClose}
            />
          </ul>
        ) : members.isPending ? (
          <div className="space-y-2" aria-hidden="true">
            <Skeleton className="h-12 w-full" />
            <Skeleton className="h-12 w-full" />
          </div>
        ) : members.error ? (
          <PanelError message={members.error.message} />
        ) : (
          <ul className="content-transition divide-y divide-border border-y border-border">
            {(members.data?.members ?? []).map((member) => (
              <MemberRow
                key={member.user_id}
                workspace={workspace}
                member={member}
                self={member.user_id === user.id}
                manages={manages}
                choosesApps
                onLeft={onClose}
              />
            ))}
            {manages
              ? (invitations.data?.invitations ?? []).map((invitation) => (
                  <InvitationRow
                    key={invitation.id}
                    workspace={workspace}
                    invitation={invitation}
                  />
                ))
              : null}
          </ul>
        )}
        {manages && invitations.error ? <PanelError message={invitations.error.message} /> : null}
      </DialogContent>
    </Dialog>
  );
}

function InviteForm({ workspace }: { workspace: Workspace }) {
  const queryClient = useQueryClient();
  const [email, setEmail] = useState("");
  const [role, setRole] = useState<InvitableRole>("member");
  const [apps, setApps] = useState<string[]>([]);
  const invite = useMutation({
    mutationFn: () => inviteWorkspaceMember(workspace.name, email.trim(), role, apps),
    onSuccess: (invitation) => {
      setEmail("");
      setApps([]);
      toast.success(`Invitation sent to ${invitation.email}`);
      void queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.invitations(workspace.name),
      });
    },
    onError: (error) => {
      void queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.invitations(workspace.name),
      });
      toast.error("Could not invite", { description: error.message });
    },
  });
  const valid = /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email.trim());

  return (
    <form
      className="flex flex-col gap-2"
      onSubmit={(event) => {
        event.preventDefault();
        if (valid && !invite.isPending) invite.mutate();
      }}
    >
      <div className="flex flex-col gap-2 sm:flex-row">
        <Input
          aria-label="Email address to invite"
          autoComplete="off"
          disabled={invite.isPending}
          onChange={(event) => setEmail(event.target.value)}
          placeholder="name@example.com"
          type="email"
          value={email}
        />
        <RoleSelect
          aria-label="Role for the invited person"
          disabled={invite.isPending}
          onChange={setRole}
          value={role}
        />
        <Button disabled={!valid || invite.isPending} type="submit" className="shrink-0">
          {invite.isPending ? (
            <Loader2 className="size-4 animate-spin" />
          ) : (
            <MailPlus className="size-4" />
          )}
          Invite
        </Button>
      </div>
      {role === "viewer" ? (
        <AppChecklist
          workspace={workspace}
          selected={apps}
          onChange={setApps}
          disabled={invite.isPending}
        />
      ) : null}
    </form>
  );
}

function RoleSelect({
  value,
  onChange,
  disabled,
  "aria-label": ariaLabel,
}: {
  value: InvitableRole;
  onChange: (role: InvitableRole) => void;
  disabled?: boolean;
  "aria-label": string;
}) {
  return (
    <Select
      disabled={disabled}
      onValueChange={(next) => onChange(INVITABLE_ROLES.find((role) => role === next) ?? "member")}
      value={value}
    >
      <SelectTrigger aria-label={ariaLabel} className="w-full sm:w-40">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {INVITABLE_ROLES.map((role) => (
          <SelectItem key={role} value={role}>
            {ROLE_LABELS[role]}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

function AppChecklist({
  workspace,
  selected,
  onChange,
  disabled,
}: {
  workspace: Workspace;
  selected: readonly string[];
  onChange: (apps: string[]) => void;
  disabled: boolean;
}) {
  const apps = useQuery(appsQueryOptions(workspace.name));
  if (apps.isPending) return <Skeleton className="h-9 w-full" aria-hidden="true" />;
  if (apps.error) return <PanelError message={apps.error.message} />;
  const names = [...new Set([...apps.data.map((app) => app.name), ...selected])].sort();
  if (names.length === 0) {
    return (
      <p className="text-xs text-muted-foreground">
        This workspace has no apps yet. A viewer sees nothing until you give them one.
      </p>
    );
  }
  return (
    <NameChecklist
      aria-label="Apps this viewer can use"
      className="max-h-48 overflow-auto"
      items={names.map((name) => ({ id: name, name }))}
      selected={new Set(selected)}
      onChange={(next) => onChange([...next])}
      disabled={disabled}
    />
  );
}

function ViewerApps({ workspace, member }: { workspace: Workspace; member: Schemas["Member"] }) {
  const queryClient = useQueryClient();
  const [choosing, setChoosing] = useState(false);
  const apps = member.apps ?? [];
  const save = useMutation({
    mutationFn: (next: string[]) => setViewerApps(workspace.name, member.user_id, next),
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.members(workspace.name) }),
    onError: (error) => toast.error("Could not change apps", { description: error.message }),
  });
  return (
    <div className="mt-2 space-y-2">
      <div className="flex items-center justify-between gap-3">
        <span className="min-w-0 truncate text-xs text-muted-foreground">
          {apps.length === 0 ? "Sees no apps yet" : `Uses ${apps.join(", ")}`}
        </span>
        <Button
          aria-expanded={choosing}
          onClick={() => setChoosing((open) => !open)}
          size="sm"
          type="button"
          variant="outline"
        >
          {choosing ? "Done" : "Choose apps"}
        </Button>
      </div>
      {choosing ? (
        <AppChecklist
          workspace={workspace}
          selected={apps}
          onChange={(next) => save.mutate(next)}
          disabled={save.isPending}
        />
      ) : null}
    </div>
  );
}

function MemberRow({
  workspace,
  member,
  self,
  manages,
  choosesApps,
  onLeft,
}: {
  workspace: Workspace;
  member: Schemas["Member"];
  self: boolean;
  manages: boolean;
  choosesApps: boolean;
  onLeft: () => void;
}) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const forgetWorkspaceName = useWorkspaceSelection((state) => state.forgetWorkspaceName);
  const setRole = useMutation({
    mutationFn: (role: InvitableRole) =>
      setWorkspaceMemberRole(workspace.name, member.user_id, role),
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.members(workspace.name) }),
    onError: (error) => toast.error("Could not change role", { description: error.message }),
  });
  const remove = useMutation({
    mutationFn: () => removeWorkspaceMember(workspace.name, member.user_id),
    onSuccess: async () => {
      if (self) {
        onLeft();
        forgetWorkspaceName(workspace.name);
        await navigate({ to: "/dashboard" });
        await queryClient.invalidateQueries({ queryKey: currentSessionQueryOptions().queryKey });
        return;
      }
      await queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.members(workspace.name) });
    },
    onError: (error) =>
      toast.error(self ? "Could not leave" : "Could not remove member", {
        description: error.message,
      }),
  });
  const label = member.display_name || member.email;
  const editable = manages && member.role !== "owner" && !self;
  const removable = member.role !== "owner" && (self || manages);

  return (
    <li className="py-3">
      <div className="flex items-center justify-between gap-3">
        <span className="min-w-0">
          <span className="block truncate text-sm font-medium">
            {label}
            {self ? <span className="ml-1 text-xs text-muted-foreground">(you)</span> : null}
          </span>
          {member.email ? (
            <span className="block truncate text-xs text-muted-foreground">{member.email}</span>
          ) : null}
        </span>
        <span className="flex shrink-0 items-center gap-2">
          {editable ? (
            <RoleSelect
              aria-label={`Role for ${label}`}
              disabled={setRole.isPending}
              onChange={(role) => setRole.mutate(role)}
              value={member.role === "owner" ? "member" : member.role}
            />
          ) : (
            <span className="text-xs text-muted-foreground">{ROLE_LABELS[member.role]}</span>
          )}
          {removable && self ? (
            <Button
              pending={remove.isPending}
              aria-label="Leave this workspace"
              onClick={() => remove.mutate()}
              size="sm"
              type="button"
              variant="outline"
            >
              Leave
            </Button>
          ) : removable ? (
            <ConfirmButton
              label={`Remove ${label}`}
              icon={UserMinus}
              pending={remove.isPending}
              onConfirm={() => remove.mutate()}
            />
          ) : null}
        </span>
      </div>
      {choosesApps && member.role === "viewer" ? (
        <ViewerApps workspace={workspace} member={member} />
      ) : null}
    </li>
  );
}

function InvitationRow({
  workspace,
  invitation,
}: {
  workspace: Workspace;
  invitation: Schemas["Invitation"];
}) {
  const queryClient = useQueryClient();
  const refresh = () =>
    queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.invitations(workspace.name) });
  const resend = useMutation({
    mutationFn: () => resendWorkspaceInvitation(workspace.name, invitation.id),
    onSuccess: () => {
      toast.success(`Invitation resent to ${invitation.email}`);
      return refresh();
    },
    onError: (error) => toast.error("Could not resend", { description: error.message }),
  });
  const revoke = useMutation({
    mutationFn: () => revokeWorkspaceInvitation(workspace.name, invitation.id),
    onSuccess: refresh,
    onError: (error) => toast.error("Could not revoke", { description: error.message }),
  });
  const busy = resend.isPending || revoke.isPending;

  return (
    <li className="flex items-center justify-between gap-3 py-3">
      <span className="min-w-0">
        <span className="block truncate text-sm font-medium">
          {invitation.email}
          {DELIVERY_NOTES[invitation.delivery] ? (
            <span className="ml-2 text-xs font-normal text-destructive">needs attention</span>
          ) : null}
        </span>
        <span className="block truncate text-xs text-muted-foreground">
          {DELIVERY_NOTES[invitation.delivery] ??
            (invitation.expired ? "Invitation expired" : "Invited")}
          {invitation.invited_by_name ? ` by ${invitation.invited_by_name}` : ""}
          {" · "}
          {ROLE_LABELS[invitation.role]}
          {invitation.apps?.length ? ` of ${invitation.apps.join(", ")}` : ""}
        </span>
      </span>
      <span className="flex shrink-0 items-center gap-1">
        <Button
          aria-label={`Resend the invitation to ${invitation.email}`}
          disabled={busy}
          onClick={() => resend.mutate()}
          size="icon"
          type="button"
          variant="ghost"
        >
          {resend.isPending ? (
            <Loader2 className="size-4 animate-spin" />
          ) : (
            <RefreshCw className="size-4" />
          )}
        </Button>
        <ConfirmButton
          label={`Revoke the invitation to ${invitation.email}`}
          icon={MailX}
          disabled={resend.isPending}
          pending={revoke.isPending}
          onConfirm={() => revoke.mutate()}
        />
      </span>
    </li>
  );
}
