import { AlertTriangle, RotateCcw } from "lucide-react";

import { Button } from "@/components/ui/button";
import { useLiveNow } from "@/hooks/use-live-now";
import { ApiError } from "@/lib/api/client";
import { cn } from "@/lib/utils";

export function ApiErrorNotice({
  error,
  title,
  onRetry,
  retrying = false,
  compact = false,
  className,
}: {
  error: unknown;
  title: string;
  onRetry?: () => void;
  retrying?: boolean;
  compact?: boolean;
  className?: string;
}) {
  const apiError = error instanceof ApiError ? error : null;
  const message =
    error instanceof Error && error.message ? error.message : "An unexpected error occurred.";
  const now = useLiveNow(Boolean(apiError?.retryAt));
  const waitSeconds = apiError?.retryAt
    ? Math.max(0, Math.ceil((apiError.retryAt - now) / 1_000))
    : 0;

  return (
    <div
      role="alert"
      className={cn(
        "flex min-w-0 items-start gap-3 text-sm",
        compact ? "px-4 py-2.5" : "p-4",
        className,
      )}
    >
      <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />
      <div className="min-w-0 flex-1">
        <p className="font-medium text-foreground">{title}</p>
        <p className="mt-0.5 break-words text-muted-foreground">{message}</p>
        {apiError?.requestId || apiError?.status === 429 ? (
          <div className="mt-1.5 flex min-w-0 flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
            {apiError.status === 429 ? (
              <span>
                {waitSeconds > 0 ? `Retry available in ${waitSeconds}s` : "Retry available"}
              </span>
            ) : null}
            {apiError.requestId ? (
              <span className="font-mono min-w-0 truncate" title={apiError.requestId}>
                Request {apiError.requestId}
              </span>
            ) : null}
          </div>
        ) : null}
      </div>
      {onRetry ? (
        <Button
          pending={retrying}
          icon={<RotateCcw />}
          variant="outline"
          size="sm"
          disabled={waitSeconds > 0}
          aria-busy={retrying}
          onClick={onRetry}
        >
          {retrying ? "Retrying" : "Retry"}
        </Button>
      ) : null}
    </div>
  );
}
