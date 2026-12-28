import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { apiError, stubFetch } from "@/test/fetch";
import { queryClientWrapper } from "@/test/query-client";

import { ImagesTab } from "./ImagesTab";

const fetchMock = stubFetch();

const built = "img_0123456789abcdef01234567";
const saved = "img_fe826edf38b4164f71cda3bb";

function image(id: string, kind: Schemas["Image"]["kind"], ready = true): Schemas["Image"] {
  return {
    id,
    kind,
    python_version: "3.12",
    architecture: "amd64",
    ready,
    created_at: "2026-12-10T08:00:00Z",
  };
}

function serve(refusal?: string) {
  let images = [image(built, "built", false), image(saved, "filesystem")];
  const deletes: string[] = [];
  fetchMock.mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (request.method !== "DELETE") return Response.json({ images });
    deletes.push(path);
    if (refusal) return apiError(409, "conflict", refusal);
    images = images.filter((listed) => !path.endsWith(listed.id));
    return new Response(null, { status: 204 });
  });
  return deletes;
}

it("deletes an image once the dialog that names it is confirmed", async () => {
  const deletes = serve();
  render(<ImagesTab workspace="dev" />, { wrapper: queryClientWrapper() });

  fireEvent.click(await screen.findByRole("button", { name: `Delete ${saved}` }));
  expect(screen.getByRole("dialog", { name: `Delete ${saved}?` })).toBeVisible();
  expect(deletes).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: "Delete image" }));

  await waitFor(() => expect(deletes).toEqual([`/v1/workspaces/dev/images/${saved}`]));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(screen.queryByText(saved)).toBeNull());
  expect(screen.getByText(built)).toBeVisible();
});

it("keeps the dialog open with what still uses an image it could not delete", async () => {
  const inUse = `image ${built} is used by function resize in app thumbs`;
  serve(inUse);
  render(<ImagesTab workspace="dev" />, { wrapper: queryClientWrapper() });

  fireEvent.click(await screen.findByRole("button", { name: `Delete ${built}` }));
  fireEvent.click(screen.getByRole("button", { name: "Delete image" }));

  expect(await within(screen.getByRole("dialog")).findByText(inUse)).toBeVisible();
  expect(screen.getByText(built)).toBeVisible();
});
