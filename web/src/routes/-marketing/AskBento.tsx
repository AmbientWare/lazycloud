import { CircleCheck } from "lucide-react";

import { cn } from "@/lib/utils";

import { BentoCell, BentoGrid, floating } from "./Bento";
import { SectionHeading, section, shell } from "./MarketingPrimitives";

const requests = [
  { item: "Design team laptops", amount: "$7,200", approvedAt: 0 },
  { item: "Trade show booth", amount: "$6,500", approvedAt: 4 },
  { item: "Analytics licence", amount: "$1,900", approvedAt: 0 },
  { item: "Office chairs", amount: "$3,150", approvedAt: 0 },
] as const;

function ToolVisual({ tick }: { tick: number }) {
  const approved = tick >= 4;
  return (
    <>
      <div className={cn(floating, "top-2 -right-10 left-6 sm:left-10")}>
        <p className="border-b border-input px-4 py-3 text-sm font-medium">Purchase requests</p>
        {requests.map((request) => {
          const done = tick >= request.approvedAt;
          return (
            <div
              className="grid grid-cols-[auto_1fr_auto] items-center gap-3 px-4 py-2.5 text-sm last:opacity-40 sm:grid-cols-[auto_1fr_5rem_8rem]"
              key={request.item}
            >
              <CircleCheck
                className={cn(
                  "size-4 transition-colors duration-500",
                  done ? "text-positive" : "text-warning",
                )}
              />
              <span className="truncate">{request.item}</span>
              <span className="font-mono text-xs text-muted-foreground">{request.amount}</span>
              <span className="text-xs text-muted-foreground max-sm:hidden">
                {done ? "Approved" : "Pending"}
              </span>
            </div>
          );
        })}
      </div>
      <div className={cn(floating, "top-32 right-6 w-44 p-4 max-sm:hidden")}>
        <p className="text-xs text-muted-foreground">Trade show booth</p>
        <p className="mt-1 text-base font-semibold">$6,500</p>
        <span
          className={cn(
            "mt-3 block py-1.5 text-center text-xs font-medium transition-colors duration-500",
            approved ? "bg-muted text-positive" : "bg-foreground text-background",
          )}
        >
          {approved ? "Approved" : "Approve"}
        </span>
      </div>
    </>
  );
}

const revenue =
  "M0 78L8 60L16 78L26 78L33 66L40 80L50 52L57 60L66 60L73 34L80 62L87 46L93 46L100 18";

function DashboardVisual() {
  return (
    <>
      <div className="bento-sweep absolute inset-0">
        <svg
          className="bento-sweep-chart absolute inset-0 h-full w-full"
          viewBox="0 0 100 100"
          preserveAspectRatio="none"
        >
          <defs>
            <linearGradient id="ask-revenue-fill" x1="0" x2="0" y1="0" y2="1">
              <stop offset="0" stopColor="var(--brand)" stopOpacity="0.45" />
              <stop offset="1" stopColor="var(--brand)" stopOpacity="0" />
            </linearGradient>
          </defs>
          <path d={`${revenue}V100H0Z`} fill="url(#ask-revenue-fill)" />
          <path
            className="fill-none stroke-brand"
            d={revenue}
            strokeWidth="1.5"
            vectorEffect="non-scaling-stroke"
          />
        </svg>
        <i className="bento-sweep-line absolute inset-y-0 w-px bg-foreground/40" />
      </div>
      <div className={cn(floating, "top-2 left-6 px-4 py-3 sm:left-10")}>
        <p className="text-2xs text-muted-foreground">Revenue this week</p>
        <p className="readout text-figure">$48,210</p>
        <p className="text-2xs text-positive">Up 12% on last week</p>
      </div>
    </>
  );
}

const schedules = [
  { name: "Weekly sales summary", when: "Mon 09:00" },
  { name: "Invoice reminders", when: "Daily" },
  { name: "CRM sync", when: "Hourly" },
  { name: "Stock alerts", when: "Hourly" },
] as const;

function ScheduleVisual({ tick }: { tick: number }) {
  const running = tick < 8 ? Math.floor(tick / 2) : -1;
  return (
    <div className={cn(floating, "top-2 -right-6 -bottom-6 left-6 sm:left-8")}>
      {schedules.map((schedule, index) => (
        <div
          className="flex items-center gap-3 border-b border-input px-4 py-3 text-sm last:opacity-40"
          key={schedule.name}
        >
          <CircleCheck
            className={cn(
              "size-4 shrink-0 transition-colors duration-500",
              index === running ? "text-brand" : "text-positive",
            )}
          />
          <span className="truncate">{schedule.name}</span>
          <span
            className={cn(
              "ml-auto shrink-0 pr-6 text-xs",
              index === running ? "text-brand" : "text-muted-foreground",
            )}
          >
            {index === running ? "Running" : schedule.when}
          </span>
        </div>
      ))}
    </div>
  );
}

