import { Check, Copy } from "lucide-react";

import { Button } from "@/components/ui/button";

import { useCopyToClipboard } from "./useCopyToClipboard";

export function CopyButton({
  value,
  label,
  variant = "ghost",
  size = "icon",
  disabled,
  className,
}: {
  value: string | (() => string | Promise<string>);
  label: string;
  variant?: "ghost" | "outline";
  size?: "icon" | "icon-sm";
  disabled?: boolean;
  className?: string;
}) {
  const { copied, pending, copy } = useCopyToClipboard(value);

  return (
    <Button
      type="button"
      variant={variant}
      size={size}
      disabled={disabled}
      pending={pending}
      onClick={copy}
      aria-label={`Copy ${label}`}
      title={copied ? "Copied" : `Copy ${label}`}
      className={className}
    >
      {pending ? null : copied ? (
        <Check className="size-3.5 text-positive" />
      ) : (
        <Copy className="size-3.5" />
      )}
    </Button>
  );
}
