import type { LinkHTMLAttributes, ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createRootRoute,
  HeadContent,
  Outlet,
  Scripts,
  type ErrorComponentProps,
} from "@tanstack/react-router";
import { AlertTriangle, RotateCcw } from "lucide-react";
import { Toaster } from "sonner";
import instrumentSansUrl from "@fontsource-variable/instrument-sans/files/instrument-sans-latin-wght-normal.woff2?url";
import jetbrainsMonoUrl from "@fontsource-variable/jetbrains-mono/files/jetbrains-mono-latin-wght-normal.woff2?url";

import { NotFoundPage } from "@/components/shared/NotFoundPage";
import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";

import "../styles.css";
import "./-marketing/marketing.css";
import "./-marketing/bento.css";
import "./-marketing/cloudHero.css";
import "./-marketing/computePlacement.css";
import "./-marketing/devbox.css";
import "./-marketing/projectExamples.css";
import "./-marketing/runModes.css";
import "./-marketing/typedExport.css";
import "./pricing.css";

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: 1,
      staleTime: 15_000,
    },
  },
});

export const Route = createRootRoute({
  head: () => ({
    meta: [
      { charSet: "utf-8" },
      {
        name: "viewport",
        content: "width=device-width, initial-scale=1, viewport-fit=cover",
      },
      { title: "LazyCloud" },
    ],
    links: [
      { rel: "icon", href: "/favicon.ico" },
      ...[instrumentSansUrl, jetbrainsMonoUrl].map<LinkHTMLAttributes<HTMLLinkElement>>((href) => ({
        rel: "preload",
        href,
        as: "font",
        type: "font/woff2",
        crossOrigin: "anonymous",
      })),
    ],
  }),
  shellComponent: RootDocument,
  component: RootComponent,
  errorComponent: RootErrorComponent,
  notFoundComponent: NotFoundPage,
});

function RootComponent() {
  return (
    <QueryClientProvider client={queryClient}>
      <Outlet />
      <Toaster richColors theme="dark" />
    </QueryClientProvider>
  );
}

function RootErrorComponent({ error, reset }: ErrorComponentProps) {
  return (
    <PreShellScreen
      role="alert"
      icon={<AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />}
      title="Something went wrong"
      description={
        error instanceof Error && error.message
          ? error.message
          : "An unexpected error stopped this page."
      }
      actions={
        <>
          <Button size="sm" onClick={() => window.location.reload()}>
            Reload dashboard
          </Button>
          <Button variant="outline" size="sm" onClick={reset}>
            <RotateCcw />
            Try again
          </Button>
        </>
      }
    />
  );
}

function RootDocument({ children }: Readonly<{ children: ReactNode }>) {
  return (
    <html lang="en">
      <head>
        <HeadContent />
      </head>
      <body>
        {children}
        <Scripts />
      </body>
    </html>
  );
}
