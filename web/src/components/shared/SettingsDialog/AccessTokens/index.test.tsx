import { queryClientWrapper } from "@/test/query-client";
import { render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";

import { AccessTokens } from ".";

describe("access tokens", () => {
  it("shows how long an unexpired token has left", async () => {
    const day = 24 * 60 * 60 * 1000;
    const token: Schemas["Token"] = {
      id: "token-1",
      name: "ci-deploy",
      device: false,
      prefix: "lc_tok1",
      status: "active",
      created_at: new Date(Date.now() - day).toISOString(),
      expires_at: new Date(Date.now() + 30 * day).toISOString(),
    };
    vi.spyOn(globalThis, "fetch").mockImplementation(async () =>
      Response.json({ tokens: [token] }),
    );
    render(<AccessTokens />, { wrapper: queryClientWrapper() });

    const list = await screen.findByRole("list", { name: "Access tokens" });
    expect(within(list).getByText("in 30 days")).toBeTruthy();
  });
});
