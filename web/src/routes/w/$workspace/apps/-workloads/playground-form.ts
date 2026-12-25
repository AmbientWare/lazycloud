import type { Schemas } from "@/lib/api/client";
import type { JsonValue } from "@/lib/json";

export const PLAYGROUND_KINDS = new Set<Schemas["WorkloadKind"]>(["function", "endpoint"]);

export type ClientContract = Schemas["ClientContract"];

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

const REST: Schemas["ParameterKind"][] = ["rest_positional", "rest_keyword"];

export function playgroundFields(
  contract: ClientContract | null | undefined,
): PlaygroundField[] | null {
  if (!contract) return null;
  const fields: PlaygroundField[] = [];
  for (const parameter of contract.parameters) {
    if (REST.includes(parameter.kind)) continue;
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

export function exampleBody(
  contract: ClientContract | null | undefined,
): Record<string, JsonValue> {
  const body: Record<string, JsonValue> = {};
  for (const parameter of contract?.parameters ?? []) {
    if (REST.includes(parameter.kind)) continue;
    if (parameter.default !== null && parameter.default !== undefined) {
      body[parameter.name] = parameter.default as JsonValue;
      continue;
    }
    const type = typeof parameter.json_schema.type === "string" ? parameter.json_schema.type : "";
    body[parameter.name] = placeholderValue(type);
  }
  return body;
}

function placeholderValue(type: string): JsonValue {
  switch (type) {
    case "string":
      return "";
    case "integer":
    case "number":
      return 0;
    case "boolean":
      return false;
    case "array":
      return [];
    case "object":
      return {};
    default:
      return null;
  }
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

export function curlSnippet(url: string, body?: JsonValue, method = "POST"): string {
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

export function pythonSnippet(url: string, body?: JsonValue, method = "POST"): string {
  return [
    "import os",
    "",
    "import requests",
    "",
    `token = os.environ["LAZYCLOUD_TOKEN"]`,
    "",
    "response = requests.request(",
    `    ${JSON.stringify(method)},`,
    `    ${JSON.stringify(url)},`,
    `    headers={"Authorization": f"Bearer {token}"},`,
    ...(body === undefined ? [] : [`    json=${pythonLiteral(body, 4)},`]),
    ")",
    "response.raise_for_status()",
    body === undefined ? "print(response.text)" : "print(response.json())",
  ].join("\n");
}

const PYTHON_LITERAL_WIDTH = 58;

export function pythonLiteral(value: JsonValue, indent: number): string {
  const flat = flatPythonLiteral(value);
  if (value === null || typeof value !== "object") return flat;
  if (indent + flat.length <= PYTHON_LITERAL_WIDTH) return flat;

  const entries = Array.isArray(value)
    ? value.map((item) => pythonLiteral(item, indent + 4))
    : Object.entries(value).map(
        ([key, item]) => `${JSON.stringify(key)}: ${pythonLiteral(item, indent + 4)}`,
      );
  const [open, close] = Array.isArray(value) ? ["[", "]"] : ["{", "}"];
  const inner = entries.map((entry) => `${" ".repeat(indent + 4)}${entry},`).join("\n");
  return `${open}\n${inner}\n${" ".repeat(indent)}${close}`;
}

function flatPythonLiteral(value: JsonValue): string {
  if (value === null) return "None";
  if (typeof value === "boolean") return value ? "True" : "False";
  if (typeof value === "number") return JSON.stringify(value);
  if (typeof value === "string") return JSON.stringify(value);
  if (Array.isArray(value)) {
    if (value.length === 0) return "[]";
    return `[${value.map((item) => flatPythonLiteral(item)).join(", ")}]`;
  }
  const entries = Object.entries(value);
  if (entries.length === 0) return "{}";
  const inner = entries
    .map(([key, item]) => `${JSON.stringify(key)}: ${flatPythonLiteral(item)}`)
    .join(", ");
  return `{${inner}}`;
}
