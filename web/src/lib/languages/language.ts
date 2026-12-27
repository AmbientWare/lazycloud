import type { Syntax } from "@/components/ui/code-syntax";
import type { Schemas } from "@/lib/api/client";
import type { HttpRequest } from "@/lib/api/invoke";
import type { ClientContract } from "@/lib/client-contract";

/** A workload another program calls over HTTP or as a task; a realtime app is neither. */
export type Callee = {
  workspace: string;
  app: string;
  name: string;
  kind: Exclude<Schemas["WorkloadKind"], "pod" | "sandbox">;
  handler: string;
  methods: Schemas["HttpMethod"][];
  contract: ClientContract | null | undefined;
};

export type DatabaseClient = {
  library: string;
  code: (names: { app: string; database: string }) => string;
};

export type Language = {
  name: string;
  syntax: Syntax;
  /** What `lazycloud app export` needs to write this language's package. */
  exportOptions: string[];
  http: { library: string; code: (request: HttpRequest) => string };
  sdkCall: (callee: Callee) => string | null;
  localCall: (callee: Callee) => string | null;
  databaseClients: Record<Schemas["Database"]["engine"], DatabaseClient[]>;
  /** Names a further credential of the database the clients call `db`. */
  databaseCredential: string;
  quickstartProject: string[];
};
