import type { Schemas } from "@/lib/api/client";

import { exampleBody, pythonLiteral, type ClientContract } from "./playground-form";

type SourceImport = { importLine: string; reference: string };

export function sourceImport(handler: string): SourceImport | null {
  const [module, reference] = handler.split(":");
  if (!module || !reference) return null;
  return { importLine: `from ${module} import ${reference.split(".")[0]}`, reference };
}

export function pythonCall(
  result: string,
  method: string,
  contract: ClientContract | null | undefined,
): string {
  const body = exampleBody(contract);
  const parameters = contract?.parameters;
  const args = parameters
    ? parameters
        .filter((parameter) => !["rest_positional", "rest_keyword"].includes(parameter.kind))
        .filter((parameter) => parameter.required || parameter.kind !== "positional")
        .map(
          (parameter) =>
            `${parameter.kind === "positional" ? "" : `${parameter.name}=`}${pythonLiteral(body[parameter.name], 4)}`,
        )
    : Object.keys(body).length
      ? [`**${pythonLiteral(body, 4)}`]
      : [];
  if (!args.length) return `${result} = ${method}()`;
  return `${result} = ${method}(\n${args.map((arg) => `    ${arg},`).join("\n")}\n)`;
}

export function sourceSnippet(
  kind: Schemas["WorkloadKind"],
  contract: ClientContract | null | undefined,
  source: SourceImport,
): string {
  const { importLine, reference } = source;
  if (kind === "web")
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
      pythonCall("response", `${reference}.target("deployed").request`, contract),
      "print(response.status_code, response.json())",
    ].join("\n");
  return [
    importLine,
    "",
    pythonCall("result", `${reference}.remote`, contract),
    "print(result)",
    "",
    "async def call_async():",
    ...pythonCall("result", `await ${reference}.async_remote`, contract)
      .split("\n")
      .map((line) => `    ${line}`),
    "    return result",
    "",
    pythonCall("call", `${reference}.spawn`, contract),
    "print(call.get())",
  ].join("\n");
}
