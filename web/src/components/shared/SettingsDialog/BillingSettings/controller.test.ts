import { billingAccount, billingPlan, pricingCatalog } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";

import { useBillingSettingsController } from "./controller";

type Account = Schemas["BillingAccount"];

describe("billing settings controller", () => {
  it("sends a cardless account to the card page and starts no plan change", async () => {
    const requests = recordRequests(billingAccount({ payment_method_on_file: false }));
    const assign = stubNavigation();
    const { result } = await mountedController();

    const team = result.current.offers.find((offer) => offer.id === "team");
    expect(team?.action).toBe("card");
    act(() => result.current.choose(team!));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://provider.example/card"));

    expect(requests.planChanges()).toEqual([]);
    expect(requests.sent("POST", "/v1/billing/payment-method-sessions")).toHaveLength(1);
  });

  it("asks before charging a card, and sends nothing until it is answered", async () => {
    const moved = billingAccount({ payment_method_on_file: true, plan: billingPlan("team") });
    const requests = recordRequests(billingAccount({ payment_method_on_file: true }), moved);
    const { result } = await mountedController();

    const team = result.current.offers.find((offer) => offer.id === "team");
    expect(team?.action).toBe("switch");
    act(() => result.current.choose(team!));

    expect(result.current.confirmingChangeTo?.id).toBe("team");
    expect(requests.planChanges()).toEqual([]);

    act(() => result.current.confirmChange());
    await waitFor(() =>
      expect(requests.planChanges()).toEqual([{ plan: "team", terms_version: "team-v3" }]),
    );
  });

  it("confirms before moving down, then sends the plan that was confirmed", async () => {
    const moved = billingAccount({
      payment_method_on_file: true,
      plan: {
        ...billingPlan("team"),
        scheduled_terms_version: "free-v2",
        scheduled_change_at: "2026-09-01T00:00:00Z",
      },
    });
    const requests = recordRequests(
      billingAccount({ payment_method_on_file: true, plan: billingPlan("team") }),
      moved,
    );
    const { result } = await mountedController();

    const free = result.current.offers.find((offer) => offer.id === "free");
    expect(free?.action).toBe("downgrade");
    act(() => result.current.choose(free!));

    expect(result.current.confirmingChangeTo?.id).toBe("free");
    expect(requests.planChanges()).toEqual([]);

    act(() => result.current.confirmChange());
    await waitFor(() =>
      expect(requests.planChanges()).toEqual([{ plan: "free", terms_version: "free-v2" }]),
    );
    await waitFor(() =>
      expect(result.current.summary?.plan.scheduled_terms_version).toBe("free-v2"),
    );
    expect(result.current.summary?.plan.id).toBe("team");

    act(() => result.current.cancelScheduledChange());
    await waitFor(() =>
      expect(requests.planChanges()).toEqual([
        { plan: "free", terms_version: "free-v2" },
        { plan: "team", terms_version: "team-v3" },
      ]),
    );
  });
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
    sent: (method: string, path: string) =>
      sent.filter((call) => call.path === path && call.method === method).map((call) => call.body),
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
