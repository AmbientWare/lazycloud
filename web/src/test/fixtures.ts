import type { Schemas } from "@/lib/api/client";

export function sessionUser(overrides: Partial<Schemas["User"]> = {}): Schemas["User"] {
  return {
    id: "user-1",
    display_name: "owner",
    email: "",
    avatar_url: "",
    is_admin: true,
    status: "active",
    created_at: "2026-07-21T10:00:00Z",
    ...overrides,
  };
}

export function workspace(
  id: string,
  name: string,
  overrides: Partial<Schemas["Workspace"]> = {},
): Schemas["Workspace"] {
  return {
    id,
    name,
    state: "active",
    role: "owner",
    created_at: "2026-07-21T10:00:00Z",
    deletable: true,
    ...overrides,
  };
}

export function billingPlan(id: "free" | "team"): Schemas["BillingAccount"]["plan"] {
  return {
    id,
    name: id === "free" ? "Free" : "Team",
    terms_version: id === "free" ? "free-v2" : "team-v3",
    monthly_nanos: id === "free" ? 0 : 49_000_000_000,
    included_nanos: id === "free" ? 0 : 10_000_000_000,
    period_started_at: "2026-08-01T00:00:00Z",
    period_ended_at: "2026-09-01T00:00:00Z",
  };
}

export function billingAccount(
  overrides: Partial<Schemas["BillingAccount"]> = {},
): Schemas["BillingAccount"] {
  const month = {
    month_started_at: "2026-08-01T00:00:00Z",
    month_ended_at: "2026-09-01T00:00:00Z",
  };
  return {
    status: "active",
    currency: "USD",
    plan: billingPlan("free"),
    portal_available: true,
    payment_method_on_file: false,
    entitlements: planEntitlements(),
    usage: {
      concurrent_cpu_containers: 0,
      concurrent_gpus: 0,
      workspaces: 1,
      members: 1,
      connected_clouds: 0,
      custom_domains: 0,
    },
    balance_nanos: 2_000_000_000,
    usage_budget: { ...month, spent_nanos: 0 },
    preferences: { reload_enabled: false, reload_threshold_cents: 500, reload_amount_cents: 500 },
    automatic_reload: { ...month, monthly_payment_committed_cents: 0 },
    plan_change_pending: false,
    credits: [],
    ...overrides,
  };
}

function planEntitlements(): Schemas["PlanEntitlements"] {
  return {
    max_concurrent_cpu_containers: 30,
    max_concurrent_gpus: 5,
    gpu_types: ["T4", "L4", "A10G"],
    max_workspaces: 1,
    max_members: 1,
    extra_members: false,
    connected_cloud: false,
    custom_domains: false,
    self_hosted: true,
    region_selection: false,
    retention_days: 1,
    database_backups: 1,
    max_workspace_disk_gib: 0,
  };
}

export function pricingCatalog(
  overrides: Partial<Schemas["PricingCatalog"]> = {},
): Schemas["PricingCatalog"] {
  return {
    pricing_version: "test",
    metered_rates_effective_at: "2026-09-11T00:00:00Z",
    currency: "USD",
    connected_cloud_management_fee_percent: 8,
    credit_purchase: { minimum_cents: 2000, maximum_cents: 100000 },
    trial: { amount_nanos: 2_000_000_000, duration_days: 30, one_time: true },
    no_payment_method: {
      max_concurrent_cpu_containers: 10,
      max_concurrent_gpus: 1,
      gpu_types: ["T4", "L4", "A10G"],
    },
    plans: [
      {
        id: "free",
        terms_version: "free-v2",
        name: "Free",
        summary: "Free plan",
        monthly_nanos: 0,
        included_nanos: 0,
        entitlements: planEntitlements(),
        terms: [],
      },
      {
        id: "team",
        terms_version: "team-v3",
        name: "Team",
        summary: "Team plan",
        monthly_nanos: 49_000_000_000,
        included_nanos: 10_000_000_000,
        entitlements: {
          ...planEntitlements(),
          max_concurrent_cpu_containers: 1_000,
          max_concurrent_gpus: 50,
          max_workspaces: undefined,
          max_members: 3,
          extra_members: true,
          region_selection: true,
          retention_days: 30,
          database_backups: 3,
          custom_domains: true,
        },
        terms: [],
      },
    ],
    shape_rates: [],
    gpu_rates: [],
    placement_rates: [],
    database_rates: [],
    database_sizes: [],
    platform_rate: {
      nanos_per_egress_gib: 0,
      nanos_per_volume_gib_month: 50_000_000,
      nanos_per_seat_month: 10_000_000_000,
      storage_month_seconds: 2_592_000,
    },
    ...overrides,
  };
}

