import type { ReactNode } from "react";

import { ContentTransition } from "@/components/shared/ContentTransition";
import {
  InfiniteScrollBoundary,
  type NextPageQuery,
} from "@/components/shared/InfiniteScrollBoundary";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
import { Table, TableBody, TableHeader, TableRow } from "@/components/ui/table";
import { selectInfiniteList, type InfiniteListQueryData } from "@/lib/queries/infinite-list";

type PagedQuery<T> = NextPageQuery & {
  data: InfiniteListQueryData<T> | undefined;
  hasNextPage: boolean;
  isPending: boolean;
  error: Error | null;
};

export function PagedTable<T>({
  query,
  resourceLabel,
  empty,
  columns,
  children: row,
}: {
  query: PagedQuery<T>;
  resourceLabel: string;
  empty: { message: string; detail: string };
  columns: ReactNode;
  children: (item: T) => ReactNode;
}) {
  const { items, nextCursor } = selectInfiniteList(query.data, query.hasNextPage);
  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      {query.isPending ? (
        <TitledRowsSkeleton />
      ) : query.error && !query.isFetchNextPageError ? (
        <PanelError message={query.error.message} />
      ) : items.length === 0 ? (
        <PanelEmpty message={empty.message} detail={empty.detail} className="p-6" />
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <Table className="min-w-3xl table-fixed text-xs">
            <TableHeader>
              <TableRow>{columns}</TableRow>
            </TableHeader>
            <TableBody>{items.map(row)}</TableBody>
          </Table>
          <InfiniteScrollBoundary
            nextCursor={nextCursor}
            query={query}
            resourceLabel={resourceLabel}
          />
        </div>
      )}
    </ContentTransition>
  );
}
