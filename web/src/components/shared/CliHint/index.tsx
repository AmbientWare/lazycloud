import { CopyButton } from "@/components/shared/CopyButton";
import { cn } from "@/lib/utils";

export function CliHint({
  command,
  copyLabel = "command",
  prompt = true,
  className,
}: {
  command: string;
  copyLabel?: string;
  prompt?: boolean;
  className?: string;
}) {
  return (
    <div
      className={cn(
        "flex min-w-0 items-center justify-between gap-2 rounded-md border border-border bg-muted/50 px-3 py-2",
        className,
      )}
    >
      <code className="font-mono truncate text-xs text-muted-foreground" title={command}>
        {prompt ? "$ " : ""}
        {command}
      </code>
      <CopyButton value={command} label={copyLabel} size="icon-sm" className="shrink-0" />
    </div>
  );
}
