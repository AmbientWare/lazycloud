import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { ContentTransition } from "@/components/shared/ContentTransition";
import { FilePreviewBody, ImagePreview, TextPreview } from "@/components/shared/FilePreview";
import { useBlobUrl } from "@/components/shared/FilePreview/useBlobUrl";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { artifactContentQueryOptions } from "@/lib/queries/artifacts";

export type ArtifactPreviewKind = "image" | "pdf" | "text";

export function ArtifactPreview({
  artifact,
  workspace,
  kind,
}: {
  artifact: Schemas["Artifact"];
  workspace: string;
  kind: ArtifactPreviewKind;
}) {
  const query = useQuery(artifactContentQueryOptions(workspace, artifact));
  const blob = query.data;
  const preview = useBlobUrl(blob, kind === "image");
  const [text, setText] = useState<{ blob: Blob; value: string | null } | null>(null);
  const [pdfLoaded, setPdfLoaded] = useState(false);
  const currentText = text?.blob === blob ? text : null;
  const textValue = currentText?.value ?? null;
  const content =
    preview.url && (kind !== "text" || textValue !== null)
      ? { url: preview.url, text: textValue }
      : null;
  const failure =
    query.error?.message ??
    (preview.failed || (currentText && currentText.value === null)
      ? "This file could not be previewed. Download it to inspect the file."
      : null);
  const pending = !failure && (!content || (kind === "pdf" && !pdfLoaded));

  useEffect(() => {
    if (!blob || kind !== "text") return;
    let cancelled = false;
    blob.text().then(
      (value) => {
        if (!cancelled) setText({ blob, value });
      },
      () => {
        if (!cancelled) setText({ blob, value: null });
      },
    );
    return () => {
      cancelled = true;
    };
  }, [blob, kind]);

  return (
    <FilePreviewBody pending={pending}>
      {failure ? (
        <div className="m-auto p-4 text-center">
          <PanelError message={failure} />
          {query.isError && (
            <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
              Retry
            </Button>
          )}
        </div>
      ) : (
        content && (
          <ContentTransition pending={pending} className="flex min-h-0 flex-1 flex-col">
            {kind === "pdf" ? (
              <iframe
                src={content.url}
                title={artifact.filename}
                onLoad={() => setPdfLoaded(true)}
                className={`min-h-0 w-full flex-1 border-0 ${pdfLoaded ? "visible" : "invisible"}`}
              />
            ) : kind === "image" ? (
              <ImagePreview url={content.url} alt={artifact.filename} />
            ) : (
              <TextPreview text={content.text ?? ""} />
            )}
          </ContentTransition>
        )
      )}
    </FilePreviewBody>
  );
}
