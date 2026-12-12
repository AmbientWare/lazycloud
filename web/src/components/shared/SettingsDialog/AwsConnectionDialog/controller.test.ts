import { apiError } from "@/test/fetch";
import { awsConnection } from "@/test/fixtures";
import { queryClientWrapper, testQueryClient } from "@/test/query-client";
import { QueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { useAwsConnectionController } from "./controller";

type Sent = { method: string; path: string; body: unknown };

function serve(answers: Record<string, (() => Response | Promise<Response>)[]>): Sent[] {
  const sent: Sent[] = [];
  vi.stubGlobal("fetch", async (request: Request) => {
    const path = new URL(request.url).pathname;
    const text = await request.text();
    sent.push({ method: request.method, path, body: text ? JSON.parse(text) : undefined });
    const answer = answers[`${request.method} ${path}`]?.shift();
    if (!answer) throw new Error(`Unexpected request: ${request.method} ${path}`);
    return answer();
  });
  return sent;
}

const unavailable = () => apiError(503, "unavailable", "AWS is unavailable");

describe("AWS connection controller", () => {
  it("connects the trimmed account and keeps a failed attempt visible for retry", async () => {
    const sent = serve({
      "POST /v1/aws-connection": [
        unavailable,
        () => Response.json({ connection: awsConnection(), authorization: {} }, { status: 201 }),
      ],
    });
    const { result } = renderController(testQueryClient(), vi.fn());

    await runAndSettle(result, () => result.current.create(" 123456789012 "));
    expect(result.current.createError?.message).toBe("AWS is unavailable");
    expect(result.current.recoveryError).toBeNull();

    await runAndSettle(result, () => result.current.create("123456789012"));
    expect(result.current.createError).toBeNull();
    expect(sent).toEqual([
      { method: "POST", path: "/v1/aws-connection", body: { account_id: "123456789012" } },
      { method: "POST", path: "/v1/aws-connection", body: { account_id: "123456789012" } },
    ]);
  });
});

function renderController(queryClient: QueryClient, onClose: () => void) {
  return renderHook(() => useAwsConnectionController({ onClose }), {
    wrapper: queryClientWrapper(queryClient),
  });
}

async function runAndSettle(
  result: ReturnType<typeof renderController>["result"],
  run: () => void,
) {
  act(run);
  await waitFor(() => expect(result.current.activeAction).toBeNull());
}
