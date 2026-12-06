import { Checkbox } from "@/components/ui/checkbox";
import { cn } from "@/lib/utils";

export function NameChecklist({
  items,
  selected,
  onChange,
  disabled = false,
  className,
  "aria-label": ariaLabel,
}: {
  items: readonly { id: string; name: string }[];
  selected: ReadonlySet<string>;
  onChange: (next: Set<string>) => void;
  disabled?: boolean;
  className?: string;
  "aria-label"?: string;
}) {
  return (
    <ul
      aria-label={ariaLabel}
      className={cn("divide-y divide-border border border-border", className)}
    >
      {items.map((item) => (
        <li key={item.id}>
          <label className="flex cursor-pointer items-center gap-3 px-3 py-2 text-xs has-[:disabled]:cursor-default">
            <Checkbox
              checked={selected.has(item.name)}
              disabled={disabled}
              onCheckedChange={(value) => {
                const next = new Set(selected);
                if (value === true) next.add(item.name);
                else next.delete(item.name);
                onChange(next);
              }}
            />
            <span className="truncate font-mono">{item.name}</span>
          </label>
        </li>
      ))}
    </ul>
  );
}
