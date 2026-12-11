import createClient from "openapi-fetch";

import type { components, paths } from "@/lib/api/generated/openapi";
import { clearStoredAuthToken } from "@/lib/auth";

export type Schemas = components["schemas"];

export class ApiError extends Error {
  readonly status: number;
  readonly statusText: string;
  readonly body: string;
  readonly code: Schemas["ErrorCode"] | null;
  readonly requestId: string;
  readonly retryAt: number | null;

  constructor(
    status: number,
    statusText: string,
    body: string,
    { requestId = "", retryAfter = null }: { requestId?: string; retryAfter?: string | null } = {},
  ) {
    const { message, code } = responseErrorFields(status, statusText, body);
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.statusText = statusText;
    this.body = body;
    this.code = code;
    this.requestId = requestId;
    this.retryAt = retryAfterAt(retryAfter);
  }
}

export function notFound(error: unknown): boolean {
  return error instanceof ApiError && error.status === 404;
}

export class ApiProtocolError extends Error {
  constructor(message = "The API returned an unexpected response", options?: ErrorOptions) {
    super(message, options);
    this.name = "ApiProtocolError";
  }
}

function responseErrorFields(
  status: number,
  statusText: string,
  body: string,
): { message: string; code: Schemas["ErrorCode"] | null } {
  const fallback = `${status} ${statusText}`;
  if (!body) return { message: fallback, code: null };
  let payload: unknown;
  try {
    payload = JSON.parse(body);
  } catch {
    const html = /^\s*(?:<!doctype\s+html|<html\b)/i.test(body);
    return { message: html ? fallback : body.trim() || fallback, code: null };
  }
  if (typeof payload !== "object" || payload === null) return { message: fallback, code: null };
  const { message, code } = payload as { message?: unknown; code?: unknown };
  return {
    message: typeof message === "string" && message.trim() ? message.trim() : fallback,
    code: typeof code === "string" ? (code as Schemas["ErrorCode"]) : null,
  };
}

function retryAfterAt(value: string | null): number | null {
  if (!value) return null;
  const seconds = Number(value);
  if (Number.isFinite(seconds) && seconds >= 0) return Date.now() + seconds * 1_000;
  const timestamp = Date.parse(value);
  return Number.isNaN(timestamp) ? null : Math.max(timestamp, Date.now());
}

export const api = createClient<paths>({
  baseUrl: typeof window === "undefined" ? "http://localhost" : window.location.origin,
  credentials: "same-origin",
  fetch: (request) => globalThis.fetch(request),
});

type Outcome = { data?: unknown; error?: unknown; response: Response };

type Body<R extends Outcome> = [Exclude<R["data"], undefined>] extends [never]
  ? void
  : Exclude<R["data"], undefined>;

export async function ok<R extends Outcome>(pending: Promise<R>): Promise<Body<R>> {
  const { data, error, response } = await pending;
  if (!response.ok) {
    if (response.status === 401) clearStoredAuthToken();
    throw responseApiError(
      response,
      typeof error === "string" ? error : JSON.stringify(error ?? ""),
    );
  }
  return data as Body<R>;
}

export function responseApiError(response: Response, body: string): ApiError {
  return new ApiError(response.status, response.statusText, body, {
    requestId: response.headers.get("X-Request-ID") ?? "",
    retryAfter: response.headers.get("Retry-After"),
  });
}
