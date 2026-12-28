import { CliHint } from "@/components/shared/CliHint";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { Panel } from "@/components/shared/Panel";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { LANGUAGES } from "@/lib/languages";
import { runtimes, useLanguageChoice } from "@/lib/languages/choice";

export function QuickstartEmptyState() {
  const { runtime: chosen, choose } = useLanguageChoice();

  return (
    <Tabs value={chosen} onValueChange={choose} className="h-full">
      <Panel
        title="Run your first function"
        className="h-full"
        headerClassName="py-0"
        contentClassName="p-0"
        action={
          <LinearTabsList ariaLabel="Language" className="border-b-0">
            {runtimes.map((runtime) => (
              <LinearTab key={runtime} value={runtime}>
                {LANGUAGES[runtime].name}
              </LinearTab>
            ))}
          </LinearTabsList>
        }
      >
        {runtimes.map((runtime) => (
          <TabsContent key={runtime} value={runtime}>
            <QuickstartSteps
              steps={[
                {
                  title: "Install and sign in",
                  commands: ["uv tool install lazycloud-client", "lazycloud login"],
                },
                { title: "Download the project", commands: LANGUAGES[runtime].quickstartProject },
                { title: "Run the function", commands: ["lazycloud run app:hello 'LazyCloud'"] },
              ]}
            />
          </TabsContent>
        ))}
      </Panel>
    </Tabs>
  );
}

function QuickstartSteps({ steps }: { steps: { title: string; commands: string[] }[] }) {
  return (
    <ol>
      {steps.map((step, index) => (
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
  );
}
