import type { Schemas } from "@/lib/api/client";

type AwsConnection = Schemas["AwsConnection"];
type AwsConnectionAction = Schemas["AwsConnectionAction"];
type AwsSetupStep = Schemas["AwsSetupStep"];

type AwsConnectionPresentation = {
  label:
    | "Waiting for stack"
    | "Creating"
    | "Stack failed"
    | "Authorization required"
    | "Checking"
    | "Connected"
    | "Needs attention"
    | "Disconnecting"
    | "Action required";
  live: boolean;
};

export type AwsConnectionDialogRecoveryAction = Exclude<
  AwsConnectionAction,
  "authorize" | "remove" | "forget"
>;

type AwsConnectionDialogActionPlan = {
  recovery: AwsConnectionDialogRecoveryAction[];
  remove: boolean;
  forget: boolean;
};

export function awsSetupStep(connection: AwsConnection): AwsSetupStep | null {
  const step = connection.pending_authorization?.setup_step;
  if (!step) return null;
  switch (connection.phase) {
    case "awaiting_authorization":
    case "validating":
    case "reconnect_pending":
      return step;
    default:
      return null;
  }
}

export function awsConnectionPresentation(connection: AwsConnection): AwsConnectionPresentation {
  const step = connection.active_authorization ? null : awsSetupStep(connection);
  switch (step) {
    case "waiting_for_stack":
      return { label: "Waiting for stack", live: false };
    case "stack_creating":
      return { label: "Creating", live: false };
    case "stack_failed":
      return { label: "Stack failed", live: false };
    case null:
  }
  switch (connection.phase) {
    case "awaiting_authorization":
      return { label: "Authorization required", live: false };
    case "validating":
    case "reconnect_pending":
    case "retiring_authorization":
      return { label: "Checking", live: false };
    case "ready":
      return { label: "Connected", live: true };
    case "degraded":
      return { label: "Needs attention", live: false };
    case "disconnect_draining":
    case "revoking":
    case "verifying_revocation":
      return { label: "Disconnecting", live: false };
    case "action_required":
      return { label: "Action required", live: false };
  }
}

export function awsConnectionDialogActionPlan(
  connection: AwsConnection,
): AwsConnectionDialogActionPlan {
  const actions = connection.available_actions;
  return {
    recovery: actions.filter(isRecoveryAction),
    remove: actions.includes("remove"),
    forget: actions.includes("forget"),
  };
}

function isRecoveryAction(
  action: AwsConnectionAction,
): action is AwsConnectionDialogRecoveryAction {
  switch (action) {
    case "validate":
    case "reconnect":
    case "cancel_reconnect":
    case "retry":
      return true;
    case "authorize":
    case "remove":
    case "forget":
      return false;
  }
}

export function awsConnectionIsUsable(connection: AwsConnection): boolean {
  return connection.hosts_workloads || connection.can_manage_existing_capacity;
}

export function awsConnectionIsDisconnecting(connection: AwsConnection): boolean {
  return awsConnectionPresentation(connection).label === "Disconnecting";
}

type AwsConnectionConfirmation = {
  title: string;
  description: string;
  cancelLabel: string;
  confirmLabel: string;
};

export function awsForgetConfirmation(connection: AwsConnection): AwsConnectionConfirmation {
  return {
    title: "Forget AWS connection?",
    description: `LazyCloud stops managing account ${connection.account_id} and removes the connection. Anything it could not delete stays in AWS; the next screen lists each one with a link to delete it.`,
    cancelLabel: "Keep connection",
    confirmLabel: "Forget connection",
  };
}

export function awsRemovalConfirmation(connection: AwsConnection): AwsConnectionConfirmation {
  if (!connection.active_authorization) {
    return {
      title: "Cancel AWS setup?",
      description:
        "This disconnects the unfinished connection and deletes its stack if LazyCloud finds one. If you are still creating the stack in CloudFormation, delete it there.",
      cancelLabel: "Keep setup",
      confirmLabel: "Cancel setup",
    };
  }
  return {
    title: "Disconnect AWS?",
    description:
      "Delete this account's workspaces first. LazyCloud then terminates its instances, deletes the connection stacks and disconnects the account.",
    cancelLabel: "Keep connected",
    confirmLabel: "Disconnect",
  };
}
