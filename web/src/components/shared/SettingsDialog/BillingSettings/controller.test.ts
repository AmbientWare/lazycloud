import { billingAccount, billingPlan, pricingCatalog } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";

import { useBillingSettingsController } from "./controller";

type Account = Schemas["BillingAccount"];

const onTeam = billingAccount({ payment_method_on_file: true, plan: billingPlan("team") });
const downgradeScheduled = billingAccount({
  payment_method_on_file: true,
  plan: {
    ...billingPlan("team"),
    scheduled_terms_version: "free-v2",
    scheduled_change_at: "2026-09-01T00:00:00Z",
  },
});

it.each([
  {
    change: "an upgrade charged to the card on file",
    initial: billingAccount({ payment_method_on_file: true }),
    afterChange: onTeam,
    plan: "team",
    sends: { plan: "team", terms_version: "team-v3" },
  },
  {
    change: "a downgrade",
    initial: onTeam,
    afterChange: downgradeScheduled,
    plan: "free",
    sends: { plan: "free", terms_version: "free-v2" },
  },
  {
    change: "an upgrade with no card on file, which goes to the card page instead",
    initial: billingAccount({ payment_method_on_file: false }),
    afterChange: onTeam,
    plan: "team",
    sends: null,
  },
])(
  "sends no plan change until it is confirmed, then the plan and terms confirmed: $change",
  async ({ initial, afterChange, plan, sends }) => {
    const requests = recordRequests(initial, afterChange);
    const assign = stubNavigation();
    const { result } = await mountedController();

    const offer = result.current.offers.find((candidate) => candidate.id === plan)!;
    act(() => result.current.choose(offer));
    if (sends === null) {
      await waitFor(() => expect(assign).toHaveBeenCalledWith("https://provider.example/card"));
      expect(requests.planChanges()).toEqual([]);
      return;
    }
    expect(result.current.confirmingChangeTo?.id).toBe(plan);
    expect(requests.planChanges()).toEqual([]);

    act(() => result.current.confirmChange());
    await waitFor(() => expect(requests.planChanges()).toEqual([sends]));
  },
);

it("cancels a scheduled downgrade by sending the current plan again", async () => {
  const requests = recordRequests(downgradeScheduled);
  const { result } = await mountedController();

  act(() => result.current.cancelScheduledChange());
  await waitFor(() =>
    expect(requests.planChanges()).toEqual([{ plan: "team", terms_version: "team-v3" }]),
  );
});

async function mountedController(queryClient: QueryClient = testQueryClient()) {
  const rendered = renderHook(
    () => useBillingSettingsController({ planOpen: true, onPlanOpenChange: vi.fn() }),
    {
      wrapper: queryClientWrapper(queryClient),
    },
  );
  await waitFor(() => expect(rendered.result.current.summary).toBeDefined());
  return rendered;
}

function recordRequests(initial: Account, afterChange: Account = initial) {
  const sent: { path: string; method: string; body: unknown }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    const text = await request.text();
    sent.push({ path, method: request.method, body: text ? JSON.parse(text) : undefined });
    if (path === "/v1/billing/payment-method-sessions") {
      return Response.json({ url: "https://provider.example/card" }, { status: 201 });
    }
    if (path === "/v1/pricing") return Response.json(pricingCatalog());
    if (path === "/v1/billing/plan") return Response.json(afterChange);
    return Response.json(initial);
  });
  return {
    planChanges: () =>
      sent
        .filter((call) => call.path === "/v1/billing/plan" && call.method === "PUT")
        .map((call) => call.body),
  };
}

/** jsdom refuses a real navigation, and leaving is what the card action does. */
function stubNavigation() {
  const assign = vi.fn();
  vi.spyOn(window, "location", "get").mockReturnValue({
    ...window.location,
    href: "http://dashboard.example/w/main/apps?settings=billing",
    assign,
  } as unknown as Location);
  return assign;
}
