import { expect, it } from "vitest";

import { relativeTime } from "./format";

const now = Date.parse("2026-12-11T06:27:00Z");

it.each([
  {
    name: "a file saved by a server one second ahead reads as saved just now",
    value: "2026-12-11T06:27:01Z",
    upcoming: false,
    reads: "just now",
  },
  {
    name: "a sandbox due to expire reads as how long is left",
    value: "2026-12-11T07:12:00Z",
    upcoming: true,
    reads: "in 45 minutes",
  },
  {
    name: "a moment that has passed reads as how long ago",
    value: "2026-12-11T06:22:00Z",
    upcoming: false,
    reads: "5 minutes ago",
  },
])("$name", ({ value, upcoming, reads }) => {
  expect(relativeTime(value, now, { upcoming })).toBe(reads);
});
