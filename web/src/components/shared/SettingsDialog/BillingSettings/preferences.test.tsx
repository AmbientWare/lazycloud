import { deferred } from "@/test/deferred";
import { billingAccount, pricingCatalog } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, onTestFinished, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { billingAccountQueryOptions } from "@/lib/queries/billing";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";

import { BillingPreferences as BillingPreferencesForm } from "./BillingPreferences";
import { PrepaidCredit } from "./PrepaidCredit";

const account = (preferences: Schemas["BillingPreferences"]) =>
  billingAccount({ payment_method_on_file: true, preferences });

it("saves preset and custom amounts without changing untouched settings or confusing zero with no limit", async () => {
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  onTestFinished(() => {
    Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  });
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const client = testQueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  let stored: Schemas["BillingPreferences"] = {
    reload_enabled: false,
    reload_threshold_cents: 500,
    reload_amount_cents: 500,
  };
  client.setQueryData(
    pricingCatalogQueryOptions().queryKey,
    pricingCatalog({ credit_purchase: { minimum_cents: 500, maximum_cents: 100000 } }),
  );
  const save = deferred<Response>();
  let holdSave = true;
  vi.stubGlobal("fetch", async (request: Request) => {
    const path = new URL(request.url).pathname;
    if (path === "/v1/billing/preferences" && request.method === "PUT") {
      stored = (await request.json()) as Schemas["BillingPreferences"];
      return holdSave ? save.promise : Response.json(account(stored));
    }
    if (path === "/v1/billing" && request.method === "GET") {
      return Response.json(account(stored));
    }
    throw new Error(`Unexpected request: ${request.method} ${path}`);
  });
  await client.fetchQuery(billingAccountQueryOptions());
  const { rerender } = render(
    <>
      <PrepaidCredit paymentMethodOnFile />
      <BillingPreferencesForm paymentMethodOnFile />
    </>,
    { wrapper: queryClientWrapper(client) },
  );
  expect(screen.getByRole("button", { name: "Add credits" })).toBeEnabled();
  fireEvent.keyDown(screen.getByLabelText("Monthly usage limit, USD"), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "$50.00" }));
  fireEvent.click(screen.getByLabelText("Automatic reload"));
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(screen.getByLabelText("Monthly usage limit, USD")).toBeDisabled());
  holdSave = false;
  await act(async () => save.resolve(Response.json(account(stored))));
  await waitFor(() => expect(screen.getByLabelText("Monthly usage limit, USD")).toBeEnabled());
  await screen.findByText("Changes saved.");
  expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();
  expect(stored.reload_amount_cents).toBe(500);
  fireEvent.keyDown(screen.getByLabelText("Add, USD"), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "Custom amount" }));
  fireEvent.change(screen.getByLabelText("Add, USD, custom amount"), {
    target: { value: "32.75" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await screen.findByText("Changes saved.");
  expect(stored.reload_enabled).toBe(true);
  expect(stored.monthly_usage_limit_nanos).toBe(50_000_000_000);
  expect(stored.reload_amount_cents).toBe(3275);

  rerender(
    <>
      <PrepaidCredit paymentMethodOnFile={false} />
      <BillingPreferencesForm paymentMethodOnFile={false} />
    </>,
  );
  expect(screen.getByRole("button", { name: "Add credits" })).toBeDisabled();
  expect(screen.getByLabelText("Amount in USD")).toBeDisabled();
  expect(screen.getByLabelText("Add, USD")).toBeDisabled();
  expect(screen.getByLabelText("Add, USD, custom amount")).toBeDisabled();
  fireEvent.click(screen.getByLabelText("Automatic reload"));
  expect(screen.getByLabelText("Automatic reload")).toBeDisabled();
  fireEvent.keyDown(screen.getByLabelText("Monthly usage limit, USD"), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "$0.00" }));
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await screen.findByText("Changes saved.");
  expect(stored.monthly_usage_limit_nanos).toBe(0);
  expect(stored.reload_enabled).toBe(false);

  fireEvent.keyDown(screen.getByLabelText("Monthly usage limit, USD"), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: "No limit" }));
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await screen.findByText("Changes saved.");
  expect(stored.monthly_usage_limit_nanos).toBeUndefined();
});
