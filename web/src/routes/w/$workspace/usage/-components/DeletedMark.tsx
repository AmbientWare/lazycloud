import { Trash2 } from "lucide-react";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";

export type DeletedNoun = "workspace" | "app" | "workload" | "database" | "disk" | "volume";

export function DeletedMark({ noun }: { noun: DeletedNoun }) {
  return (
    <Tooltip>
      <TooltipTrigger
        type="button"
        aria-label={`Deleted ${noun}`}
        className="inline-flex shrink-0 cursor-default align-text-bottom text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring"
        onClick={(event) => event.preventDefault()}
      >
        <Trash2 aria-hidden="true" className="size-3.5" />
      </TooltipTrigger>
      <TooltipContent>This {noun} was deleted</TooltipContent>
    </Tooltip>
  );
}
