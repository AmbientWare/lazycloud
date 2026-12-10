import { onTestFinished } from "vitest";

// jsdom has no scrollIntoView, and an open Radix select scrolls to its choice.
export function stubScrollIntoView() {
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: () => undefined,
  });
  onTestFinished(() => {
    Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  });
}
