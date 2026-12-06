import { Check } from "lucide-react";

import { cn } from "@/lib/utils";

import { BentoGrid, floating } from "./Bento";
import { SectionHeading, section, shell } from "./MarketingPrimitives";

const skills = [
  { name: "lazycloud", use: "Build and deploy on LazyCloud" },
  { name: "structure", use: "One owner and one copy of everything" },
  { name: "fix", use: "Find the cause before changing code" },
  { name: "tests", use: "Test what is costly to get wrong" },
  { name: "design", use: "Interfaces that read clearly" },
  { name: "review", use: "A final check before every pull request" },
  { name: "commits", use: "History a person can read" },
  { name: "cicd", use: "Checks on every change, deploys on a tag" },
  { name: "writing", use: "Plain, short prose" },
] as const;

const rules = { name: "AGENTS.md", use: "Project rules the agent always follows" } as const;

function Written({ name, done }: { name: string; done: boolean }) {
  return (
    <span
      className={cn(
        "flex items-center gap-2 transition-colors duration-500",
        !done && "text-muted-foreground/40",
      )}
    >
      <Check
        className={cn("size-3.5 shrink-0 transition-colors duration-500", done && "text-positive")}
      />
      {name}
    </span>
  );
}

export function StackVisual({ tick }: { tick: number }) {
  return (
    <div className={cn(floating, "inset-x-6 top-6 font-mono text-xs sm:inset-x-10 lg:top-10")}>
      <p className="border-b border-input px-4 py-3">
        <span className="text-muted-foreground">$ </span>lazycloud stack init
      </p>
      <p className="px-4 pt-3 text-2xs text-muted-foreground">.agents/skills/</p>
      <div className="grid grid-cols-2 gap-x-4 gap-y-2 px-4 py-3">
        {skills.map((skill, index) => (
          <Written done={tick >= index} key={skill.name} name={skill.name} />
        ))}
      </div>
      <p className="border-t border-input px-4 py-3">
        <Written done={tick >= skills.length} name={rules.name} />
      </p>
    </div>
  );
}

export function LazyStackSection() {
  return (
    <section id="lazystack" className={section}>
      <div className={shell}>
        <SectionHeading
          title={
            <>
              LazyStack. <em>Clean code from every agent.</em>
            </>
          }
          body="Nine skills and a rules file that hold agent code to the standards of a careful engineer. One command adds them to Claude Code, Codex and Cursor."
        />
        <BentoGrid columns="lg:grid-cols-[2fr_3fr]">
          {(tick) => (
            <>
              <div className="bento-stage min-h-80 bg-background" aria-hidden="true">
                <StackVisual tick={tick} />
              </div>
              <dl className="grid content-center bg-background">
                {[...skills, rules].map((item, index) => (
                  <div
                    className={cn(
                      "grid gap-x-6 gap-y-1 border-b border-input px-6 py-3 transition-colors duration-500 last:border-b-0 sm:grid-cols-[7rem_1fr] sm:px-8",
                      tick === index && "bg-muted",
                    )}
                    key={item.name}
                  >
                    <dt className="font-mono text-sm">{item.name}</dt>
                    <dd className="text-sm text-muted-foreground">{item.use}</dd>
                  </div>
                ))}
              </dl>
            </>
          )}
        </BentoGrid>
      </div>
    </section>
  );
}
