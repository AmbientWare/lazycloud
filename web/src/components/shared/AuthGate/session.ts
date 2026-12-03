import { createContext, useContext, useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";

import type { Schemas } from "@/lib/api/client";
import { currentSessionQueryOptions } from "@/lib/queries/auth";

export type SessionContextValue = Schemas["Me"] & {
  logout: () => void;
};

export const SessionContext = createContext<SessionContextValue | null>(null);

export function useSession(): SessionContextValue {
  const value = useContext(SessionContext);
  if (!value) {
    throw new Error("useSession must be used inside AuthGate");
  }
  return value;
}

export function accountName(user: Schemas["User"]): string {
  return user.display_name || user.github_login || user.email;
}

export function useSessionRecheck(workspaceName: string, missing: boolean): boolean {
  const queryClient = useQueryClient();
  const [checked, setChecked] = useState<string | null>(null);
  // A ref as well as state, so StrictMode's second effect run does not read twice.
  const requested = useRef<string | null>(null);
  const pending = missing && checked !== workspaceName;

  useEffect(() => {
    if (!pending || requested.current === workspaceName) return;
    requested.current = workspaceName;
    void queryClient
      .refetchQueries({ queryKey: currentSessionQueryOptions().queryKey, exact: true })
      .finally(() => setChecked(workspaceName));
  }, [pending, queryClient, workspaceName]);

  return pending;
}
