import { createFileRoute } from "@tanstack/react-router";
import { fireEvent, screen } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { stubFetch } from "@/test/fetch";
import { stubResizeObserver } from "@/test/resize-observer";
import { renderWorkspaceRoutes } from "@/test/workspace-routes";

import { Artifacts } from "./index";

const fetchMock = stubFetch();
beforeEach(stubResizeObserver);

const mib = 1024 * 1024;

function artifact(n: number, filename: string): Schemas["Artifact"] {
  return {
    id: `00000000-0000-4000-8000-00000000000${n}`,
    filename,
    content_type: "text/plain",
    size_bytes: mib,
    state: "stored",
    created_at: "2026-12-11T06:20:00Z",
  };
}

it("the footer says how many files a search leaves out of the workspace's total", async () => {
  const files = ["a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "audit-k.txt"].map((name, n) =>
    artifact(n, name),
  );
  fetchMock.mockImplementation(async (input) => {
    const url = new URL((input as Request).url);
    if (url.pathname.endsWith("/artifacts/summary")) {
      return Response.json({
        count: 6,
        size_bytes: 11 * mib,
        estimated_monthly_nanos: 0,
        accrued_nanos: 0,
        accrued_since: "2026-12-01T00:00:00Z",
        retention_seconds: 86_400,
      } satisfies Schemas["ArtifactSummary"]);
    }
    if (url.pathname.endsWith("/artifacts")) {
      const search = url.searchParams.get("search") ?? "";
      return Response.json({ artifacts: files.filter((file) => file.filename.includes(search)) });
    }
    return Response.json({ apps: [] });
  });
  await renderWorkspaceRoutes("/w/dev/storage", {
    "/storage/": createFileRoute("/w/$workspace/storage/")({ component: () => <Artifacts /> }),
  });

  expect(await screen.findByText("6 files")).toBeVisible();
  fireEvent.change(screen.getByLabelText("Search artifact filenames"), {
    target: { value: "audit-k" },
  });

  const footer = (await screen.findByText(/1 of 6 files match/)).parentElement!;
  expect(footer).toHaveTextContent("11 MiB in the workspace");
});
