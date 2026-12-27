import type { Schemas } from "@/lib/api/client";
import { useLanguageChoice } from "@/lib/languages/choice";

import { goSamples } from "./go";
import { pythonSamples } from "./python";
import type { LanguageSamples } from "./sample";

export const SAMPLES: Record<Schemas["Runtime"], LanguageSamples> = {
  python: pythonSamples,
  go: goSamples,
};

export function useSamples(): LanguageSamples {
  return SAMPLES[useLanguageChoice((state) => state.runtime)];
}
