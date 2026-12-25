import type { Syntax } from "@/components/ui/code-syntax";

import { exportedName, GoTypes, variableName } from "./go-types";
import type { Callee, DatabaseClient, HttpRequest, Language } from "./language";

const KEYWORDS = new Set([
  "break",
  "case",
  "chan",
  "const",
  "continue",
  "default",
  "defer",
  "else",
  "fallthrough",
  "for",
  "func",
  "go",
  "goto",
  "if",
  "import",
  "interface",
  "map",
  "package",
  "range",
  "return",
  "select",
  "struct",
  "switch",
  "type",
  "var",
]);

const CONSTANTS = new Set(["false", "iota", "nil", "true"]);

const BUILTINS = new Set([
  "any",
  "append",
  "bool",
  "byte",
  "cap",
  "clear",
  "close",
  "copy",
  "delete",
  "error",
  "float64",
  "int",
  "int64",
  "len",
  "make",
  "max",
  "min",
  "new",
  "panic",
  "string",
]);

const syntax: Syntax = {
  token:
    /(\/\/[^\n]*|\/\*[\s\S]*?\*\/)|("(?:[^"\\\n]|\\.)*"|`[^`]*`|'(?:[^'\\\n]|\\.)*')|(\b\d+(?:\.\d+)?\b)|([A-Za-z_]\w*)/g,
  classes: ["tok-comment", "tok-string", "tok-number"],
  wordClass(word, after) {
    if (KEYWORDS.has(word)) return "tok-keyword";
    if (CONSTANTS.has(word)) return "tok-constant";
    if (/^:(?!=)/.test(after)) return "tok-param";
    if (BUILTINS.has(word)) return "tok-builtin";
    if (after.startsWith("(")) return "tok-call";
    if (/^[A-Z]/.test(word)) return "tok-type";
    return null;
  },
};

const RESERVED = new Set([
  ...KEYWORDS,
  ...CONSTANTS,
  ...BUILTINS,
  ...["call", "context", "ctx", "err", "fmt", "init", "input", "lazycloud", "main"],
  ...["request", "response", "result"],
]);

const SDK = `lazycloud "github.com/AmbientWare/lazycloud-go"`;

function program(imports: string[][], ...body: string[]): string {
  const groups = imports.map((group) => group.map((path) => `\t${path}`).join("\n"));
  return ["package main", `import (\n${groups.join("\n\n")}\n)`, ...body].join("\n\n");
}

function indented(code: string, tabs: number): string {
  return code.replace(/^(?=.)/gm, "\t".repeat(tabs));
}

const RETURN_ERROR = `if err != nil {
	return err
}`;

/** Finds the function by its app and name, so the program runs as it is. */
function functionCall({ app, name, contract }: Callee): string {
  const types = new GoTypes();
  const input = types.input(`${exportedName(name)}Input`, contract);
  const result = types.result(`${exportedName(name)}Result`, contract);
  const variable = variableName(name, RESERVED);
  const run = `input := ${input.literal}
result, err := ${variable}.Remote(ctx, input)
${RETURN_ERROR}
fmt.Println(result)

call, err := ${variable}.Spawn(ctx, input)
${RETURN_ERROR}
result, err = call.Get(ctx)
${RETURN_ERROR}
fmt.Println(result)
return nil`;
  return program(
    [['"context"', '"fmt"'], [SDK]],
    ...types.declarations,
    `var ${variable} = lazycloud.Lookup[${input.type}, ${result}](${JSON.stringify(app)}, ${JSON.stringify(name)})`,
    `func main() {
	lazycloud.Main(func(ctx context.Context) error {
${indented(run, 2)}
	})
}`,
  );
}

/**
 * Lines for the function `lazycloud.Main` runs. The release does not say what
 * its program calls the handle and the input type, so a comment does.
 */
function handleCall(
  { kind, name, contract }: Callee,
  answer: string,
  method: string,
  print: string,
  target = "",
): string {
  const variable = variableName(name, RESERVED);
  const input = new GoTypes().input(`${exportedName(name)}Input`, contract);
  const type = input.type.startsWith("lazycloud.") ? "" : `\n// and ${input.type} its input type`;
  return `// In your program, ${variable} is the ${kind}${type}.
input := ${input.literal}
${answer}, err := ${variable}.${method}(ctx, input${target})
${RETURN_ERROR}
fmt.Println(${print})`;
}

const DEPLOYED = "lazycloud.Target{Via: lazycloud.ViaDeployed}";
const PRINT_RESPONSE = "response.StatusCode, string(response.Body)";

function sdkCall(callee: Callee): string | null {
  switch (callee.kind) {
    case "function":
      return functionCall(callee);
    case "endpoint":
      return handleCall(callee, "response", "Request", PRINT_RESPONSE, `, ${DEPLOYED}`);
    case "web":
      return webCall(callee);
    case "realtime":
      return null;
  }
}

