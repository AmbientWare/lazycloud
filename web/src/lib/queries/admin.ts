import { infiniteQueryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { nextListCursor, LIST_PAGE_SIZE } from "@/lib/queries/infinite-list";
import { accountQueryKeys, EVERY_ACCOUNT, type AccountScope } from "@/lib/queries/workspace-keys";

export function billingAccountsQueryOptions(scope: AccountScope = EVERY_ACCOUNT) {
  return infiniteQueryOptions({
    queryKey: accountQueryKeys.admin.accounts(scope),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/billing/accounts", {
          params: {
            query: {
              limit: LIST_PAGE_SIZE,
              cursor: pageParam || undefined,
              search: scope.search || undefined,
              role: scope.role ?? undefined,
              status: scope.status ?? undefined,
            },
          },
        }),
      );
      return { data: page.accounts, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
  });
}

export function updateUser(user: string, change: Schemas["UserUpdate"]) {
  return ok(api.PATCH("/v1/users/{user}", { params: { path: { user } }, body: change }));
}

export function setComplimentary(user: string, complimentary: boolean) {
  return ok(
    api.PUT("/v1/billing/accounts/{user}/complimentary", {
      params: { path: { user } },
      body: { complimentary },
    }),
  );
}
