import type { Schemas } from "@/lib/api/client";

import { golang } from "./go";
import type { Language } from "./language";
import { python } from "./python";

export const LANGUAGES: Record<Schemas["Runtime"], Language> = { python, go: golang };

export const languages: Language[] = Object.values(LANGUAGES);
