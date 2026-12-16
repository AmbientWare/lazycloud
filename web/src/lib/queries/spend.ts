import { queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

export function fleetSpendQueryOptions() {
  return queryOptions({
    queryKey: accountQueryKeys.admin.spend(),
    queryFn: () => ok(api.GET("/v1/fleet/spend")),
    refetchInterval: 60_000,
  });
}

export function adminAlertsQueryOptions() {
  return queryOptions({
    queryKey: accountQueryKeys.admin.alerts(),
    queryFn: () => ok(api.GET("/v1/admin-alerts")),
  });
}

export function setAdminAlerts(alerts: Schemas["AdminAlerts"]) {
  return ok(api.PUT("/v1/admin-alerts", { body: alerts }));
}

export function adminMetricsQueryOptions(range: Schemas["AdminMetricsRange"]) {
  return queryOptions({
    queryKey: accountQueryKeys.admin.metrics(range),
    queryFn: () => ok(api.GET("/v1/admin-metrics", { params: { query: { range } } })),
    refetchInterval: 60_000,
  });
}

export function fleetGuardQueryOptions() {
  return queryOptions({
    queryKey: accountQueryKeys.admin.guard(),
    queryFn: () => ok(api.GET("/v1/fleet/guard")),
    refetchInterval: 15_000,
  });
}

export function setFleetGuard(settings: Schemas["FleetGuardSettings"]) {
  return ok(api.PUT("/v1/fleet/guard", { body: settings }));
}

export function stopFleet() {
  return ok(api.PUT("/v1/fleet/stop"));
}

export function resumeFleet() {
  return ok(api.DELETE("/v1/fleet/stop"));
}
