import { useEffect, useRef, useState } from "react";

import { useReducedMotion } from "@/hooks/use-media-query";
import { watchOnScreen } from "@/lib/on-screen";

export function usePreviewActivity<T extends HTMLElement = HTMLDivElement>({
  threshold = 0.01,
  rootMargin = "0px",
}: { threshold?: number; rootMargin?: string } = {}) {
  const previewRef = useRef<T>(null);
  const [active, setActive] = useState(false);
  const reducedMotion = useReducedMotion();

  useEffect(() => {
    const preview = previewRef.current;
    if (!preview) return;
    return watchOnScreen(preview, setActive, { threshold, rootMargin });
  }, [threshold, rootMargin]);

  const animationState = reducedMotion ? "settled" : active ? "running" : "paused";
  return { active, previewRef, animationState };
}

export function usePreviewClock({
  active,
  tickMs,
  step = 1,
  loopAfter,
  initial = 0,
  settled,
}: {
  active: boolean;
  tickMs: number;
  step?: number;
  loopAfter?: number;
  initial?: number;
  settled: number;
}): number {
  const reducedMotion = useReducedMotion();
  const [clock, setClock] = useState(initial);

  useEffect(() => {
    if (reducedMotion || !active) return;
    const timer = window.setInterval(
      () => setClock((clock) => (loopAfter !== undefined && clock >= loopAfter ? 0 : clock + step)),
      tickMs,
    );
    return () => window.clearInterval(timer);
  }, [active, reducedMotion, tickMs, step, loopAfter]);

  return reducedMotion ? settled : clock;
}