const fields = [
  { label: "Vendor", value: "Acme Supply" },
  { label: "Total", value: "$1,284.00" },
  { label: "Due", value: "14 March" },
] as const;

function DocumentVisual({ tick }: { tick: number }) {
  return (
    <>
      <div className={cn(floating, "top-2 left-6 flex w-28 flex-col gap-2.5 p-4 sm:left-8")}>
        {["w-12", "w-full", "w-16", "w-full", "w-14", "w-full", "w-10"].map((width, index) => (
          <i className={cn("h-1.5 bg-muted-foreground/30", width)} key={index} />
        ))}
        <i className="mt-2 h-1.5 w-full bg-brand" />
        <i className="bento-scan absolute inset-x-0 h-px bg-brand" />
      </div>
      <i className="absolute top-20 left-34 h-px w-10 bg-muted-foreground/50 sm:left-36" />
      <div className={cn(floating, "top-8 -right-4 left-44 sm:left-46")}>
        {fields.map((field, index) => (
          <div
            className="flex justify-between gap-3 border-b border-input px-4 py-2.5 text-xs last:border-b-0"
            key={field.label}
          >
            <span className="text-muted-foreground">{field.label}</span>
            <span
              className={cn(
                "truncate pr-4 font-medium transition-opacity duration-500",
                tick <= index * 2 && "opacity-0",
              )}
            >
              {field.value}
            </span>
          </div>
        ))}
      </div>
    </>
  );
}

const lossLines = [
  {
    tone: "stroke-muted-foreground/60",
    d: "M0 12L8 30L14 24L22 44L30 38L38 56L46 50L56 66L66 62L78 74L90 72L100 80",
  },
  { tone: "stroke-positive", d: "M0 20L10 28L18 40L28 42L36 54L48 58L58 68L70 70L82 78L100 84" },
  { tone: "stroke-brand", d: "M0 8C20 48 44 70 100 88" },
] as const;

function TrainingVisual() {
  return (
    <div className={cn(floating, "top-2 -right-6 -bottom-6 left-6 flex flex-col sm:left-8")}>
      <p className="border-b border-input px-4 py-3 text-sm font-medium">Loss</p>
      <svg
        className="bento-wipe min-h-0 w-full flex-1 fill-none p-4 pb-10"
        viewBox="0 0 100 100"
        preserveAspectRatio="none"
      >
        {lossLines.map((line) => (
          <path
            className={line.tone}
            d={line.d}
            key={line.tone}
            strokeWidth="1.5"
            vectorEffect="non-scaling-stroke"
          />
        ))}
      </svg>
    </div>
  );
}

export function AskBento() {
  return (
    <section id="asks" className={section}>
      <div className={shell}>
        <SectionHeading
          title={
            <>
              What will your <em>agent build?</em>
            </>
          }
        />
        <BentoGrid>
          {(tick) => (
            <>
              <BentoCell
                size="large"
                title="Internal tools"
                body="Review purchase requests in a web app and post each decision to Slack."
                example={{ app: "purchase-approvals", workload: "Web app" }}
              >
                <ToolVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="large"
                title="Live dashboards"
                body="Compare weekly revenue with fresh data from Stripe every 15 minutes."
                example={{ app: "revenue-dashboard", workload: "Web app" }}
              >
                <DashboardVisual />
              </BentoCell>
              <BentoCell
                size="small"
                title="Scheduled reports"
                body="Query Postgres every Monday and send a sales report by email and Slack."
                example={{ app: "weekly-reports", workload: "Schedule" }}
              >
                <ScheduleVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="small"
                title="Document processing"
                body="Extract invoice totals from PDFs, flag errors, and export a CSV."
                example={{ app: "invoice-reader", workload: "API" }}
              >
                <DocumentVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="small"
                title="GPU training"
                body="Fine-tune a model with LoRA and compare it with the base model."
                example={{ app: "lora-fine-tune", workload: "GPU job" }}
              >
                <TrainingVisual />
              </BentoCell>
            </>
          )}
        </BentoGrid>
      </div>
    </section>
  );
}
