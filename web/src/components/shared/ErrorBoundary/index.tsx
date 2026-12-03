import { Component, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useRouter, type ErrorComponentProps } from "@tanstack/react-router";

import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";

export class PanelErrorBoundary extends Component<
  { title: string; children: ReactNode; compact?: boolean; className?: string },
  { error: unknown; failed: boolean }
> {
  state: { error: unknown; failed: boolean } = { error: null, failed: false };

  static getDerivedStateFromError(error: unknown): { error: unknown; failed: boolean } {
    return { error, failed: true };
  }

  render(): ReactNode {
    if (this.state.failed) {
      return (
        <ApiErrorNotice
          title={this.props.title}
          error={this.state.error}
          compact={this.props.compact}
          className={this.props.className}
          onRetry={() => this.setState({ error: null, failed: false })}
        />
      );
    }
    return this.props.children;
  }
}

export function RouteErrorFallback({ error, reset }: ErrorComponentProps) {
  const router = useRouter();
  const queryClient = useQueryClient();
  const [retrying, setRetrying] = useState(false);

  const retry = async () => {
    setRetrying(true);
    try {
      await queryClient.resetQueries();
      await router.invalidate();
    } finally {
      setRetrying(false);
      reset();
    }
  };

  return (
    <div className="flex h-full min-h-0 w-full items-center justify-center overflow-auto p-4">
      <section className="panel w-full max-w-md rounded-md">
        <ApiErrorNotice
          title="This page hit an unexpected error"
          error={error}
          retrying={retrying}
          onRetry={() => void retry()}
          className="p-5"
        />
      </section>
    </div>
  );
}
