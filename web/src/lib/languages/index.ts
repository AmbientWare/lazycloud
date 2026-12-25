import type { Schemas } from "@/lib/api/client";

import { golang } from "./go";
import type { Language } from "./language";
import { python } from "./python";

/** Every SDK language, by the runtime a release names. */
export const LANGUAGES: Record<Schemas["Runtime"], Language> = { python, go: golang };

export const languages: Language[] = Object.values(LANGUAGES);
