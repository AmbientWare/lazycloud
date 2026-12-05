import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useRouter } from "@tanstack/react-router";
import { Loader2 } from "lucide-react";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { ApiError } from "@/lib/api/client";
import { clearStoredAuthToken } from "@/lib/auth";
import { useAuthToken } from "@/hooks/use-auth-token";
import { currentSessionQueryOptions, signInHref, signOut } from "@/lib/queries/auth";
import { SessionContext, type SessionContextValue } from "@/components/shared/AuthGate/session";

export function AuthGate({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const token = useAuthToken();
  const session = useQuery({
    ...currentSessionQueryOptions(),
    enabled: !!token,
  });

  const [signingOut, setSigningOut] = useState(false);
  const logout = useCallback(() => {
    setSigningOut(true);
    void signOut()
      .catch(() => undefined)
      .then((answer) => {
        clearStoredAuthToken();
        queryClient.clear();
        return answer?.continue_url
          ? window.location.assign(answer.continue_url)
          : navigate({ to: "/" });
      });
  }, [navigate, queryClient]);

  const contextValue = useMemo<SessionContextValue | null>(
    () => (session.data ? { ...session.data, logout } : null),
    [logout, session.data],
  );

  if (token === undefined || signingOut) {
    return <LoadingScreen />;
  }

  if (!token) {
    return <SignInRedirect />;
  }

  if (session.isPending) {
    return <LoadingScreen />;
  }

  if (session.isError || !contextValue) {
    return (
      <PreShellScreen>
        <ApiErrorNotice
          title="Could not load your session"
          error={
            session.error instanceof ApiError
              ? session.error
              : new Error("Check your connection and try again.")
          }
          onRetry={() => void session.refetch()}
          retrying={session.isFetching}
        />
        {session.error instanceof ApiError && session.error.status === 403 ? (
          <Button variant="outline" onClick={logout}>
            Sign out
          </Button>
        ) : null}
      </PreShellScreen>
    );
  }

  return <SessionContext.Provider value={contextValue}>{children}</SessionContext.Provider>;
}

function SignInRedirect() {
  // The history's href is the address as it arrived. The router's parsed
  // search rewrites values such as state=1e3, which a return path must keep.
  const returnTo = useRouter().history.location.href;
  useEffect(() => {
    const startWhenVisible = () => {
      if (document.visibilityState === "visible") window.location.replace(signInHref(returnTo));
    };
    startWhenVisible();
    document.addEventListener("visibilitychange", startWhenVisible);
    return () => document.removeEventListener("visibilitychange", startWhenVisible);
  }, [returnTo]);
  return <LoadingScreen />;
}

export function LoadingScreen() {
  return (
    <ContentTransition
      pending
      role="status"
      aria-label="Loading account"
      className="flex min-h-screen items-center justify-center bg-background"
    >
      <Loader2 className="size-5 animate-spin text-muted-foreground" aria-hidden="true" />
    </ContentTransition>
  );
}
