import { create } from "zustand";
import { persist } from "zustand/middleware";

import type { Schemas } from "@/lib/api/client";

import { LANGUAGES } from "./index";

type Runtime = Schemas["Runtime"];

type LanguageChoiceState = {
  runtime: Runtime;
  choose: (runtime: string) => void;
};

function isRuntime(value: unknown): value is Runtime {
  return typeof value === "string" && Object.hasOwn(LANGUAGES, value);
}

export const runtimes = Object.keys(LANGUAGES).filter(isRuntime);

export const useLanguageChoice = create<LanguageChoiceState>()(
  persist(
    (set) => ({
      runtime: "python",
      choose: (runtime) => {
        if (isRuntime(runtime)) set({ runtime });
      },
    }),
    {
      name: "lazycloud.language",
      merge: (stored, state) => {
        const saved =
          typeof stored === "object" && stored && "runtime" in stored ? stored.runtime : undefined;
        return isRuntime(saved) ? { ...state, runtime: saved } : state;
      },
    },
  ),
);
