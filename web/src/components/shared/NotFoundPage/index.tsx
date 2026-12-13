import { PreShellScreen } from "@/components/shared/PreShellScreen";
import { Button } from "@/components/ui/button";
import { DOCS_URL } from "@/lib/env";

export function NotFoundPage() {
  return (
    <PreShellScreen
      title="Page not found"
      description="Nothing is at this address."
      actions={
        <>
          <Button asChild size="sm">
            <a href="/">Home</a>
          </Button>
          <Button asChild variant="outline" size="sm">
            <a href={DOCS_URL}>Docs</a>
          </Button>
        </>
      }
    />
  );
}
