import { countLabel } from "@/lib/format";

type Ceiling = number | undefined;

const UNLIMITED = "Unlimited";

export function limitFigure(limit: Ceiling): string {
  return limit === undefined ? UNLIMITED : limit.toLocaleString();
}

export function limitPhrase(limit: Ceiling, singular: string, plural = `${singular}s`): string {
  return limit === undefined ? `${UNLIMITED} ${plural}` : countLabel(limit, singular, plural);
}

export function memberLimitFigure(limit: Ceiling): string {
  if (limit === undefined) return UNLIMITED;
  return limit === 1 ? "Just you" : limit.toLocaleString();
}

export function memberLimitPhrase(limit: Ceiling): string {
  if (limit === undefined) return `${UNLIMITED} members`;
  return limit === 1 ? "Just you" : countLabel(limit, "member");
}

export function diskAllowanceFigure(gib: number): string {
  if (gib === 0) return "Not included";
  return gib % 1024 === 0 ? `${(gib / 1024).toLocaleString()} TiB` : `${gib.toLocaleString()} GiB`;
}

function everyModel(granted: readonly string[], offered: readonly string[]): boolean {
  return offered.length > 0 && offered.every((model) => granted.includes(model));
}

export function gpuModelsLabel(granted: readonly string[], offered: readonly string[]): string {
  return everyModel(granted, offered) ? "All available models" : granted.join(", ");
}

export function gpuModelsPhrase(granted: readonly string[], offered: readonly string[]): string {
  return everyModel(granted, offered) ? "All available GPU models" : `${granted.join(", ")} GPUs`;
}

export function usagePhrase(
  used: number,
  limit: Ceiling,
  singular: string,
  plural = `${singular}s`,
): string {
  if (limit === undefined) return countLabel(used, singular, plural);
  return `${used.toLocaleString()} of ${countLabel(limit, singular, plural)}`;
}
