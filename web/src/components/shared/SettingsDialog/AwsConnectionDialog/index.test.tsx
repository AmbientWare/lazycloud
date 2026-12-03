import { awsConnection } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import type { Schemas } from "@/lib/api/client";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

import { AwsConnectionDialog } from ".";

describe("AWS connection dialog", () => {
  it("forgets after confirmation and links what stays in AWS", async () => {
    const leftovers: Schemas["AwsLeftover"][] = [
      {
        kind: "stack",
        id: "lazycloud-connection",
        region: "us-east-2",
        console_url: "https://console.aws.amazon.com/cloudformation/stack",
      },
      {
        kind: "instance",
        id: "i-0123456789abcdef0",
        region: "us-west-2",
        console_url: "https://console.aws.amazon.com/ec2/instance",
      },
    ];
    const sent: string[] = [];
    vi.stubGlobal("fetch", async (request: Request) => {
      sent.push(`${request.method} ${new URL(request.url).pathname}`);
      return Response.json({ left_in_aws: leftovers });
    });
    const { queryClient } = renderDialog(
      awsConnection("action_required", { available_actions: ["retry", "forget"] }),
    );

    fireEvent.click(screen.getByRole("button", { name: "Forget connection" }));
    const confirm = screen.getByRole("dialog");
    expect(sent).toEqual([]);
    fireEvent.click(within(confirm).getByRole("button", { name: "Forget connection" }));

    await screen.findByText("lazycloud-connection");
    expect(sent).toEqual(["POST /v1/aws-connection/forget"]);
    expect(queryClient.getQueryData(accountQueryKeys.compute.awsConnection())).toBeNull();
    expect(screen.getByText("i-0123456789abcdef0")).toBeInTheDocument();
    expect(
      screen.getAllByRole("link", { name: "Open" }).map((link) => link.getAttribute("href")),
    ).toEqual(leftovers.map((leftover) => leftover.console_url));
  });
});

function renderDialog(value: Schemas["AwsConnection"]) {
  const queryClient = testQueryClient();
  const rendered = render(
    <AwsConnectionDialog connection={value} open onOpenChange={() => undefined} />,
    { wrapper: queryClientWrapper(queryClient) },
  );
  return { ...rendered, queryClient };
}
