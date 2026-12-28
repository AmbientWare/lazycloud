import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { renderInWorkspace } from "@/test/workspace-routes";

import { SpendGuard } from "./SpendGuard";

it("saves the amount and the browser's local times as UTC", async () => {
  const newYorkInWinter = 5 * 60;
  vi.spyOn(Date.prototype, "getTimezoneOffset").mockReturnValue(newYorkInWinter);
  const saved: unknown[] = [];
  let settings: object = { enabled: false, start_minute_utc: 0, end_minute_utc: 480 };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const request = input as Request;
    if (request.method === "PUT") {
      settings = (await request.json()) as object;
      saved.push(settings);
    }
    return Response.json({ settings });
  });

  renderInWorkspace(<SpendGuard alertEmail="ops@example.com" />);
  fireEvent.click(await screen.findByRole("switch", { name: /Stop LazyCloud/ }));
  expect(screen.getByRole("button", { name: "Save limit" })).toBeDisabled();
  fireEvent.change(screen.getByLabelText("From"), { target: { value: "22:30" } });
  fireEvent.change(screen.getByLabelText("Limit $"), { target: { value: "75.50" } });
  fireEvent.click(screen.getByRole("button", { name: "Save limit" }));

  await waitFor(() =>
    expect(saved).toEqual([
      {
        enabled: true,
        limit_micros: 75_500_000,
        start_minute_utc: 3 * 60 + 30,
        end_minute_utc: 13 * 60,
      },
    ]),
  );
  expect(await screen.findByText("Saved")).toBeVisible();
  expect(screen.getByLabelText("From")).toHaveValue("22:30");
});
