import { createFileRoute } from "@tanstack/react-router";

import { SignInScreen } from "@/components/shared/AuthGate/SignInScreen";

export const Route = createFileRoute("/signin")({
  validateSearch: (search: Record<string, unknown>): { error: string } => ({
    error: typeof search.error === "string" ? search.error : "",
  }),
  component: SignInPage,
});

const SIGN_IN_ERRORS: Record<string, string> = {
  access_denied: "The sign-in was not authorized.",
  invalid_state: "That sign-in link expired or was already used. Try again.",
  invalid_return_to: "That sign-in link was malformed. Try again.",
  account_disabled: "This account is disabled. Ask an administrator to re-enable it.",
  provider_unavailable: "Signing in is unavailable right now. Try again shortly.",
  app_not_found: "That app is not here any more, or it does not ask for sign-in.",
  app_forbidden: "This account is not a member of the workspace that owns that app.",
  provider_refused: "Signing in was refused. Try again, and contact support if it keeps happening.",
};

function SignInPage() {
  const { error } = Route.useSearch();
  return <SignInScreen error={error ? (SIGN_IN_ERRORS[error] ?? "Sign-in failed.") : undefined} />;
}
