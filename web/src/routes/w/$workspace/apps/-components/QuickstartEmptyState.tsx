import { useState } from "react";

import { CliHint } from "@/components/shared/CliHint";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { Panel } from "@/components/shared/Panel";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { languages } from "@/lib/languages";

export function QuickstartEmptyState() {
  const [chosen, setChosen] = useState(languages[0].name);

  return (
    <Tabs value={chosen} onValueChange={setChosen} className="h-full">
      <Panel
        title="Run your first function"
        className="h-full"
        headerClassName="py-0"
        contentClassName="p-0"
        action={
          <LinearTabsList ariaLabel="Language" className="border-b-0">
            {languages.map(({ name }) => (
              <LinearTab key={name} value={name}>
                {name}
              </LinearTab>
            ))}
          </LinearTabsList>
        }
      >
        {languages.map(({ name, quickstart }) => (
          <TabsContent key={name} value={name}>
            <QuickstartSteps
              steps={[
                {
                  title: "Install and sign in",
                  commands: ["uv tool install lazycloud-client", "lazycloud login"],
                },
                { title: "Download the project", commands: quickstart.project },
                { title: "Run the function", commands: quickstart.run },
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
