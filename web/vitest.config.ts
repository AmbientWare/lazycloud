import path from "node:path";

import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

const domTests = ["src/**/*.test.tsx", "src/**/controller.test.ts"];

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: { "@": path.resolve(import.meta.dirname, "./src") },
  },
  test: {
    // Bounds a hang, not a test's speed: a loaded machine still passes.
    testTimeout: 60_000,
    projects: [
      {
        extends: true,
        test: {
          name: "node",
          environment: "node",
          setupFiles: ["./src/test/isolation.ts"],
          include: ["src/**/*.test.ts"],
          exclude: domTests,
        },
      },
      {
        extends: true,
        test: {
          name: "dom",
          environment: "jsdom",
          setupFiles: ["./src/test/isolation.ts", "./src/test/setup.ts"],
          include: domTests,
        },
      },
    ],
    coverage: {
      provider: "v8",
      reporter: ["text"],
    },
  },
});
