import type { Schemas } from "@/lib/api/client";
import { exampleBody, namedParameters, type ClientContract } from "@/lib/client-contract";
import type { JsonValue } from "@/lib/json";

type JsonSchema = Schemas["ClientParameter"]["json_schema"];

/** A Go type, and how a value of it is written; null when the call leaves it out. */
type GoType = { text: string; literal: (value: JsonValue) => string | null };

/** A member keeps the schema its `$ref`s resolve in. */
type Member = { name: string; schema: JsonSchema; required: boolean; root: JsonSchema };

export type GoInput = { type: string; literal: string };

const INITIALISMS =
  /^(api|cpu|css|gpu|html|http|https|id|ip|json|ram|sql|tls|ui|uid|uri|url|uuid|xml)$/i;

/** Indents and pads columns as gofmt does. */
function aligned(rows: string[][]): string {
  const widths = rows[0].map((_, column) => Math.max(...rows.map((row) => row[column].length)));
  return rows
    .map((row) => `\t${row.map((cell, column) => cell.padEnd(widths[column])).join(" ")}`.trimEnd())
    .join("\n");
}

function words(name: string): string[] {
  return name.split(/[^A-Za-z0-9]+/).filter(Boolean);
}

/** The exported Go name for a name in JSON or in the platform. */
export function exportedName(name: string): string {
  const joined = words(name)
    .map((word) =>
      INITIALISMS.test(word) ? word.toUpperCase() : word[0].toUpperCase() + word.slice(1),
    )
    .join("");
  return /^[A-Z]/.test(joined) ? joined : `X${joined}`;
}

/** The variable a program is likely to keep a workload in. */
export function variableName(name: string, reserved: Set<string>): string {
  const [first = "x", ...rest] = words(name);
  const start = first.replace(/^[A-Z]+(?![a-z])|^[A-Z]/, (capitals) => capitals.toLowerCase());
  const joined = start + rest.map((word) => exportedName(word)).join("");
  const variable = /^[a-z]/.test(joined) ? joined : `x${joined}`;
  return reserved.has(variable) ? `${variable}Handle` : variable;
}

/** Go types for a contract's JSON Schemas, as the Go SDK would describe them. */
export class GoTypes {
  readonly declarations: string[] = [];
  private readonly names = new Set<string>();
  private readonly structs = new Map<string, GoType>();

  /** The struct a call takes, filled with the contract's example arguments. */
  input(name: string, contract: ClientContract | null | undefined): GoInput {
    if (!contract) return { type: "lazycloud.Args", literal: "lazycloud.Args{}" };
    const parameters = namedParameters(contract);
    if (!parameters.length) return { type: "lazycloud.None", literal: "lazycloud.None{}" };
    const { text, fields } = this.struct(
      name,
      parameters.map((parameter) => ({
        name: parameter.name,
        schema: parameter.json_schema,
        required: parameter.required,
        root: parameter.json_schema,
      })),
    );
    const given = fields(exampleBody(contract));
    return {
      type: text,
      literal: given.length ? `${text}{\n${aligned(given)}\n}` : `${text}{}`,
    };
  }

  result(name: string, contract: ClientContract | null | undefined): string {
    if (!contract) return "any";
    const schema = contract.return_schema;
    return schema.type === "null" ? "lazycloud.None" : this.of(schema, schema, name).text;
  }

  private of(schema: JsonSchema, root: JsonSchema, name: string): GoType {
    const { $ref: reference, anyOf: choices } = schema;
    if (typeof reference === "string") {
      const title = reference.replace("#/$defs/", "");
      const target = (root.$defs as Record<string, JsonSchema> | undefined)?.[title];
      return target ? this.of(target, root, title) : ANY;
    }
    if (Array.isArray(choices)) {
      const [choice, ...others] = (choices as JsonSchema[]).filter(({ type }) => type !== "null");
      if (!choice || others.length) return ANY;
      const { text } = this.of(choice, root, name);
      return text === "any" ? ANY : { text: `*${text}`, literal: () => null };
    }
    switch (schema.type) {
      case "string":
        return {
          text: "string",
          // A program's own type for a formatted string, such as time.Time, takes no text.
          literal: (value) =>
            typeof value === "string" && !schema.format ? JSON.stringify(value) : null,
        };
      case "integer":
      case "number":
        return {
          text: schema.type === "integer" ? "int" : "float64",
          literal: (value) => (typeof value === "number" ? String(value) : null),
        };
      case "boolean":
        return {
          text: "bool",
          literal: (value) => (typeof value === "boolean" ? String(value) : null),
        };
      case "array":
        return this.list(schema, root, name);
      case "object":
        return this.object(schema, root, name);
      default:
        return ANY;
    }
  }

