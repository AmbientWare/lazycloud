import { infiniteQueryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { nextListCursor, LIST_PAGE_SIZE } from "@/lib/queries/infinite-list";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";

export type CreateTokenInput = {
  name: string;
  expiresInSeconds: number | null;
};

export function tokensQueryOptions(includeDevice: boolean) {
  return infiniteQueryOptions({
    queryKey: [...accountQueryKeys.tokens(), { includeDevice }],
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/tokens", {
          params: {
            query: {
              limit: LIST_PAGE_SIZE,
              include_device: includeDevice,
              cursor: pageParam || undefined,
            },
          },
        }),
      );
      return { data: page.tokens, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
  });
}

export function createToken(input: CreateTokenInput): Promise<Schemas["CreatedToken"]> {
  return ok(
    api.POST("/v1/tokens", {
      body: {
        name: input.name.trim(),
        ...(input.expiresInSeconds === null ? {} : { expires_in_seconds: input.expiresInSeconds }),
      },
    }),
  );
}

export async function revokeToken(tokenId: string): Promise<null> {
  await ok(api.DELETE("/v1/tokens/{token}", { params: { path: { token: tokenId } } }));
  return null;
}
