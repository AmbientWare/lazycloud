import { useRef, type ReactNode } from "react";
import { ChevronRight, Download, File, Folder, Trash2, Upload } from "lucide-react";

import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { sortFileEntries } from "@/lib/files";
import { formatBytes } from "@/lib/format";
import { cn } from "@/lib/utils";

export type FileEntry = {
  path: string;
  name: string;
  is_dir: boolean;
  size: number;
  modified?: string;
};

export function FileBreadcrumbs({
  path,
  root,
  onNavigate,
}: {
  path: string;
  root: { label: string; path: string };
  onNavigate: (path: string) => void;
}) {
  const parts = path.split("/").filter(Boolean);
  const prefix = root.path === "" || root.path.endsWith("/") ? root.path : `${root.path}/`;
  const crumbs = [
    root,
    ...parts.map((part, index) => ({
      label: part,
      path: prefix + parts.slice(0, index + 1).join("/"),
    })),
  ];
  return (
    <nav
      aria-label="Directory"
      className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto text-xs"
    >
      {crumbs.map((crumb, index) => (
        <span key={crumb.path} className="flex shrink-0 items-center gap-1">
          {index > 0 ? <ChevronRight className="size-3 text-muted-foreground" /> : null}
          <button
            type="button"
            className={cn(
              "interactive-link font-mono hover:text-foreground",
              crumb.path === path ? "text-foreground" : "text-muted-foreground",
            )}
            onClick={() => onNavigate(crumb.path)}
          >
            {crumb.label}
          </button>
        </span>
      ))}
    </nav>
  );
}

export function FileUploadButton({
  pending,
  label,
  onFile,
}: {
  pending: boolean;
  label?: string;
  onFile: (file: File) => void;
}) {
  const input = useRef<HTMLInputElement>(null);
  return (
    <>
      <input
        ref={input}
        type="file"
        className="hidden"
        onChange={(event) => {
          const file = event.currentTarget.files?.[0];
          if (file) onFile(file);
          event.currentTarget.value = "";
        }}
      />
      {label ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          pending={pending}
          icon={<Upload />}
          onClick={() => input.current?.click()}
        >
          {label}
        </Button>
      ) : (
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          aria-label="Upload file"
          title="Upload file"
          pending={pending}
          icon={<Upload />}
          onClick={() => input.current?.click()}
        />
      )}
    </>
  );
}

export function FileTable<T extends FileEntry>({
  pending,
  error,
  entries,
  onNavigate,
  onPreview,
  onDownload,
  onDelete,
  deleteDirectories = false,
  deletingPath,
  footer,
  interactiveRows = false,
  emptyClassName = "p-4",
  className,
}: {
  pending: boolean;
  error: Error | null;
  entries: readonly T[];
  onNavigate: (path: string) => void;
  onPreview?: (entry: T, opener: HTMLElement) => void;
  onDownload: (entry: T) => void;
  onDelete?: (entry: T) => void;
  deleteDirectories?: boolean;
  deletingPath: string | null;
  footer?: ReactNode;
  interactiveRows?: boolean;
  emptyClassName?: string;
  className?: string;
}) {
  const columns = onDelete
    ? "grid-cols-[minmax(0,1fr)_4.5rem_6rem] sm:grid-cols-[minmax(0,1fr)_4.5rem_7rem_6rem]"
    : "grid-cols-[minmax(0,1fr)_4.5rem_1.75rem] sm:grid-cols-[minmax(0,1fr)_4.5rem_7rem_1.75rem]";
  return (
    <>
      <div
        aria-hidden="true"
        className={cn(
          "grid gap-2 border-b border-border/60 px-3 py-1.5 text-2xs text-muted-foreground",
          columns,
        )}
      >
        <span>Name</span>
        <span className="text-right">Size</span>
        <span className="hidden sm:block">Modified</span>
        <span />
      </div>
      <ContentTransition
        pending={pending}
        className={cn("min-h-0 flex-1 divide-y divide-border/60", className)}
      >
        {pending ? (
          <FileListSkeleton />
        ) : error ? (
          <PanelError message={error.message} />
        ) : entries.length === 0 ? (
          <PanelEmpty message="Empty directory" className={emptyClassName} />
        ) : (
          <>
            {sortFileEntries(entries, (entry) => entry.name).map((entry) => (
              <div
                key={entry.path}
                className={cn(
                  "grid min-h-9 items-center gap-2 pr-3 pl-1.5",
                  interactiveRows && "interactive-row",
                  columns,
                )}
              >
                <FileName
                  entry={entry}
                  interactiveRow={!interactiveRows}
                  onNavigate={onNavigate}
                  onPreview={onPreview}
                />
                <span className="font-mono text-right text-2xs tabular-nums text-muted-foreground">
                  {entry.is_dir ? "" : formatBytes(entry.size)}
                </span>
                <span className="hidden truncate text-2xs text-muted-foreground sm:block">
                  {entry.modified ? <LiveRelativeTime value={entry.modified} /> : null}
                </span>
                <span className="flex items-center justify-end gap-0.5">
                  {entry.is_dir ? null : (
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon-sm"
                      aria-label={`Download ${entry.name}`}
                      title="Download"
                      onClick={() => onDownload(entry)}
                    >
                      <Download />
                    </Button>
                  )}
                  {onDelete && (deleteDirectories || !entry.is_dir) ? (
                    <ConfirmButton
                      label={`Delete ${entry.name}`}
                      icon={Trash2}
                      pending={deletingPath === entry.path}
                      disabled={deletingPath !== null}
                      onConfirm={() => onDelete(entry)}
                    />
                  ) : null}
                </span>
              </div>
            ))}
            {footer}
          </>
        )}
      </ContentTransition>
    </>
  );
}

function FileName<T extends FileEntry>({
  entry,
  interactiveRow,
  onNavigate,
  onPreview,
}: {
  entry: T;
  interactiveRow: boolean;
  onNavigate: (path: string) => void;
  onPreview?: (entry: T, opener: HTMLElement) => void;
}) {
  const content = (
    <>
      {entry.is_dir ? (
        <Folder className="size-3.5 shrink-0 text-brand" aria-hidden="true" />
      ) : (
        <File className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
      )}
      <span className="font-mono truncate">{entry.name}</span>
    </>
  );
  const className = "flex min-w-0 items-center gap-2 rounded-md px-1.5 py-1.5 text-left text-sm";
  if (!entry.is_dir && !onPreview) return <span className={className}>{content}</span>;
  return (
    <button
      type="button"
      className={cn(interactiveRow ? "interactive-row" : "interactive-link", className)}
      onClick={(event) =>
        entry.is_dir ? onNavigate(entry.path) : onPreview?.(entry, event.currentTarget)
      }
    >
      {content}
    </button>
  );
}

function FileListSkeleton() {
  return (
    <div aria-hidden="true" className="divide-y divide-border/60">
      {Array.from({ length: 5 }, (_, index) => (
        <div key={index} className="flex items-center gap-2 px-3 py-2">
          <Skeleton className="size-4" />
          <Skeleton className="h-3.5 w-48" />
          <Skeleton className="ml-auto h-3 w-16" />
        </div>
      ))}
    </div>
  );
}
