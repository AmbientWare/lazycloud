import { useEffect, useMemo, useRef, useState } from "react";

import type { Schemas } from "@/lib/api/client";

const LINGER_MS = 4000;

type Departed = { container: Schemas["Container"]; until: number };

export function useLingeringContainers(
  live: Schemas["Container"][] | undefined,
): Schemas["Container"][] | undefined {
  const [departed, setDeparted] = useState<Departed[]>([]);
  const previous = useRef<Schemas["Container"][]>([]);

  useEffect(() => {
    if (!live) return;
    const ids = new Set(live.map((container) => container.id));
    const left = previous.current.filter((container) => !ids.has(container.id));
    previous.current = live;
    if (left.length === 0) return;
    const until = Date.now() + LINGER_MS;
    setDeparted((current) => [
      ...current,
      ...left.map((container) => ({
        container: { ...container, state: "stopped" as const },
        until,
      })),
    ]);
  }, [live]);

  useEffect(() => {
    if (departed.length === 0) return;
    const next = Math.min(...departed.map((item) => item.until));
    const timer = setTimeout(
      () => setDeparted((current) => current.filter((item) => item.until > Date.now())),
      Math.max(0, next - Date.now()) + 20,
    );
    return () => clearTimeout(timer);
  }, [departed]);

  return useMemo(() => {
    if (!live || departed.length === 0) return live;
    const ids = new Set(live.map((container) => container.id));
    return [...live, ...departed.map((item) => item.container).filter((c) => !ids.has(c.id))].sort(
      (left, right) => right.created_at.localeCompare(left.created_at),
    );
  }, [live, departed]);
}
