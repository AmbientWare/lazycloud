import { useRef, type ReactNode, type RefObject } from "react";
import { Loader2 } from "lucide-react";

import { ContentTransition } from "@/components/shared/ContentTransition";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { cn } from "@/lib/utils";

export function FilePreviewDialog({
  open,
  onOpenChange,
  title,
  description,
  actions,
  returnFocus,
  children,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description: ReactNode;
  actions?: ReactNode;
  returnFocus: RefObject<HTMLElement | null>;
  children: ReactNode;
}) {
  const titleRef = useRef<HTMLHeadingElement>(null);
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="flex h-[min(40rem,80svh)] flex-col gap-0 overflow-hidden p-0 sm:max-w-3xl"
        onOpenAutoFocus={(event) => {
          event.preventDefault();
          titleRef.current?.focus();
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          returnFocus.current?.focus();
        }}
      >
        <DialogHeader className="shrink-0 flex-row items-start gap-3 border-b py-3 pr-12 pl-4 text-left">
          <div className="grid min-w-0 flex-1 gap-1">
            <DialogTitle
              ref={titleRef}
              tabIndex={-1}
              className="font-mono truncate text-sm outline-none"
              title={title}
            >
              {title}
            </DialogTitle>
            <DialogDescription className="truncate text-xs">{description}</DialogDescription>
          </div>
          {actions}
        </DialogHeader>
        {children}
      </DialogContent>
    </Dialog>
  );
}

export function FilePreviewBody({ pending, children }: { pending: boolean; children: ReactNode }) {
  return (
    <div
      aria-busy={pending}
      className="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-card"
    >
      {pending && (
        <ContentTransition
          pending
          role="status"
          aria-label="Loading preview"
          className="absolute inset-0 flex items-center justify-center"
        >
          <Loader2 className="size-5 animate-spin text-muted-foreground" aria-hidden="true" />
        </ContentTransition>
      )}
      {children}
    </div>
  );
}

export function ImagePreview({ url, alt }: { url: string; alt: string }) {
  return (
    <div className="flex min-h-0 flex-1 items-center justify-center p-3">
      <img src={url} alt={alt} className="max-h-full max-w-full object-contain" />
    </div>
  );
}

export function TextPreview({ text, className }: { text: string; className?: string }) {
  return (
    <pre
      className={cn(
        "font-mono min-h-0 flex-1 overflow-auto p-4 text-xs whitespace-pre-wrap break-words",
        className,
      )}
    >
      {text}
    </pre>
  );
}
