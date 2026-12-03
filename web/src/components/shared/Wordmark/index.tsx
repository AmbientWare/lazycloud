import { cn } from "@/lib/utils";

export function LogoMark() {
  return <img src="/lazycloud.png" alt="" className="size-8 shrink-0 object-contain" />;
}

export function Wordmark({ className }: { className?: string }) {
  return (
    <span className={cn("flex min-w-0 items-center gap-2", className)}>
      <LogoMark />
      <span className="truncate text-xl font-semibold text-brand">LazyCloud</span>
    </span>
  );
}
