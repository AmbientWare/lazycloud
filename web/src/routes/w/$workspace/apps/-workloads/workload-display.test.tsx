import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { workload as workloadFixture } from "@/test/fixtures";
import { queryClientWrapper } from "@/test/query-client";

import { PodInstances } from "./PodInstances";
import { WorkloadConfiguration } from "./WorkloadConfiguration";

it("shows a workload's memory with its unit", () => {
  const spec = {
    kind: "function",
    name: "hello",
    resources: { cpu_millis: 1000, memory_mib: 256, memory_limit_mib: 512 },
  } as Schemas["WorkloadSpec"];
  render(<WorkloadConfiguration spec={spec} />);

  expect(screen.getByText("256 MiB (limit 512 MiB)")).toBeVisible();
});

it.each<{ name: string; pod: Partial<Schemas["Workload"]>; says: RegExp }>([
  { name: "a pod that may run one instance", pod: {}, says: /gets a connection/ },
  {
    name: "a pod scaled to zero",
    pod: { scaling: { min_containers: 0, max_containers: 0 } },
    says: /Scale this Pod above zero/,
  },
  { name: "a stopped pod", pod: { state: "stopped" }, says: /Start this Pod/ },
  {
    name: "a pod of a paused app",
    pod: { state: "paused", app_state: "paused" },
    says: /Resume this app/,
  },
])("tells $name how an instance starts", ({ pod: overrides, says }) => {
  const pod = workloadFixture({
    kind: "pod",
    scaling: { min_containers: 0, max_containers: 1 },
    ...overrides,
  });
  render(
    <PodInstances
      workspace="dev"
      workload={pod}
      statusFilter="active"
      onStatusFilterChange={() => {}}
      containers={[]}
      loading={false}
      error={null}
      nextCursor={undefined}
      query={{
        isFetchingNextPage: false,
        isFetchNextPageError: false,
        fetchNextPage: async () => {},
      }}
    />,
    { wrapper: queryClientWrapper() },
  );

  expect(screen.getByText(says)).toBeVisible();
});
