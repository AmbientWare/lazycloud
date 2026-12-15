import { mutationOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";

export const INQUIRY_LIMITS = { name: 120, email: 320, company: 120, message: 2000 } as const;

export function submitEnterpriseInquiryMutationOptions() {
  return mutationOptions({
    mutationFn: (body: Schemas["EnterpriseInquiry"]) =>
      ok(api.POST("/v1/enterprise-inquiries", { body })),
  });
}
