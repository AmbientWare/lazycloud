import { File as NodeFile } from "node:buffer";

import { workspace } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient } from "@tanstack/react-query";
import { beforeEach, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { WorkspaceContext } from "@/lib/workspace-context";

import { ContainerFileBrowser } from ".";

const workspaceValue = workspace("workspace-1", "workspace");
let client: QueryClient;

beforeEach(() => {
  client = testQueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
});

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
  await act(async () => fireEvent.click(screen.getByRole("button", { name: /^logo\.svg/ })));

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
  await act(async () => fireEvent.change(input, { target: { files: [file] } }));

  const upload = requests.find((request) => request.method === "PUT")!;
  const url = new URL(upload.url);
  expect(url.pathname).toBe("/v1/workspaces/workspace/containers/container-1/files/content");
  expect(url.searchParams.get("path")).toBe("/workspace/data.bin");
  expect(upload.headers.get("Content-Type")).toBe("application/octet-stream");
  expect(new Uint8Array(await upload.arrayBuffer())).toEqual(bytes);
});

it("shows no time for an entry with none recorded, and just now for one stamped ahead of this clock", async () => {
  const listing: Schemas["ContainerFileList"] = {
    files: [
      { ...file, name: "proc", is_dir: true, size: 0, mod_time: "1970-01-01T00:00:00Z" },
      {
        ...file,
        name: "fresh.txt",
        size: 4,
        mod_time: new Date(Date.now() + 60_000).toISOString(),
      },
    ],
    truncated: false,
  };
  vi.stubGlobal("fetch", () => Promise.resolve(Response.json(listing)));
  renderBrowser(false);

  expect(await screen.findByText("just now")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: /^proc/ })).toBeVisible();
  expect(screen.queryByText(/ago$/)).not.toBeInTheDocument();
});

const file = { mode: 0o100644, permissions: 0o644, owner: "0", group: "0", is_dir: false };

function renderBrowser(listed = true) {
  const queryKey = workspaceQueryKeys.containers.files(
    workspaceValue.name,
    "container-1",
    "/workspace",
  );
  const listing: Schemas["ContainerFileList"] = {
    files: [
      { ...file, name: "old.txt", size: 4 },
      { ...file, name: "logo.svg", size: 90 },
    ],
    truncated: false,
  };
  if (listed) client.setQueryData(queryKey, listing);
  return render(
    <WorkspaceContext.Provider value={{ workspace: workspaceValue, workspaces: [workspaceValue] }}>
      <ContainerFileBrowser containerId="container-1" rootPath="/workspace" writable />
    </WorkspaceContext.Provider>,
    { wrapper: queryClientWrapper(client) },
  );
}
