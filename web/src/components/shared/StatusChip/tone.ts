import type { BadgeTone } from "@/components/ui/badge";

const TONES: Record<string, BadgeTone> = {
  queued: "warning",
  running: "success",
  succeeded: "success",
  failed: "danger",
  pending: "warning",
  starting: "warning",
  ready: "success",
  ok: "success",
  active: "success",
  deployed: "success",
  delivered: "success",
  true: "success",
  complete: "success",
  completed: "success",
  success: "success",
  healthy: "success",
  retry: "warning",
  retrying: "warning",
  building: "warning",
  warning: "warning",
  error: "danger",
  timeout: "danger",
  expired: "danger",
  unhealthy: "danger",
  "not ok": "danger",
  "waiting for stack": "warning",
  creating: "warning",
  applying: "warning",
  "stack failed": "danger",
};

const TONE_TEXT: Record<BadgeTone, string> = {
  success: "text-positive",
  warning: "text-warning",
  danger: "text-destructive",
  muted: "text-muted-foreground",
};

export function statusTone(status: string): BadgeTone {
  return TONES[status.toLowerCase()] ?? "muted";
}

export function statusTextClass(status: string): string {
  return TONE_TEXT[statusTone(status)];
}
