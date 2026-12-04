import { useCallback, useMemo, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Loader2 } from "lucide-react";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { ApiError } from "@/lib/api/client";
import { clearStoredAuthToken } from "@/lib/auth";
import { useAuthToken } from "@/hooks/use-auth-token";
import { currentSessionQueryOptions, signOut } from "@/lib/queries/auth";
import { SessionContext, type SessionContextValue } from "@/components/shared/AuthGate/session";
import { SignInScreen } from "@/components/shared/AuthGate/SignInScreen";

export function AuthGate({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const token = useAuthToken();
  const session = useQuery({
    ...currentSessionQueryOptions(),
    enabled: !!token,
  });

  const logout = useCallback(() => {
    const signedOut = signOut().catch(() => undefined);
    clearStoredAuthToken();
    queryClient.clear();
    void signedOut.then((answer) =>
      answer?.continue_url ? window.location.assign(answer.continue_url) : navigate({ to: "/" }),
    );
  }, [navigate, queryClient]);

  const contextValue = useMemo<SessionContextValue | null>(
    () => (session.data ? { ...session.data, logout } : null),
    [logout, session.data],
  );

  if (token === undefined) {
    return <LoadingScreen />;
  }

  if (!token) {
    return (
      <SignInScreen
        error={
          session.error instanceof ApiError && session.error.status === 401
            ? "Your session expired. Sign in again."
            : undefined
        }
      />
    );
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
