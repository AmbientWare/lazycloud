import { useEffect, useRef, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { createFileRoute, useNavigate } from "@tanstack/react-router";

import { LoadingScreen } from "@/components/shared/AuthGate";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { ApiError } from "@/lib/api/client";
import { setStoredAuthToken } from "@/lib/auth";
import {
  completeSignInMutationOptions,
  currentSessionQueryOptions,
  githubSignInHref,
  SESSION_MARKER,
  signedInDestination,
} from "@/lib/queries/auth";

export const Route = createFileRoute("/callback")({
  component: SignInCallbackPage,
});

function SignInCallbackPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [returnTo] = useState(() =>
    typeof window === "undefined"
      ? ""
      : (new URLSearchParams(window.location.hash.replace(/^#/, "")).get("code") ?? ""),
  );
  const confirmed = useRef(false);
  const complete = useMutation({
    ...completeSignInMutationOptions(),
    onSuccess: (session) => {
      queryClient.clear();
      queryClient.setQueryData(currentSessionQueryOptions().queryKey, session);
      setStoredAuthToken(SESSION_MARKER);
      void navigate({ to: signedInDestination(returnTo), replace: true });
    },
  });

  const { mutate } = complete;
  useEffect(() => {
    if (confirmed.current || !returnTo) return;
    confirmed.current = true;
    window.history.replaceState(null, "", window.location.pathname);
    mutate();
  }, [returnTo, mutate]);

  const failure = complete.isError
    ? complete.error instanceof ApiError && complete.error.status === 401
      ? "That sign-in link has expired or was already used."
      : "Could not complete sign-in. Please start again."
    : typeof window !== "undefined" && !returnTo
      ? "This sign-in link is missing its code."
      : null;

  if (failure) {
    return (
      <PreShellScreen>
        <h1 className="text-xl font-semibold">Sign-in did not complete</h1>
        <p className="mt-1 text-sm text-muted-foreground">{failure}</p>
        <Button asChild className="mt-4 w-full">
          <a href={githubSignInHref("/dashboard")}>Try again</a>
        </Button>
      </PreShellScreen>
    );
  }

  return <LoadingScreen />;
}
