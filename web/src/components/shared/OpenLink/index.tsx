import { ExternalLink } from "lucide-react";

import { Button } from "@/components/ui/button";

export function OpenLink({ url, label }: { url: string; label: string }) {
  return (
    <Button asChild size="icon" variant="ghost" className="shrink-0">
      <a
        href={url}
        rel="noreferrer"
        target="_blank"
        aria-label={`Open ${label}`}
        title={`Open ${label}`}
      >
        <ExternalLink className="size-3.5" />
      </a>
    </Button>
  );
}
