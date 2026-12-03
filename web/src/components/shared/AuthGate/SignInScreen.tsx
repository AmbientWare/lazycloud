import { useRouterState } from "@tanstack/react-router";

import { Notice } from "@/components/shared/Notice";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { githubSignInHref } from "@/lib/queries/auth";

export function SignInScreen({ error }: { error?: string }) {
  const location = useRouterState({ select: (state) => state.location });
  const returnTo = `${location.pathname}${location.searchStr}${location.hash ? `#${location.hash}` : ""}`;
  const approvingDevice = location.pathname.replace(/\/+$/, "") === "/activate";

  return (
    <PreShellScreen>
      <h1 className="mb-5 text-xl font-semibold">Sign in</h1>

      {approvingDevice ? (
        <Notice className="mb-3">A CLI is waiting. Sign in to approve it.</Notice>
      ) : null}

      {error ? (
        <Notice tone="danger" className="mb-3">
          {error}
        </Notice>
      ) : null}

      <Button asChild className="w-full">
        <a href={githubSignInHref(returnTo)}>Continue with GitHub</a>
      </Button>
    </PreShellScreen>
  );
}
