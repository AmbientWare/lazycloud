type CodeFile = { file: string; code: string };

type WorkloadSample = CodeFile & {
  focusLine: number;
  resultType: string;
  result: string;
  deployed: string;
};

type Declaration = { name: string; signature: string };

export type TypedClientSample = {
  source: CodeFile;
  path: string;
  version: string;
  files: string[];
  symbols: (Declaration & { kind: "model" | "endpoint" | "function" })[];
  caller: {
    file: string;
    manifest: string;
    toolchain: string;
    lines: {
      before: string[];
      call: { typed: string; accepted: string };
      between: string[];
      readsField: string;
      after: string[];
    };
    completion: { owner: string; members: (Declaration & { badge: string })[] };
    returned: { declaration: string; fields: Declaration[]; read: string };
  };
};

export type LanguageSamples = {
  shop: CodeFile;
  workloads: {
    apis: WorkloadSample & { variables: [name: string, value: string][] };
    functions: WorkloadSample;
    sandboxes: WorkloadSample & {
      files: string[];
      tests: { command: string; runs: [name: string, outcome: string][] };
      project: string[];
      process: string;
    };
    services: WorkloadSample & { kind: string };
    pods: WorkloadSample;
    schedules: WorkloadSample;
  };
  typedClient: TypedClientSample;
  agentTask: {
    folders: { name: string; files: { name: string; added: number }[] }[];
    read: string;
    edited: string;
    test: string;
    running: { name: string; outcome: string };
  };
};
