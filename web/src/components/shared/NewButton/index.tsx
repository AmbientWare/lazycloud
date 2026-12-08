import { Plus } from "lucide-react";

import { Button } from "@/components/ui/button";

export function NewButton({
  label,
  disabled,
  onClick,
}: {
  label: string;
  disabled: boolean;
  onClick: () => void;
}) {
  return (
    <Button
      size="sm"
      className="px-2 sm:px-3"
      aria-label={label}
      title={label}
      disabled={disabled}
      onClick={onClick}
    >
      <Plus />
      <span className="hidden sm:inline">{label}</span>
    </Button>
  );
}
