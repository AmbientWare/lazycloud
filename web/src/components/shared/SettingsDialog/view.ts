import { pickOption } from "@/lib/utils";

const SETTINGS_VIEWS = ["billing", "tokens", "compute", "domains", "webhooks", "admin"] as const;

export type SettingsView = (typeof SETTINGS_VIEWS)[number];

export function settingsView(value: unknown): SettingsView | undefined {
  return pickOption(value, SETTINGS_VIEWS);
}
