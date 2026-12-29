import type { Schemas } from "@/lib/api/client";
import type { HttpRequest } from "@/lib/api/invoke";
import { namedParameters, type ClientContract } from "@/lib/client-contract";
import type { JsonValue } from "@/lib/json";

export const PLAYGROUND_KINDS = new Set<Schemas["WorkloadKind"]>(["function", "endpoint"]);

const PRIMITIVE_TYPES = ["string", "integer", "number", "boolean"] as const;
type PrimitiveType = (typeof PRIMITIVE_TYPES)[number];

export type PlaygroundField = {
  name: string;
  type: PrimitiveType;
  required: boolean;
  defaultText: string;
};

function primitiveType(value: string | undefined): PrimitiveType | null {
  return (PRIMITIVE_TYPES as readonly string[]).includes(value ?? "")
    ? (value as PrimitiveType)
    : null;
}

export function playgroundFields(
  contract: ClientContract | null | undefined,
): PlaygroundField[] | null {
  if (!contract || contract.parameters.some(({ kind }) => kind === "rest_keyword")) return null;
  const fields: PlaygroundField[] = [];
  for (const parameter of namedParameters(contract)) {
    const rawType = parameter.json_schema.type;
    const type = primitiveType(typeof rawType === "string" ? rawType : undefined);
    if (!type) return null;
    fields.push({
      name: parameter.name,
      type,
      required: parameter.required,
      defaultText:
        parameter.default === null || parameter.default === undefined
          ? ""
          : JSON.stringify(parameter.default),
    });
  }
  return fields;
}

export type BuildBodyResult =
  { body: Record<string, JsonValue>; error?: undefined } | { body?: undefined; error: string };

export function buildBody(
  fields: PlaygroundField[],
  values: Record<string, string>,
): BuildBodyResult {
  const body: Record<string, JsonValue> = {};
  for (const field of fields) {
    const raw = (values[field.name] ?? "").trim();
    if (raw === "") {
      if (field.required) return { error: `${field.name} is required` };
      continue;
    }
    switch (field.type) {
      case "string":
        body[field.name] = values[field.name] ?? "";
        break;
      case "integer": {
        if (!/^-?\d+$/.test(raw)) return { error: `${field.name} must be an integer` };
        body[field.name] = Number(raw);
        break;
      }
      case "number": {
        const parsed = Number(raw);
        if (Number.isNaN(parsed)) return { error: `${field.name} must be a number` };
        body[field.name] = parsed;
        break;
      }
      case "boolean": {
        if (raw !== "true" && raw !== "false") {
          return { error: `${field.name} must be true or false` };
        }
        body[field.name] = raw === "true";
        break;
      }
    }
  }
  return { body };
}

/** POSIX shell single-quoting: close, escaped quote, reopen. */
export function shellSingleQuote(value: string): string {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

export function curlSnippet({ url, method, body }: HttpRequest): string {
  return [
    `curl -X ${method} ${shellSingleQuote(url)}`,
    `  -H "Authorization: Bearer $LAZYCLOUD_TOKEN"`,
    ...(body === undefined
      ? []
      : [
          `  -H 'Content-Type: application/json'`,
          `  -d ${shellSingleQuote(JSON.stringify(body))}`,
        ]),
  ].join(" \\\n");
}
