import { CornerDownLeft, TrendingDown } from "lucide-react";
import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

import { floating } from "./Bento";
import { usePreviewActivity, usePreviewClock } from "./usePreviewActivity";

const callTimes = ["9:00", "10:30", "1:00", "2:30", "3:00", "4:30"] as const;

const requests: readonly { ask: string; name: string; parts: readonly ReactNode[] }[] = [
  {
    ask: "Build a booking page for calls",
    name: "Book a call",
    parts: [
      <p className="text-xs text-muted-foreground">Tuesday, pick a time</p>,
      <div className="mt-3 grid grid-cols-3 gap-2 text-center text-xs">
        {callTimes.map((time) => (
          <span
            className={cn(
              "border py-1.5",
              time === "10:30" ? "border-brand bg-brand/10" : "border-input",
            )}
            key={time}
          >
            {time}
          </span>
        ))}
      </div>,
    ],
  },
  {
    ask: "Build a support chatbot",
    name: "Support chatbot",
    parts: [
      <p className="ml-auto w-fit bg-brand/10 px-3 py-2 text-xs">Can I return a sale item?</p>,
      <p className="mt-2.5 w-fit border border-input px-3 py-2 text-xs">
        Yes, within 30 days of delivery.
      </p>,
    ],
  },
  {
    ask: "Build a price tracker",
    name: "Price tracker",
    parts: [
      <p className="flex justify-between gap-3 text-xs">
        Northside Coffee <span className="font-mono">$14.00</span>
      </p>,
      <p className="mt-3 flex justify-between gap-3 text-xs">
        Harbor Roasters <span className="font-mono">$12.50</span>
      </p>,
      <p className="mt-4 flex items-center gap-2 bg-brand/10 px-3 py-2 text-xs">
        <TrendingDown className="size-4 shrink-0 text-brand" />
        Harbor Roasters dropped by $2.00
      </p>,
    ],
  },
];

const TICK_MS = 50;
const REQUEST_TICKS = 150;
const SEND_PAUSE = 8;
const PART_TICKS = 14;

export function RequestVisual() {
  const { active, previewRef } = usePreviewActivity<HTMLDivElement>({ threshold: 0.15 });
  const clock = usePreviewClock({
    active,
    tickMs: TICK_MS,
    loopAfter: requests.length * REQUEST_TICKS - 1,
    settled: REQUEST_TICKS - 1,
  });
  const request = requests[Math.floor(clock / REQUEST_TICKS)];
  const tick = clock % REQUEST_TICKS;
  const typing = tick < request.ask.length;
  const building = tick - request.ask.length - SEND_PAUSE;
  const built = Math.floor(building / PART_TICKS);
  const live = built > request.parts.length;
  return (
    <div className="absolute inset-0" ref={previewRef}>
      <p
        className={cn(
          floating,
          "top-2 right-6 left-6 flex items-center justify-between gap-3 px-4 py-3 text-sm sm:left-10",
        )}
      >
        <span className="flex min-w-0 items-center overflow-hidden whitespace-pre">
          {request.ask.slice(0, tick)}
          {typing && <i className="ml-px h-4 w-px shrink-0 bg-brand" />}
        </span>
        <CornerDownLeft
          className={cn(
            "size-4 shrink-0 transition-colors",
            !typing && building < PART_TICKS ? "text-brand" : "text-muted-foreground",
          )}
        />
      </p>
      <div
        className={cn(
          floating,
          "top-18 -right-10 -bottom-6 left-6 sm:left-10",
          building < 0 ? "opacity-0" : "opacity-100 transition-opacity duration-500",
        )}
        key={request.name}
      >
        <div className="flex items-center justify-between gap-3 border-b border-input py-3 pr-14 pl-4 text-sm">
          <span className="font-medium">{request.name}</span>
          <span className={cn("text-xs", live ? "text-positive" : "text-brand")}>
            {live ? "Live" : "Building"}
          </span>
        </div>
        <div className="py-4 pr-14 pl-4">
          {request.parts.map((part, index) => (
            <div
              className={cn(
                "transition-opacity duration-500",
                index < built ? "opacity-100" : "opacity-0",
              )}
              key={index}
            >
              {part}
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