function webCall({ name }: Callee): string {
  const variable = variableName(name, RESERVED);
  return `// In your program, ${variable} is the web app.
request := lazycloud.WebRequest{Method: "GET", Path: "/"}
response, err := ${variable}.Request(ctx, request, ${DEPLOYED})
${RETURN_ERROR}
fmt.Println(${PRINT_RESPONSE})`;
}

function localCall(callee: Callee): string | null {
  const callable = callee.kind === "function" || callee.kind === "endpoint";
  return callable ? handleCall(callee, "result", "Local", "result") : null;
}

function quoted(text: string): string {
  return text.includes("`") ? JSON.stringify(text) : `\`${text}\``;
}

function httpRequest({ url, method, body }: HttpRequest): string {
  const text = body === undefined ? undefined : JSON.stringify(body);
  const reader = text === undefined ? "nil" : `strings.NewReader(${quoted(text)})`;
  return program(
    [
      [
        '"fmt"',
        '"io"',
        '"log"',
        '"net/http"',
        '"os"',
        ...(text === undefined ? [] : ['"strings"']),
      ],
    ],
    `func main() {
	request, err := http.NewRequest(${JSON.stringify(method)}, ${JSON.stringify(url)}, ${reader})
	if err != nil {
		log.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+os.Getenv("LAZYCLOUD_TOKEN"))
${text === undefined ? "" : '\trequest.Header.Set("Content-Type", "application/json")\n'}	response, err := http.DefaultClient.Do(request)
	if err != nil {
		log.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		log.Fatal(err)
	}
	if response.StatusCode >= 400 {
		log.Fatalf("%s: %s", response.Status, answer)
	}
	fmt.Println(string(answer))
}`,
  );
}

function databaseClient(
  database: "Postgres" | "Valkey",
  library: string,
  imports: { standard?: string[]; library: string },
  query: string,
): DatabaseClient {
  return {
    library,
    code: (names) =>
      program(
        [['"context"', ...(imports.standard ?? [])], [imports.library], [SDK]],
        `var (
	app = lazycloud.NewApp("${names.app}")
	db  = lazycloud.${database}{Name: "${names.database}"}
)`,
        `var query = app.Function("query", func(ctx context.Context, _ lazycloud.None) (string, error) {
	url, err := db.URL()
	if err != nil {
		return "", err
	}
${indented(query, 1)}
}, lazycloud.FunctionOptions{Databases: []lazycloud.DatabaseUse{db}})`,
        "func main() { lazycloud.Main(nil, app) }",
      ),
  };
}

export const golang: Language = {
  name: "Go",
  syntax,
  exportOptions: ["--language go"],
  http: { library: "net/http", code: httpRequest },
  sdkCall,
  localCall,
  databaseClients: {
    postgres: [
      databaseClient(
        "Postgres",
        "pgx",
        { library: '"github.com/jackc/pgx/v5"' },
        `connection, err := pgx.Connect(ctx, url)
if err != nil {
	return "", err
}
defer connection.Close(ctx)
var now string
err = connection.QueryRow(ctx, "select now()::text").Scan(&now)
return now, err`,
      ),
      databaseClient(
        "Postgres",
        "database/sql",
        { standard: ['"database/sql"'], library: '_ "github.com/jackc/pgx/v5/stdlib"' },
        `connection, err := sql.Open("pgx", url)
if err != nil {
	return "", err
}
defer connection.Close()
var now string
err = connection.QueryRowContext(ctx, "select now()::text").Scan(&now)
return now, err`,
      ),
    ],
    valkey: [
      databaseClient(
        "Valkey",
        "valkey-go",
        { library: '"github.com/valkey-io/valkey-go"' },
        `options, err := valkey.ParseURL(url)
if err != nil {
	return "", err
}
client, err := valkey.NewClient(options)
if err != nil {
	return "", err
}
defer client.Close()
return client.Do(ctx, client.B().Ping().Build()).ToString()`,
      ),
      databaseClient(
        "Valkey",
        "go-redis",
        { library: '"github.com/redis/go-redis/v9"' },
        `options, err := redis.ParseURL(url)
if err != nil {
	return "", err
}
client := redis.NewClient(options)
defer client.Close()
return client.Ping(ctx).Result()`,
      ),
    ],
  },
  databaseCredential: 'db.Credential("name", lazycloud.ReadWrite)',
  quickstart: {
    project: [
      "lazycloud example download quickstart --language go",
      "cd quickstart",
      "go mod tidy",
    ],
    run: ["lazycloud run .:hello 'LazyCloud'"],
  },
};
