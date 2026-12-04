import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { KeyRound } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { signInProvidersQueryOptions } from "@/lib/queries/auth";

type Provider = Schemas["SignInProvider"];

const LABELS: Record<Provider, string> = {
  apple: "Apple",
  github: "GitHub",
  google: "Google",
  microsoft: "Microsoft",
  other: "another provider",
};

const MARKS: Record<Exclude<Provider, "other">, { viewBox: string; shape: ReactNode }> = {
  apple: {
    viewBox: "0 0 24 24",
    shape: (
      <path d="M12.152 6.896c-.948 0-2.415-1.078-3.96-1.04-2.04.027-3.91 1.183-4.961 3.014-2.117 3.675-.546 9.103 1.519 12.09 1.013 1.454 2.208 3.09 3.792 3.039 1.52-.065 2.09-.987 3.935-.987 1.831 0 2.35.987 3.96.948 1.637-.026 2.676-1.48 3.676-2.948 1.156-1.688 1.636-3.325 1.662-3.415-.039-.013-3.182-1.221-3.22-4.857-.026-3.04 2.48-4.494 2.597-4.559-1.429-2.09-3.623-2.324-4.39-2.376-2-.156-3.675 1.09-4.61 1.09zM15.53 3.83c.843-1.012 1.4-2.427 1.245-3.83-1.207.052-2.662.805-3.532 1.818-.78.896-1.454 2.338-1.273 3.714 1.338.104 2.715-.688 3.559-1.701" />
    ),
  },
  github: {
    viewBox: "0 0 16 16",
    shape: (
      <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27s1.36.09 2 .27c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8Z" />
    ),
  },
  google: {
    viewBox: "0 0 24 24",
    shape: (
      <path d="M12.48 10.92v3.28h7.84c-.24 1.84-.853 3.187-1.787 4.133-1.147 1.147-2.933 2.4-6.053 2.4-4.827 0-8.6-3.893-8.6-8.72s3.773-8.72 8.6-8.72c2.6 0 4.507 1.027 5.907 2.347l2.307-2.307C18.747 1.44 16.133 0 12.48 0 5.867 0 .307 5.387.307 12s5.56 12 12.173 12c3.573 0 6.267-1.173 8.373-3.36 2.16-2.16 2.84-5.213 2.84-7.667 0-.76-.053-1.467-.173-2.053H12.48z" />
    ),
  },
  microsoft: {
    viewBox: "0 0 24 24",
    shape: (
      <path d="M0 0h11.4v11.4H0zM12.6 0H24v11.4H12.6zM0 12.6h11.4V24H0zM12.6 12.6H24V24H12.6z" />
    ),
  },
};

function ProviderMark({ provider }: { provider: Provider }) {
  if (provider === "other") return <KeyRound aria-hidden="true" className="size-4" />;
  const mark = MARKS[provider];
  return (
    <svg aria-hidden="true" viewBox={mark.viewBox} fill="currentColor" className="size-4">
      {mark.shape}
    </svg>
  );
}

export function SignInProviders() {
  const linked = useQuery(signInProvidersQueryOptions());

  if (linked.isPending) return <Skeleton className="ml-auto h-4 w-10 shrink-0" />;
  if (linked.isError) {
    return <ActionError error="Could not load linked sign-ins" className="ml-auto shrink-0" />;
  }
  if (linked.data.providers.length === 0) return null;
  return (
    <ul className="ml-auto flex shrink-0 items-center gap-2 text-muted-foreground">
      {linked.data.providers.map((provider) => {
        const label = `Signs in with ${LABELS[provider]}`;
        return (
          <li key={provider} title={label}>
            <ProviderMark provider={provider} />
            <span className="sr-only">{label}</span>
          </li>
        );
      })}
    </ul>
  );
}
