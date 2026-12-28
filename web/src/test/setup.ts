import "@testing-library/jest-dom/vitest";

import { cleanup, configure } from "@testing-library/react";
import { afterEach } from "vitest";

// Bounds a hang, like testTimeout: the default second fails on a loaded machine.
configure({ asyncUtilTimeout: 30_000 });

afterEach(cleanup);

// jsdom has neither: a Radix checkbox in a form measures itself, and an open select scrolls to its choice.
globalThis.ResizeObserver = class {
  observe() {}
  unobserve() {}
  disconnect() {}
};
Element.prototype.scrollIntoView = () => undefined;
