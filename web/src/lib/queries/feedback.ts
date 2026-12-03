import { infiniteQueryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";
import { nextListCursor, LIST_PAGE_SIZE } from "@/lib/queries/infinite-list";
import { accountQueryKeys, type FeedbackScope } from "@/lib/queries/workspace-keys";

export const FEEDBACK_MAX_LENGTH = 2000;

export const FEEDBACK_KINDS = [
  { value: "feature", label: "Feature request" },
  { value: "bug", label: "Bug" },
  { value: "support", label: "Support" },
] as const satisfies readonly { value: Schemas["FeedbackKind"]; label: string }[];

export function submitFeedback(kind: Schemas["FeedbackKind"], message: string) {
  return ok(api.POST("/v1/feedback", { body: { kind, message } }));
}

export function deleteFeedback(feedback: string) {
  return ok(api.DELETE("/v1/feedback/{feedback}", { params: { path: { feedback } } }));
}

export function feedbackQueryOptions(scope: FeedbackScope) {
  return infiniteQueryOptions({
    queryKey: accountQueryKeys.admin.feedback(scope),
    initialPageParam: "",
    queryFn: async ({ pageParam }) => {
      const page = await ok(
        api.GET("/v1/feedback", {
          params: {
            query: {
              limit: LIST_PAGE_SIZE,
              cursor: pageParam || undefined,
              kind: scope.kind ?? undefined,
              search: scope.search || undefined,
            },
          },
        }),
      );
      return { data: page.feedback, next: page.next_cursor ?? "" };
    },
    getNextPageParam: nextListCursor,
  });
}
