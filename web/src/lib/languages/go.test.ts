import { expect, it } from "vitest";

import goNames from "../../../../contracts/go-names.json";
import { golang } from "./go";
import { exportedName } from "./go-types";

it("declares and fills the input a contract asks for, leaving out what defaults to null", () => {
  const code = golang.sdkCall({
    workspace: "acme",
    app: "thumbs",
    name: "resize_image",
    kind: "function",
    handler: "thumbs.function.resize_image",
    methods: [],
    contract: {
      parameters: [
        { name: "image_url", json_schema: { type: "string" }, required: true, kind: "either" },
        {
          name: "size",
          json_schema: {
            type: "object",
            title: "Size",
            properties: { width: { type: "integer" } },
            required: ["width"],
          },
          required: false,
          default: { width: 1024 },
          kind: "either",
        },
        {
          name: "caption",
          json_schema: { anyOf: [{ type: "string" }, { type: "null" }] },
          required: false,
          default: null,
          kind: "either",
        },
      ],
      return_schema: { type: "array", items: { type: "string" } },
    },
  });

  expect(code).toContain(`type ResizeImageInput struct {
	ImageURL string  \`json:"image_url"\`
	Size     Size    \`json:"size,omitzero"\`
	Caption  *string \`json:"caption,omitzero"\`
}

type Size struct {
	Width int \`json:"width"\`
}

var resizeImage = lazycloud.Lookup[ResizeImageInput, []string]("thumbs", "resize_image")`);
  expect(code).toContain(`		input := ResizeImageInput{
			ImageURL: "",
			Size:     Size{Width: 1024},
		}
		result, err := resizeImage.Remote(ctx, input)`);
});

it("names every declaration as an exported package does", () => {
  const names = Object.keys(goNames);
  expect(Object.fromEntries(names.map((name) => [name, exportedName(name)]))).toEqual(goNames);
});
