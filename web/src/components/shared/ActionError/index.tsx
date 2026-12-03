import { cn } from "@/lib/utils";

export function ActionError({
  error,
  className,
}: {
  error: Error | string | null | undefined;
  className?: string;
}) {
  if (!error) return null;
  return (
    <p role="alert" className={cn("min-w-0 break-words text-xs text-destructive", className)}>
      {typeof error === "string" ? error : error.message}
    </p>
  );
}
