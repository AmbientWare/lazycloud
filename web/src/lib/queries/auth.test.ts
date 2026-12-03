import { expect, it } from "vitest";

import { signedInDestination } from "./auth";

it.each([
  ["/w/dev/apps?settings=tokens#logs", "/w/dev/apps?settings=tokens#logs"],
  ["/w/dev/storage?path=a%2Fb", "/w/dev/storage?path=a%2Fb"],
  ["https://evil.example/", "/dashboard"],
  ["javascript:alert(1)", "/dashboard"],
  ["//evil.example/w/dev", "/dashboard"],
  ["/\\evil.example", "/dashboard"],
  ["/\t/evil.example", "/dashboard"],
  ["w/dev/apps", "/dashboard"],
  ["", "/dashboard"],
  ["/", "/dashboard"],
  ["/signin?error=access_denied", "/dashboard"],
  ["/callback/", "/dashboard"],
])("after sign-in follows only a path inside the dashboard: %j goes to %j", (returnTo, lands) => {
  expect(signedInDestination(returnTo)).toBe(lands);
});
