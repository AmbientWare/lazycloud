import type { ReactNode } from "react";

import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { CopyButton } from "@/components/shared/CopyButton";
import { highlight, shellSyntax, type Syntax } from "@/components/ui/code-syntax";
import type { Schemas } from "@/lib/api/client";
import { endpointRequest } from "@/lib/api/invoke";
import { exampleBody } from "@/lib/client-contract";
import { LANGUAGES, languages } from "@/lib/languages";
import type { Callee } from "@/lib/languages/language";
import { invokeUrl } from "@/lib/queries/deployments";

import { curlSnippet, shellSingleQuote } from "./playground-form";

export function CallMethods({
  workspace,
  detail,
}: {
  workspace: string;
  detail: Schemas["WorkloadDetail"];
}) {
  const { workload, release } = detail;
  const { runtime, handler, client_contract: contract, http } = release.spec;
  const webApp = workload.kind === "web";
  const url = invokeUrl(workspace, detail);
  const request = webApp
    ? { url, method: "GET" }
    : endpointRequest(url, http?.methods ?? [], exampleBody(contract));
  const written = runtime && LANGUAGES[runtime];
  const callers = [...languages].sort(
    (left, right) => Number(right === written) - Number(left === written),
  );
  const callee: Callee = {
    workspace,
    app: workload.app,
    name: workload.name,
    kind: webApp ? "web" : http ? "endpoint" : "function",
    handler: handler ?? "",
    methods: http?.methods ?? [],
    contract,
  };
  const sdkCall = written?.sdkCall(callee);
  const localCall = written?.localCall(callee);

  return (
    <div className="content-transition min-w-0 divide-y divide-border/70 px-4 py-1">
      {(contract || webApp) &&
        callers.map(({ name, exportOptions }) => (
          <CallSection key={name} title={`Typed ${name} package`}>
            <Code
              text={[
                `lazycloud app export ${shellSingleQuote(workload.app)}`,
                ...exportOptions,
                `--workspace ${shellSingleQuote(workspace)}`,
              ].join(" ")}
              syntax={shellSyntax}
              label={`Export typed ${name} package`}
            />
          </CallSection>
        ))}
      {written && sdkCall && (
        <CallSection title={`${written.name} SDK`}>
          <Code text={sdkCall} syntax={written.syntax} label="SDK calls" />
        </CallSection>
      )}
      {written && localCall && (
        <CallSection title={`Local ${written.name}`}>
          <Code text={localCall} syntax={written.syntax} label={`Local ${written.name} call`} />
        </CallSection>
      )}
      <CallSection title="curl">
        <Code text={curlSnippet(request)} syntax={shellSyntax} label="curl command" />
      </CallSection>
      {callers.map(({ name, syntax, http: { library, code } }) => (
        <CallSection key={name} title={`${name} ${library}`}>
          <Code text={code(request)} syntax={syntax} label={`${name} HTTP request`} />
        </CallSection>
      ))}
    </div>
  );
}

function CallSection({ title, children }: { title: string; children: ReactNode }) {
  return (
    <details className="group min-w-0">
      <summary className="flex cursor-pointer list-none items-center gap-2 rounded-sm py-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring [&::-webkit-details-marker]:hidden">
        <DisclosureChevron className="group-open:rotate-90 group-open:text-brand" />
        {title}
      </summary>
      <div className="min-w-0 space-y-3 pb-3">{children}</div>
    </details>
  );
}

function Code({ text, label, syntax }: { text: string; label: string; syntax: Syntax }) {
  return (
    <div className="relative min-w-0 rounded-md border bg-muted/20">
      <CopyButton
        value={text}
        label={label}
        size="icon-sm"
        className="absolute top-1.5 right-1.5"
      />
      <pre
        className="m-0 overflow-x-auto p-3 pr-10 font-mono text-xs leading-5 text-muted-foreground"
        aria-label={label}
        tabIndex={0}
      >
        <code>{highlight(text, syntax)}</code>
      </pre>
    </div>
  );
}