  private list(schema: JsonSchema, root: JsonSchema, name: string): GoType {
    const item = this.of((schema.items ?? {}) as JsonSchema, root, `${name}Item`);
    const size = schema.minItems === schema.maxItems ? (schema.minItems ?? "") : "";
    const text = `[${String(size)}]${item.text}`;
    return {
      text,
      literal: (value) => {
        if (!Array.isArray(value)) return null;
        const items = value.map((entry) => item.literal(entry));
        return items.includes(null) ? null : `${text}{${items.join(", ")}}`;
      },
    };
  }

  private object(schema: JsonSchema, root: JsonSchema, name: string): GoType {
    if (!schema.properties) {
      const values = schema.additionalProperties;
      const value =
        typeof values === "object" ? this.of(values as JsonSchema, root, `${name}Value`) : ANY;
      return this.map(value);
    }
    const known = JSON.stringify(schema);
    const struct = this.structs.get(known);
    if (struct) return struct;
    const required = (schema.required ?? []) as string[];
    return this.struct(
      typeof schema.title === "string" ? schema.title : name,
      Object.entries(schema.properties).map(([member, property]) => ({
        name: member,
        schema: property as JsonSchema,
        required: required.includes(member),
        root,
      })),
      known,
    );
  }

  private map(value: GoType): GoType {
    const text = `map[string]${value.text}`;
    return {
      text,
      literal: (given) => {
        if (given === null || typeof given !== "object" || Array.isArray(given)) return null;
        const entries = Object.entries(given).map(([key, item]) => [key, value.literal(item)]);
        if (entries.some(([, item]) => item === null)) return null;
        return `${text}{${entries.map(([key, item]) => `${JSON.stringify(key)}: ${item}`).join(", ")}}`;
      },
    };
  }

  private struct(name: string, members: Member[], known?: string) {
    const text = unused(exportedName(name), this.names);
    let typed: { name: string; member: Member; type: GoType }[] = [];
    const fields = (value: JsonValue): string[][] => {
      const given = value as Record<string, JsonValue>;
      return typed.flatMap(({ name: field, member, type }) => {
        const literal = member.name in given ? type.literal(given[member.name]) : null;
        return literal === null ? [] : [[`${field}:`, `${literal},`]];
      });
    };
    const struct = {
      text,
      fields,
      literal: (value: JsonValue) =>
        value === null || typeof value !== "object" || Array.isArray(value)
          ? null
          : `${text}{${fields(value)
              .map((field) => field.join(" "))
              .join(" ")
              .replace(/,$/, "")}}`,
    };
    // Registered before its members are read, since one of them may refer to it.
    if (known !== undefined) this.structs.set(known, struct);
    const declaration = this.declarations.push("") - 1;
    const names = new Set<string>();
    typed = members.map((member) => ({
      name: unused(exportedName(member.name), names),
      member,
      type: this.of(member.schema, member.root, text + exportedName(member.name)),
    }));
    this.declarations[declaration] = typed.length
      ? `type ${text} struct {\n${aligned(
          typed.map(({ name: field, member, type }) => [field, type.text, jsonTag(member)]),
        )}\n}`
      : `type ${text} struct{}`;
    return struct;
  }
}

const ANY: GoType = { text: "any", literal: () => null };

/** A field the call may leave out is `omitzero`, so the workload's own default applies. */
function jsonTag({ name, required }: Member): string {
  return `\`json:${JSON.stringify(required ? name : `${name},omitzero`)}\``;
}

function unused(name: string, taken: Set<string>): string {
  let free = name;
  for (let n = 2; taken.has(free); n++) free = `${name}${n}`;
  taken.add(free);
  return free;
}
