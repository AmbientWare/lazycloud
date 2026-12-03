import { createLazyFileRoute } from "@tanstack/react-router";

import { MarketingPlatform } from "./-marketing/MarketingPlatform";

export const Route = createLazyFileRoute("/platform")({
  component: MarketingPlatform,
});
