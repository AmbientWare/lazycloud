import { deferred } from "@/test/deferred";
import { billingAccount, pricingCatalog } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";

import { BillingPreferences } from "./BillingPreferences";
import { PrepaidCredit } from "./PrepaidCredit";

type Preferences = Schemas["BillingPreferences"];

const LIMIT = "Monthly usage limit, USD";

async function renderForm(
  initial: Partial<Preferences>,
  { cardOnFile = true, saving = Promise.resolve() } = {},
) {
  let stored: Preferences = {
    reload_enabled: false,
    reload_threshold_cents: 500,
    reload_amount_cents: 500,
    ...initial,
  };
  vi.stubGlobal("fetch", async (request: Request) => {
    if (new URL(request.url).pathname === "/v1/pricing") {
      return Response.json(
        pricingCatalog({ credit_purchase: { minimum_cents: 500, maximum_cents: 100_000 } }),
      );
    }
    if (request.method === "PUT") {
      stored = (await request.json()) as Preferences;
      await saving;
    }
    return Response.json(
      billingAccount({ payment_method_on_file: cardOnFile, preferences: stored }),
    );
  });
  render(
    <>
      <PrepaidCredit paymentMethodOnFile={cardOnFile} />
      <BillingPreferences paymentMethodOnFile={cardOnFile} />
    </>,
    { wrapper: queryClientWrapper() },
  );
  await screen.findByLabelText(LIMIT);
  return () => stored;
}

async function choose(label: string, option: string) {
  fireEvent.keyDown(screen.getByLabelText(label), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

async function save() {
  const button = screen.getByRole("button", { name: "Save changes" });
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
}

it("saves preset and custom amounts, keeps untouched ones and takes no edit while saving", async () => {
  const saving = deferred<void>();
  const stored = await renderForm({}, { saving: saving.promise });

  await choose(LIMIT, "$50.00");
  fireEvent.click(screen.getByLabelText("Automatic reload"));
  await choose("Add, USD", "Custom amount");
  fireEvent.change(screen.getByLabelText("Add, USD, custom amount"), {
    target: { value: "32.75" },
  });
  await save();
  await waitFor(() => expect(screen.getByLabelText(LIMIT)).toBeDisabled());
  saving.resolve();

  await waitFor(() => expect(screen.getByLabelText(LIMIT)).toBeEnabled());
  expect(stored()).toEqual({
    reload_enabled: true,
    reload_threshold_cents: 500,
    reload_amount_cents: 3275,
    monthly_usage_limit_nanos: 50_000_000_000,
  });
});

it.each([
  { option: "$0.00", limit: 0 },
  { option: "No limit", limit: undefined },
])("saves a usage limit of $option as $limit", async ({ option, limit }) => {
  const stored = await renderForm({ monthly_usage_limit_nanos: 50_000_000_000 });

  await choose(LIMIT, option);
  await save();

  await waitFor(() => expect(stored().monthly_usage_limit_nanos).toBe(limit));
});

it("without a card on file, buys no credit and only turns automatic reload off", async () => {
  const stored = await renderForm({ reload_enabled: true }, { cardOnFile: false });

  expect(screen.getByRole("button", { name: "Add credits" })).toBeDisabled();
  expect(screen.getByLabelText("Add, USD")).toBeDisabled();
  fireEvent.click(screen.getByLabelText("Automatic reload"));
  expect(screen.getByLabelText("Automatic reload")).toBeDisabled();
  await save();

  await waitFor(() => expect(stored().reload_enabled).toBe(false));
});
