export function downloadUrl(filename: string, url: string): void {
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  anchor.rel = "noopener noreferrer";
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
}

export function downloadBlob(filename: string, blob: Blob): void {
  const url = URL.createObjectURL(blob);
  try {
    downloadUrl(filename, url);
  } finally {
    URL.revokeObjectURL(url);
  }
}

export function base64ToBytes(value: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(atob(value), (character) => character.charCodeAt(0));
}

export async function fileBase64(file: Blob): Promise<string> {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let binary = "";
  const chunkSize = 32_768;
  for (let offset = 0; offset < bytes.length; offset += chunkSize) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + chunkSize));
  }
  return btoa(binary);
}

export function sortFileEntries<T extends { is_dir: boolean }>(
  entries: readonly T[],
  name: (entry: T) => string,
): T[] {
  return [...entries].sort((left, right) =>
    left.is_dir !== right.is_dir ? (left.is_dir ? -1 : 1) : name(left).localeCompare(name(right)),
  );
}
