import type { Syntax } from "@/components/ui/code-syntax";
import type { Schemas } from "@/lib/api/client";
import type { ClientContract } from "@/lib/client-contract";
import type { JsonValue } from "@/lib/json";

/** A deployed workload, as code that calls it sees it. */
export type Callee = {
  app: string;
  name: string;
  /** How it is called: as a task, or as what it answers HTTP with. */
  kind: "function" | Schemas["HttpKind"];
  handler: string;
  contract: ClientContract | null | undefined;
};

export type HttpRequest = { url: string; method: string; body?: JsonValue };

/** A client library, and a whole app that connects to a database with it. */
export type DatabaseClient = {
  library: string;
  code: (names: { app: string; database: string }) => string;
};

/** Everything the dashboard shows about one SDK language. */
export type Language = {
  name: string;
  syntax: Syntax;
  /** What `lazycloud app export` needs to write this language's package. */
  exportOptions: string[];
  http: { library: string; code: (request: HttpRequest) => string };
  /** Calls a workload written in this language; null when the SDK has no call for it. */
  sdkCall: (callee: Callee) => string | null;
  /** Runs its handler in the caller's process; null when the SDK cannot. */
  localCall: (callee: Callee) => string | null;
  databaseClients: Record<Schemas["Database"]["engine"], DatabaseClient[]>;
  /** Names a further credential of the database the clients call `db`. */
  databaseCredential: string;
  quickstart: { project: string[]; run: string[] };
};
