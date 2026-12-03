import { useEffect, useState } from "react";

export function useBlobUrl(
  blob: Blob | undefined,
  decodeImage: boolean,
): { url: string | undefined; failed: boolean } {
  const [state, setState] = useState<{ blob: Blob; url?: string; failed: boolean } | null>(null);

  useEffect(() => {
    if (!blob) return;
    const url = URL.createObjectURL(blob);
    let cancelled = false;
    const decoded = decodeImage
      ? Object.assign(new Image(), { src: url }).decode()
      : Promise.resolve();
    decoded.then(
      () => {
        if (!cancelled) setState({ blob, url, failed: false });
      },
      () => {
        if (!cancelled) setState({ blob, failed: true });
      },
    );
    return () => {
      cancelled = true;
      URL.revokeObjectURL(url);
    };
  }, [blob, decodeImage]);

  const current = state?.blob === blob ? state : null;
  return { url: current?.url, failed: current?.failed ?? false };
}
