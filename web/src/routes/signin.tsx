import { createFileRoute } from "@tanstack/react-router";

import { Notice } from "@/components/shared/Notice";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { signInHref } from "@/lib/queries/auth";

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
  return (
    <PreShellScreen>
      <h1 className="mb-5 text-xl font-semibold">Sign in</h1>
      {error ? (
        <Notice tone="danger" className="mb-3">
          {SIGN_IN_ERRORS[error] ?? "Sign-in failed."}
        </Notice>
      ) : null}
      <Button asChild className="w-full">
        <a href={signInHref("/dashboard")}>Continue</a>
      </Button>
    </PreShellScreen>
  );
}
