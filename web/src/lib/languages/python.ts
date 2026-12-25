import type { Syntax } from "@/components/ui/code-syntax";
import { exampleBody, namedParameters, type ClientContract } from "@/lib/client-contract";
import type { JsonValue } from "@/lib/json";

import type { Callee, DatabaseClient, HttpRequest, Language } from "./language";

const KEYWORDS = new Set([
  "and",
  "as",
  "assert",
  "async",
  "await",
  "break",
  "class",
  "continue",
  "def",
  "del",
  "elif",
  "else",
  "except",
  "finally",
  "for",
  "from",
  "global",
  "if",
  "import",
  "in",
  "is",
  "lambda",
  "nonlocal",
  "not",
  "or",
  "pass",
  "raise",
  "return",
  "try",
  "while",
  "with",
  "yield",
]);

const CONSTANTS = new Set(["False", "None", "True", "self", "cls"]);

const BUILTINS = new Set([
  "bool",
  "bytes",
  "dict",
  "float",
  "int",
  "len",
  "list",
  "print",
  "range",
  "set",
  "str",
  "sum",
  "tuple",
]);

const syntax: Syntax = {
  token:
    /(#[^\n]*)|("""[\s\S]*?"""|'''[\s\S]*?'''|[a-zA-Z]?"(?:[^"\\\n]|\\.)*"|[a-zA-Z]?'(?:[^'\\\n]|\\.)*')|(@[A-Za-z_][\w.]*)|(\b\d+(?:\.\d+)?\b)|([A-Za-z_]\w*)/g,
  classes: ["tok-comment", "tok-string", "tok-decorator", "tok-number"],
  wordClass(word, after) {
    if (KEYWORDS.has(word)) return "tok-keyword";
    if (CONSTANTS.has(word)) return "tok-constant";
    if (after.startsWith("=") && !after.startsWith("==")) return "tok-param";
    if (after.startsWith("(")) return BUILTINS.has(word) ? "tok-builtin" : "tok-call";
    if (BUILTINS.has(word)) return "tok-builtin";
    if (/^[A-Z]/.test(word)) return "tok-type";
    return null;
  },
};

function sourceImport(handler: string): { importLine: string; reference: string } | null {
  const [module, reference] = handler.split(":");
  if (!module || !reference) return null;
  return { importLine: `from ${module} import ${reference.split(".")[0]}`, reference };
}

function call(result: string, method: string, contract: ClientContract | null | undefined): string {
  const body = exampleBody(contract);
  const args = contract
    ? namedParameters(contract)
        .filter((parameter) => parameter.required || parameter.kind !== "positional")
        .map(
          (parameter) =>
            `${parameter.kind === "positional" ? "" : `${parameter.name}=`}${literal(body[parameter.name], 4)}`,
        )
    : [];
  if (!args.length) return `${result} = ${method}()`;
  return `${result} = ${method}(\n${args.map((arg) => `    ${arg},`).join("\n")}\n)`;
}

function sdkCall({ kind, handler, contract }: Callee): string | null {
  const source = sourceImport(handler);
  if (!source) return null;
  const { importLine, reference } = source;
  if (kind === "web" || kind === "realtime")
    return [
      importLine,
      "",
      `response = ${reference}.request(`,
      '    method="GET",',
      '    path="/",',
      '    target="deployed",',
      ")",
      "print(response.status_code, response.text)",
    ].join("\n");
  if (kind === "endpoint")
    return [
      importLine,
      "",
      call("response", `${reference}.target("deployed").request`, contract),
      "print(response.status_code, response.json())",
    ].join("\n");
  return [
    importLine,
    "",
    call("result", `${reference}.remote`, contract),
    "print(result)",
    "",
    "async def call_async():",
    ...call("result", `await ${reference}.async_remote`, contract)
      .split("\n")
      .map((line) => `    ${line}`),
    "    return result",
    "",
    call("call", `${reference}.spawn`, contract),
    "print(call.get())",
  ].join("\n");
}

function localCall({ kind, handler, contract }: Callee): string | null {
  const source = sourceImport(handler);
  if (!source || kind === "web" || kind === "realtime") return null;
  return `${source.importLine}\n\n${call("result", `${source.reference}.local`, contract)}\nprint(result)`;
}

function httpRequest({ url, method, body }: HttpRequest): string {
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
    ...(body === undefined ? [] : [`    json=${literal(body, 4)},`]),
    ")",
    "response.raise_for_status()",
    body === undefined ? "print(response.text)" : "print(response.json())",
  ].join("\n");
}

