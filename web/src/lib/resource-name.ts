const RESOURCE_NAME_PATTERN = /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/;

/** Why the API would refuse a machine or database name, or null when it would take it. */
export function resourceNameError(name: string): string | null {
  if (name.length === 0) return "Enter a name.";
  if (name.length > 63) return "Use at most 63 characters.";
  if (!RESOURCE_NAME_PATTERN.test(name)) {
    return "Use lowercase letters, digits, and hyphens, starting and ending with a letter or digit.";
  }
  return null;
}
