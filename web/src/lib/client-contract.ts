import type { Schemas } from "@/lib/api/client";
import type { JsonValue } from "@/lib/json";

export type ClientContract = Schemas["ClientContract"];

const REST: Schemas["ParameterKind"][] = ["rest_positional", "rest_keyword"];

export function namedParameters(contract: ClientContract): Schemas["ClientParameter"][] {
  return contract.parameters.filter((parameter) => !REST.includes(parameter.kind));
}

export function exampleBody(
  contract: ClientContract | null | undefined,
): Record<string, JsonValue> {
  const body: Record<string, JsonValue> = {};
  for (const parameter of contract ? namedParameters(contract) : []) {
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
