import { mutationOptions, queryOptions } from "@tanstack/react-query";

import { api, ok, type Schemas } from "@/lib/api/client";

export const SESSION_MARKER = "session";

export function signInHref(returnTo: string): string {
  const callback = `/callback#code=${encodeURIComponent(returnTo)}`;
  return `/auth/start?return_to=${encodeURIComponent(callback)}`;
}

const SIGNED_OUT_PATHS = new Set(["", "/", "/signin", "/callback"]);

export function signedInDestination(returnTo: string): string {
  if (!returnTo.startsWith("/") || returnTo.startsWith("//")) return "/dashboard";
  const origin = "https://dashboard.invalid";
  let url: URL;
  try {
    url = new URL(returnTo, origin);
  } catch {
    return "/dashboard";
  }
  if (url.origin !== origin) return "/dashboard";
  return SIGNED_OUT_PATHS.has(url.pathname.replace(/\/+$/, "")) ? "/dashboard" : returnTo;
}

export function completeSignInMutationOptions() {
  return mutationOptions({
    mutationFn: () => readSession(),
  });
}

export function currentSessionQueryOptions() {
  return queryOptions({
    queryKey: ["auth", "session"],
    queryFn: () => readSession(),
    retry: false,
  });
}

function readSession(): Promise<Schemas["Me"]> {
  return ok(api.GET("/v1/me"));
}

export function signInProvidersQueryOptions() {
  return queryOptions({
    queryKey: ["auth", "sign-in-providers"],
    queryFn: (): Promise<Schemas["SignInProviders"]> => ok(api.GET("/v1/me/sign-in-providers")),
  });
}

export function signOut(): Promise<Schemas["SignedOut"]> {
  return ok(api.DELETE("/v1/sessions/current"));
}

const devicePath = (userCode: string) => ({ params: { path: { user_code: userCode } } });

export function deviceCodeQueryOptions(userCode: string) {
  return queryOptions({
    queryKey: ["auth", "device-code", userCode],
    queryFn: (): Promise<Schemas["DeviceCode"]> =>
      ok(api.GET("/v1/device-codes/{user_code}", devicePath(userCode))),
    enabled: userCode.length > 0,
    staleTime: 0,
    retry: false,
  });
}

export function approveDeviceCodeMutationOptions() {
  return mutationOptions({
    mutationFn: ({ userCode }: { userCode: string }): Promise<Schemas["DeviceCode"]> =>
      ok(api.POST("/v1/device-codes/{user_code}/approve", devicePath(userCode))),
  });
}

export function denyDeviceCodeMutationOptions() {
  return mutationOptions({
    mutationFn: ({ userCode }: { userCode: string }): Promise<Schemas["DeviceCode"]> =>
      ok(api.POST("/v1/device-codes/{user_code}/deny", devicePath(userCode))),
  });
}
