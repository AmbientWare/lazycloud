import { vi } from "vitest";

// jsdom has no ResizeObserver, and a Radix checkbox in a form measures itself.
export function stubResizeObserver() {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
}