export function awsConnection(
  phase: Schemas["AwsConnection"]["phase"] = "ready",
  fields: Partial<Schemas["AwsConnection"]> = {},
): Schemas["AwsConnection"] {
  return {
    id: "00000000-0000-4000-8000-000000000001",
    account_id: "123456789012",
    phase,
    active_authorization: {
      generation: 1,
      authorization_mode: "managed_stack",
      managed_authorization: {
        stack_name: "compute-connection-test-g1",
        region: "us-east-1",
        generation: 1,
        stack_id:
          "arn:aws:cloudformation:us-east-1:123456789012:stack/compute-connection-test-g1/stack-id",
        template_version: "test.v1",
        template_sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      },
      phase: "ready",
      last_validation_started_at: "2026-07-20T00:00:00Z",
      last_validated_at: "2026-07-20T00:00:01Z",
      created_at: "2026-07-20T00:00:00Z",
      updated_at: "2026-07-20T00:00:01Z",
    },
    revision: 1,
    hosts_workloads: phase === "ready",
    can_manage_existing_capacity: phase === "ready",
    available_actions: phase === "ready" ? ["validate", "reconnect", "remove"] : [],
    detail: "AWS connection state",
    created_at: "2026-07-20T00:00:00Z",
    updated_at: "2026-07-20T00:00:01Z",
    ...fields,
  };
}

export function app(overrides: Partial<Schemas["App"]> = {}): Schemas["App"] {
  return {
    id: "app-1",
    name: "app",
    state: "active",
    workloads: 1,
    running_containers: 0,
    created_at: "2026-01-01T09:00:00Z",
    ...overrides,
  };
}

export function workload(overrides: Partial<Schemas["Workload"]> = {}): Schemas["Workload"] {
  return {
    id: "stub-1",
    app: "app",
    app_state: "active",
    name: "workload",
    kind: "function",
    state: "active",
    running_containers: 0,
    created_at: "2026-01-01T09:00:00Z",
    ...overrides,
  };
}

export function workloadDetail(
  overrides: Parameters<typeof workload>[0],
): Schemas["WorkloadDetail"] {
  const deployed = workload(overrides);
  const { kind, name, version, created_at } = deployed;
  return {
    workload: deployed,
    release: {
      id: "44444444-4444-4444-8444-444444444444",
      name,
      version,
      created_at,
      spec: {
        kind,
        name,
        source: {},
        image: {},
        resources: { cpu_millis: 1000, memory_mib: 256 },
      },
    },
  } as Schemas["WorkloadDetail"];
}

export function container(overrides: Partial<Schemas["Container"]> = {}): Schemas["Container"] {
  return {
    id: "container-1",
    app: "app",
    name: "workload",
    release_id: "release-1",
    state: "ready",
    slots: 1,
    running_tasks: 0,
    cpu_millis: 1000,
    memory_mib: 256,
    created_at: "2026-01-01T09:00:00Z",
    ...overrides,
  };
}

export function statusCounts(
  partial: Partial<Schemas["TaskStatusCounts"]> = {},
): Schemas["TaskStatusCounts"] {
  return { queued: 0, running: 0, succeeded: 0, failed: 0, cancelled: 0, ...partial };
}
