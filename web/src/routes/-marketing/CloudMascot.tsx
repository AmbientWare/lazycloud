import { useEffect, useRef, useState, type RefObject } from "react";

import { watchOnScreen } from "@/lib/on-screen";

type CanvasRef = RefObject<HTMLCanvasElement | null>;

export function FireworksOverlay({ canvas }: { canvas: CanvasRef }) {
  return (
    <canvas
      ref={canvas}
      className="pointer-events-none absolute inset-0 z-3 h-full w-full"
      data-marketing-overlay=""
      aria-hidden="true"
    />
  );
}

export function CloudMascot({ fireworks, className }: { fireworks: CanvasRef; className: string }) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const stage = useRef<HTMLDivElement>(null);
  const [error, setError] = useState(false);

  useEffect(() => {
    const target = canvas.current;
    const frame = stage.current;
    const sparks = fireworks.current;
    if (!target || !frame || !sparks) return;
    let disposed = false;
    let instance: { dispose: () => void } | undefined;
    const stopWatching = watchOnScreen(
      sparks,
      (visible) => {
        if (!visible) return;
        stopWatching();
        void import("./cloudMascotScene")
          .then(({ createCloudMascotScene }) => {
            if (disposed) return;
            instance = createCloudMascotScene(target, frame, sparks);
          })
          .catch((cause: unknown) => {
            console.error("Cloud animation could not load", cause);
            if (!disposed) setError(true);
          });
      },
      { rootMargin: "160px" },
    );
    return () => {
      stopWatching();
      disposed = true;
      instance?.dispose();
    };
  }, [fireworks]);

  return (
    <div ref={stage} className={className}>
      <canvas
        ref={canvas}
        className="block size-full"
        role="img"
        aria-label="A smiling blue ASCII cloud that follows your cursor and reacts to fireworks."
      />
      {error && (
        <p
          className="absolute inset-x-0 top-1/2 text-center text-sm text-muted-foreground"
          role="status"
        >
          The cloud could not load. Please reload the page.
        </p>
      )}
    </div>
  );
}
