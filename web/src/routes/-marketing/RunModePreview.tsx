import { highlight } from "@/components/ui/code-syntax";
import { TabsContent } from "@/components/ui/tabs";
import { LANGUAGES } from "@/lib/languages";
import { useLanguageChoice } from "@/lib/languages/choice";

import { LanguageTabs, LanguageTabsList } from "./LanguageTabs";
import { MarketingCard } from "./MarketingPrimitives";
import type { RunModeExample } from "./runModeExamples";
import { CloudWorkloadView, DeployedWorkloadView, LocalInspection } from "./RunWorkloadViews";
import { SAMPLES } from "./samples";
import { usePreviewActivity } from "./usePreviewActivity";

type RunMode = "local" | "cloud" | "production";

export function RunModePreview({ mode, example }: { mode: RunMode; example: RunModeExample }) {
  const { active, previewRef } = usePreviewActivity({ threshold: 0.3 });
  const runtime = useLanguageChoice((state) => state.runtime);
  const { workloads } = SAMPLES[runtime];
  const sample = workloads[example.key];

  return (
    <div className="run-preview" data-mode={mode} ref={previewRef} data-playing={active}>
      {mode === "local" && (
        <LanguageTabs className="flex flex-1 flex-col">
          <div className="run-preview-heading">
            <span>{sample.file}</span>
            <LanguageTabsList />
          </div>
          <TabsContent value={runtime} asChild>
            <MarketingCard surface="inset" className="run-editor">
              {sample.code.split("\n").map((line, index) => (
                <div
                  key={index}
                  className={index + 1 === sample.focusLine ? "run-editor-line" : undefined}
                >
                  <span aria-hidden="true">{index + 1}</span>
                  <code>{highlight(line, LANGUAGES[runtime].syntax)}</code>
                </div>
              ))}
            </MarketingCard>
          </TabsContent>
          <MarketingCard surface="raised" className="run-inspector">
            <div className="run-inspector-heading">
              {example.local.inspector} <span>Local</span>
            </div>
            <LocalInspection example={example} workloads={workloads} />
          </MarketingCard>
          <div className="run-preview-footer">
            <span>{example.local.state}</span>
            <span>Line {sample.focusLine}</span>
          </div>
        </LanguageTabs>
      )}
      {mode === "cloud" && (
        <>
          <div className="run-preview-heading">
            <span>{example.name}</span>
            <span className="run-success">Completed</span>
          </div>
          <CloudWorkloadView example={example} workloads={workloads} />
          <MarketingCard surface="inset" className="run-result">
            <div>
              <span>Result</span>
              <span>{sample.resultType}</span>
            </div>
            <code>{sample.result}</code>
          </MarketingCard>
          <div className="run-preview-footer">
            <span>Cloud compute</span>
            <span>Run complete</span>
          </div>
        </>
      )}
      {mode === "production" && (
        <>
          <div className="run-preview-heading">
            <span>{example.name} / production</span>
            <span className="run-success">Deployed</span>
          </div>
          <DeployedWorkloadView example={example} workloads={workloads} />
          <MarketingCard surface="inset" className="run-response">
            <span>{example.deployment.status}</span>
            <code>{sample.deployed}</code>
          </MarketingCard>
          <div className="run-preview-footer">
            <span>{example.deployment.kind}</span>
            <span className="run-success">{example.deployment.footer}</span>
          </div>
        </>
      )}
    </div>
  );
}
