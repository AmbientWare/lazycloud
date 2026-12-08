import { createFileRoute, redirect } from "@tanstack/react-router";

export const Route = createFileRoute("/w/$workspace/storage/databases/$databaseId")({
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/w/$workspace/databases/$databaseId", params, replace: true });
  },
});
