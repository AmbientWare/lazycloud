import { File as NodeFile } from "node:buffer";

import { testQueryClient } from "@/test/query-client";
import { renderInWorkspace } from "@/test/workspace-routes";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { ContainerFileBrowser } from ".";

it("draws an SVG only through an image element, so its script never joins the page", async () => {
  const svg = '<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>';
  vi.stubGlobal("fetch", () => Promise.resolve(new Response(svg)));
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:preview");
  vi.spyOn(URL, "revokeObjectURL").mockReturnValue(undefined);
  // jsdom decodes no images; a real browser would decode this one.
  Object.defineProperty(HTMLImageElement.prototype, "decode", {
    configurable: true,
    value: () => Promise.resolve(),
  });
  renderBrowser();
  fireEvent.click(screen.getByRole("button", { name: /^logo\.svg/ }));

  expect(await screen.findByRole("img", { name: "logo.svg" })).toHaveAttribute(
    "src",
    "blob:preview",
  );
  expect(document.querySelector("script, svg:not([aria-hidden])")).toBeNull();
  expect(screen.queryByText(/alert\(1\)/)).not.toBeInTheDocument();
  Reflect.deleteProperty(HTMLImageElement.prototype, "decode");
});

it("uploads a file's bytes unchanged to its path in the open directory", async () => {
  const requests: Request[] = [];
  vi.stubGlobal("fetch", (request: Request) => {
    requests.push(request);
    return Promise.resolve(new Response(null, { status: 204 }));
  });
  const { container } = renderBrowser();
  const bytes = new Uint8Array([0, 1, 2, 255]);
  const input = container.querySelector<HTMLInputElement>('input[type="file"]')!;
  // jsdom's File has no stream(), so Node's fetch would send it as text; a browser sends its bytes.
  const file = new NodeFile([bytes], "data.bin");
  fireEvent.change(input, { target: { files: [file] } });

  const upload = await waitFor(() => {
    const sent = requests.find((request) => request.method === "PUT");
    expect(sent).toBeDefined();
    return sent!;
  });
  const url = new URL(upload.url);
  expect(url.pathname).toBe("/v1/workspaces/dev/containers/container-1/files/content");
  expect(url.searchParams.get("path")).toBe("/workspace/data.bin");
  expect(upload.headers.get("Content-Type")).toBe("application/octet-stream");
  expect(new Uint8Array(await upload.arrayBuffer())).toEqual(bytes);
});

const file = { mode: 0o100644, permissions: 0o644, owner: "0", group: "0", is_dir: false };

function renderBrowser() {
  const client = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  const queryKey = workspaceQueryKeys.containers.files("dev", "container-1", "/workspace");
  const listing: Schemas["ContainerFileList"] = {
    files: [
      { ...file, name: "old.txt", size_bytes: 4 },
      { ...file, name: "logo.svg", size_bytes: 90 },
    ],
    truncated: false,
  };
  client.setQueryData(queryKey, listing);
  return renderInWorkspace(
    <ContainerFileBrowser containerId="container-1" rootPath="/workspace" writable />,
    client,
  );
}
