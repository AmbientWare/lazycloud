export const LIVE_LIST_MAX_PAGES = 3;

export const LIST_PAGE_SIZE = 50;

export function nextListCursor(
  lastPage: { next: string },
  pages: readonly { next: string }[],
): string | undefined {
  if (!lastPage.next) return undefined;
  const repeated = pages.some(
    (page, index) => index < pages.length - 1 && page.next === lastPage.next,
  );
  return repeated ? undefined : lastPage.next;
}

export type InfiniteListQueryData<TItem> = {
  readonly pages: readonly {
    readonly data: readonly TItem[];
    readonly next: string;
  }[];
};

export function updateListItems<TItem>(
  data: InfiniteListQueryData<TItem> | undefined,
  update: (item: TItem) => TItem | null,
): InfiniteListQueryData<TItem> | undefined {
  if (!data) return data;
  return {
    ...data,
    pages: data.pages.map((page) => ({
      ...page,
      data: page.data.flatMap((item) => {
        const next = update(item);
        return next === null ? [] : [next];
      }),
    })),
  };
}

export function prependListItem<TItem>(
  data: InfiniteListQueryData<TItem> | undefined,
  item: TItem,
): InfiniteListQueryData<TItem> | undefined {
  const [first, ...rest] = data?.pages ?? [];
  if (!data || !first) return data;
  return { ...data, pages: [{ ...first, data: [item, ...first.data] }, ...rest] };
}

type InfiniteListSelection<TItem> = {
  items: TItem[];
  nextCursor: string | undefined;
};

export function selectInfiniteList<TItem>(
  data: InfiniteListQueryData<TItem> | undefined,
  hasNextPage: boolean | undefined,
  itemKey?: (item: TItem) => string,
): InfiniteListSelection<TItem> {
  const items: TItem[] = [];
  const seen = itemKey ? new Set<string>() : undefined;

  for (const page of data?.pages ?? []) {
    for (const item of page.data) {
      if (itemKey && seen) {
        const key = itemKey(item);
        if (seen.has(key)) continue;
        seen.add(key);
      }
      items.push(item);
    }
  }

  return {
    items,
    nextCursor: hasNextPage ? data?.pages.at(-1)?.next || undefined : undefined,
  };
}

export async function allPages<T>(
  read: (cursor: string | undefined) => Promise<{ items: T[]; next?: string }>,
): Promise<T[]> {
  const items: T[] = [];
  let cursor: string | undefined;
  do {
    const page = await read(cursor);
    items.push(...page.items);
    cursor = page.next;
  } while (cursor);
  return items;
}