const LITERAL_WIDTH = 58;

function literal(value: JsonValue, indent: number): string {
  const flat = flatLiteral(value);
  if (value === null || typeof value !== "object") return flat;
  if (indent + flat.length <= LITERAL_WIDTH) return flat;

  const entries = Array.isArray(value)
    ? value.map((item) => literal(item, indent + 4))
    : Object.entries(value).map(
        ([key, item]) => `${JSON.stringify(key)}: ${literal(item, indent + 4)}`,
      );
  const [open, close] = Array.isArray(value) ? ["[", "]"] : ["{", "}"];
  const inner = entries.map((entry) => `${" ".repeat(indent + 4)}${entry},`).join("\n");
  return `${open}\n${inner}\n${" ".repeat(indent)}${close}`;
}

function flatLiteral(value: JsonValue): string {
  if (value === null) return "None";
  if (typeof value === "boolean") return value ? "True" : "False";
  if (typeof value !== "object") return JSON.stringify(value);
  if (Array.isArray(value)) return `[${value.map(flatLiteral).join(", ")}]`;
  const entries = Object.entries(value);
  return `{${entries.map(([key, item]) => `${JSON.stringify(key)}: ${flatLiteral(item)}`).join(", ")}}`;
}

function databaseClient(
  database: "Postgres" | "Valkey",
  library: string,
  packages: string,
  query: string,
): DatabaseClient {
  return {
    library,
    code: (names) => `from lazycloud import App, Image, ${database}

app = App("${names.app}")
db = ${database}("${names.database}")

@app.function(
    image=Image().add_python_packages([${packages}]),
    databases=[db],
)
${query}`,
  };
}

export const python: Language = {
  name: "Python",
  syntax,
  exportOptions: [],
  http: { library: "requests", code: httpRequest },
  sdkCall,
  localCall,
  databaseClients: {
    postgres: [
      databaseClient(
        "Postgres",
        "psycopg",
        '"psycopg[binary]"',
        `def query():
    import psycopg

    with psycopg.connect(db.url) as connection:
        return connection.execute("select now()").fetchone()`,
      ),
      databaseClient(
        "Postgres",
        "SQLAlchemy",
        '"sqlalchemy", "psycopg2-binary"',
        `def query():
    from sqlalchemy import create_engine, text

    with create_engine(db.url).connect() as connection:
        return connection.execute(text("select now()")).scalar()`,
      ),
      databaseClient(
        "Postgres",
        "asyncpg",
        '"asyncpg"',
        `async def query():
    import asyncpg

    connection = await asyncpg.connect(db.url)
    try:
        return await connection.fetchval("select now()")
    finally:
        await connection.close()`,
      ),
    ],
    valkey: [
      databaseClient(
        "Valkey",
        "valkey",
        '"valkey"',
        `def query():
    import valkey

    return valkey.Valkey.from_url(db.url).ping()`,
      ),
      databaseClient(
        "Valkey",
        "redis",
        '"redis"',
        `def query():
    import redis

    return redis.Redis.from_url(db.url).ping()`,
      ),
    ],
  },
  databaseCredential: 'db.credential("name")',
  quickstart: {
    project: ["lazycloud example download quickstart", "cd quickstart", "uv sync"],
    run: ["uv run lazycloud run quickstart:hello 'LazyCloud'"],
  },
};
