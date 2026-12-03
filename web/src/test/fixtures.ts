import type { Schemas } from "@/lib/api/client";

export function sessionUser(): Schemas["User"] {
  return {
    id: "user-1",
    display_name: "owner",
    email: "",
    avatar_url: "",
    github_login: "",
    is_admin: true,
    status: "active",
    created_at: "2026-07-21T10:00:00Z",
  };
}

export function workspace(id: string, name: string): Schemas["Workspace"] {
  return {
    id,
    name,
    state: "active",
    role: "owner",
    created_at: "2026-07-21T10:00:00Z",
  };
}
