import { useState, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { ActionError } from "@/components/shared/ActionError";
import { ApiErrorNotice } from "@/components/shared/ApiErrorNotice";
import { accountName } from "@/components/shared/AuthGate/session";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { FeedbackKindIcon } from "@/components/shared/FeedbackKindIcon";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RangeControl } from "@/components/shared/RangeControl";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { Input } from "@/components/ui/input";
import { ApiError, type Schemas } from "@/lib/api/client";
import { deleteFeedback, FEEDBACK_KINDS, feedbackQueryOptions } from "@/lib/queries/feedback";
import { selectInfiniteList } from "@/lib/queries/infinite-list";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { cn } from "@/lib/utils";

import { useDebounced } from "./controller";

type Feedback = Schemas["Feedback"];
type Kind = Schemas["FeedbackKind"];

const FILTERS: { key: Kind | "all"; label: string; icon?: ReactNode }[] = [
  { key: "all", label: "All" },
  {
    key: "feature",
    label: "Features",
    icon: <FeedbackKindIcon kind="feature" className="size-3.5" />,
  },
  { key: "bug", label: "Bugs", icon: <FeedbackKindIcon kind="bug" className="size-3.5" /> },
  {
    key: "support",
    label: "Support",
    icon: <FeedbackKindIcon kind="support" className="size-3.5" />,
  },
];

function kindLabel(kind: Kind): string {
  return FEEDBACK_KINDS.find((option) => option.value === kind)?.label ?? kind;
}

export function FeedbackSettings() {
  const queryClient = useQueryClient();
  const [kind, setKind] = useState<Kind | null>(null);
  const [search, setSearch] = useState("");
  const settledSearch = useDebounced(search.trim());
  const query = useInfiniteQuery(feedbackQueryOptions({ kind, search: settledSearch }));
  const [openId, setOpenId] = useState<string | null>(null);
  const remove = useMutation({
    mutationFn: deleteFeedback,
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: accountQueryKeys.admin.feedback.root() }),
  });
  const { items, nextCursor } = selectInfiniteList(query.data, query.hasNextPage);
  const forbidden = query.error instanceof ApiError && query.error.status === 403;
  const narrowed = Boolean(kind || search);

  return (
    <Panel
      pending={query.isPending}
      title="Feedback"
      className="min-h-0 flex-1"
      contentClassName="flex flex-col overflow-hidden"
    >
      {forbidden ? null : (
        <div className="flex shrink-0 flex-col gap-2 border-b border-border px-4 py-3 sm:flex-row sm:items-center">
          <Input
            aria-label="Search feedback"
            className="sm:flex-1"
            onChange={(event) => setSearch(event.target.value)}
            placeholder="Search messages, names, or emails"
            value={search}
          />
          <RangeControl
            ariaLabel="Type"
            className="self-start sm:self-auto"
            options={FILTERS}
            value={kind ?? "all"}
            onChange={(next) => setKind(next === "all" ? null : next)}
          />
        </div>
      )}
      <div className="min-h-0 flex-1 overflow-y-auto">
        {query.isPending ? (
          <RowsSkeleton rows={3} height="h-9" className="space-y-3" />
        ) : forbidden ? (
          <PanelError message="Only an administrator can see feedback." />
        ) : query.isError && !query.data ? (
          <ApiErrorNotice error={query.error} title="Could not load feedback" />
        ) : items.length === 0 ? (
          <PanelEmpty
            message={narrowed ? "No feedback matches these filters" : "No feedback yet"}
            className="min-h-full p-4"
          />
        ) : (
          <div>
            <ul className="divide-y divide-border/70">
              {items.map((item) => (
                <FeedbackItem
                  key={item.id}
                  item={item}
                  open={openId === item.id}
                  onToggle={() => setOpenId(openId === item.id ? null : item.id)}
                  deleting={remove.isPending && remove.variables === item.id}
                  deleteError={
                    remove.isError && remove.variables === item.id ? remove.error.message : null
                  }
                  onDelete={() => remove.mutate(item.id)}
                />
              ))}
            </ul>
            <InfiniteScrollBoundary
              nextCursor={nextCursor}
              loading={query.isFetchingNextPage}
              error={query.isFetchNextPageError}
              onLoadMore={() => void query.fetchNextPage()}
              resourceLabel="feedback"
            />
          </div>
        )}
      </div>
    </Panel>
  );
}

function FeedbackItem({
  item,
  open,
  onToggle,
  deleting,
  deleteError,
  onDelete,
}: {
  item: Feedback;
  open: boolean;
  onToggle: () => void;
  deleting: boolean;
  deleteError: string | null;
  onDelete: () => void;
}) {
  const { author } = item;
  const name = accountName(author);
  return (
    <li className={cn(open && "bg-background/35")}>
      <button
        type="button"
        aria-expanded={open}
        data-selected={open}
        onClick={onToggle}
        className="interactive-row group flex w-full min-w-0 items-center gap-3 px-3 py-3 text-left"
      >
        <DisclosureChevron open={open} className="interactive-row-indicator" />
        <span title={kindLabel(item.kind)} className="shrink-0 text-muted-foreground">
          <FeedbackKindIcon kind={item.kind} className="size-4" />
          <span className="sr-only">{kindLabel(item.kind)}</span>
        </span>
        <span
          className={cn(
            "min-w-0 flex-1 truncate text-sm",
            open ? "text-muted-foreground" : "text-foreground",
          )}
        >
          {item.message}
        </span>
        <span className="hidden max-w-40 shrink-0 truncate text-xs text-muted-foreground sm:block">
          {name}
        </span>
        <LiveRelativeTime
          value={item.created_at}
          className="w-24 shrink-0 text-right text-xs text-muted-foreground"
        />
      </button>
      {open ? (
        <div className="flex gap-3 pt-1 pr-3 pb-4 pl-[4.125rem]">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2 text-xs text-muted-foreground">
              <Avatar author={author} />
              <span className="truncate text-foreground">{name}</span>
              {author.email && author.email !== name ? (
                <span className="truncate">{author.email}</span>
              ) : null}
            </div>
            <p className="mt-3 max-w-prose whitespace-pre-wrap break-words text-sm leading-relaxed">
              {item.message}
            </p>
            <ActionError error={deleteError} className="mt-3" />
          </div>
          <ConfirmButton
            label="Delete feedback"
            icon={Trash2}
            pending={deleting}
            onConfirm={onDelete}
          />
        </div>
      ) : null}
    </li>
  );
}

function Avatar({ author }: { author: Schemas["User"] }) {
  if (author.avatar_url) {
    return <img src={author.avatar_url} alt="" className="size-5 shrink-0 rounded-md" />;
  }
  return (
    <span
      aria-hidden="true"
      className="flex size-5 shrink-0 items-center justify-center rounded-md bg-muted text-2xs font-medium text-muted-foreground"
    >
      {accountName(author).slice(0, 1).toUpperCase()}
    </span>
  );
}
