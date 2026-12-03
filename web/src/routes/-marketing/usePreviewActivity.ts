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
  loopAfter,
  settled,
}: {
  active: boolean;
  tickMs: number;
  loopAfter?: number;
  settled: number;
}): number {
  const reducedMotion = useReducedMotion();
  const [clock, setClock] = useState(0);

  useEffect(() => {
    if (reducedMotion || !active) return;
    const timer = window.setInterval(
      () => setClock((clock) => (loopAfter !== undefined && clock >= loopAfter ? 0 : clock + 1)),
      tickMs,
    );
    return () => window.clearInterval(timer);
  }, [active, reducedMotion, tickMs, loopAfter]);

  return reducedMotion ? settled : clock;
}
