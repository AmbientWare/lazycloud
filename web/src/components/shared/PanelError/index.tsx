import { cn } from "@/lib/utils";

export function PanelError({
  message,
  layout = "inline",
}: {
  message: string;
  layout?: "inline" | "centered" | "framed";
}) {
  return (
    <p
      role="alert"
      className={cn(
        "content-transition p-4 text-sm text-destructive",
        layout === "centered" && "flex h-full min-h-0 flex-1 items-center justify-center",
        layout === "framed" && "panel flex min-h-48 items-center justify-center rounded-md",
      )}
    >
      {message}
    </p>
  );
}
