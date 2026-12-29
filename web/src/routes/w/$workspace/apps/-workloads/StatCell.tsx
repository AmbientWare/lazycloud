import type { ReactNode } from "react";

export function StatCell({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className="min-w-0 px-4 py-2.5">
      <div className="micro-label">{label}</div>
      <div className="readout mt-1 truncate text-base">{value}</div>
    </div>
  );
}
