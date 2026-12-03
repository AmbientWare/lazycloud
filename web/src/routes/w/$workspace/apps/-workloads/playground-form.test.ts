import { expect, it } from "vitest";

import { buildBody, clientContract, curlSnippet, playgroundFields } from "./playground-form";

it("sends the typed values the playground form shows and refuses one it cannot read", () => {
  const fields = playgroundFields(
    clientContract({
      operation: {
        name: "remote",
        return_schema: {},
        parameters: [
          { name: "value", json_schema: { type: "integer" } },
          { name: "ratio", json_schema: { type: "number" }, required: false },
          { name: "label", json_schema: { type: "string" }, required: false },
          { name: "flag", json_schema: { type: "boolean" }, required: false },
        ],
      },
    }),
  )!;
  expect(fields.map((field) => [field.name, field.required])).toEqual([
    ["value", true],
    ["ratio", false],
    ["label", false],
    ["flag", false],
  ]);

  expect(buildBody(fields, { value: "4", ratio: "1.5", label: "", flag: "true" }).body).toEqual({
    value: 4,
    ratio: 1.5,
    flag: true,
  });
  const unreadable: Record<string, string>[] = [
    { value: "" },
    { value: "4.5" },
    { value: "4", ratio: "abc" },
    { value: "4", flag: "yes" },
  ];
  for (const values of unreadable) {
    expect(buildBody(fields, values).error).toBeTruthy();
  }

  const { body } = buildBody(fields, { value: "4", label: "it's" });
  expect(curlSnippet("http://127.0.0.1:9000/invoke", body)).toContain(
    `-d '{"value":4,"label":"it'\\''s"}'`,
  );
});
