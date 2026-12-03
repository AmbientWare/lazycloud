import { CliHint } from "@/components/shared/CliHint";
import { Panel } from "@/components/shared/Panel";

const QUICKSTART_STEPS = [
  {
    title: "Install and sign in",
    commands: ["uv tool install lazycloud-client", "lazycloud login"],
  },
  {
    title: "Download the project",
    commands: ["lazycloud example download quickstart", "cd quickstart", "uv sync"],
  },
  {
    title: "Run the function",
    commands: ["uv run lazycloud run quickstart:hello 'LazyCloud'"],
  },
] as const;

export function QuickstartEmptyState() {
  return (
    <Panel title="Run your first function" className="h-full" contentClassName="p-0">
      <ol>
        {QUICKSTART_STEPS.map((step, index) => (
          <li
            key={step.title}
            className="grid grid-cols-[1.75rem_minmax(0,1fr)] gap-3 border-b border-border p-3 last:border-b-0"
          >
            <span className="font-mono flex size-7 items-center justify-center rounded-md border border-border bg-muted/30 text-2xs text-muted-foreground">
              {String(index + 1).padStart(2, "0")}
            </span>
            <div className="min-w-0">
              <h3 className="text-sm font-medium text-foreground">{step.title}</h3>
              <div className="mt-2 grid gap-2">
                {step.commands.map((command) => (
                  <CliHint key={command} command={command} />
                ))}
              </div>
            </div>
          </li>
        ))}
      </ol>
    </Panel>
  );
}
