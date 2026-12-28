import { ExternalLink } from "lucide-react";

import { Button } from "@/components/ui/button";

export function OpenLink({
  url,
  label,
  className,
}: {
  url: string;
  label: string;
  className?: string;
}) {
  return (
    <Button asChild size="sm" variant="outline" className={className}>
      <a href={url} rel="noreferrer" target="_blank" aria-label={`Open ${label}`}>
        <ExternalLink className="size-3.5" />
        Open
      </a>
    </Button>
  );
}
