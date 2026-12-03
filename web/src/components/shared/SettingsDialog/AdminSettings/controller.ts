import { useEffect, useState } from "react";
import {
  useInfiniteQuery,
  useMutation,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import { ApiError, type Schemas } from "@/lib/api/client";
import { billingAccountsQueryOptions, setComplimentary, updateUser } from "@/lib/queries/admin";
import {
  selectInfiniteList,
  updateListItems,
  type InfiniteListQueryData,
} from "@/lib/queries/infinite-list";
import { accountQueryKeys, EVERY_ACCOUNT, type AccountScope } from "@/lib/queries/workspace-keys";

type BillingAccountAdmin = Schemas["BillingAccountAdmin"];
type PlatformRole = Schemas["PlatformRole"];
type User = Schemas["User"];

type AccountPages = InfiniteListQueryData<BillingAccountAdmin>;

const SEARCH_DEBOUNCE_MS = 250;

export function useDebounced<T>(value: T): T {
  const [settled, setSettled] = useState(value);
  useEffect(() => {
    const timer = setTimeout(() => setSettled(value), SEARCH_DEBOUNCE_MS);
    return () => clearTimeout(timer);
  }, [value]);
  return settled;
}

type ConfirmedAction = "demote" | "disable" | "revoke";

export type PendingConfirmation = {
  action: ConfirmedAction;
  account: BillingAccountAdmin;
};

type Command =
  | { kind: "role"; userId: string; role: PlatformRole }
  | { kind: "status"; userId: string; status: User["status"] }
  | { kind: "complimentary"; userId: string; complimentary: boolean };

type CommandResult = { user: User } | { account: BillingAccountAdmin };

type AccountFilters = AccountScope;

export type AdminSettingsController = {
  accounts: readonly BillingAccountAdmin[];
  filters: AccountFilters;
  setSearch: (search: string) => void;
  setRoleFilter: (role: PlatformRole | null) => void;
  setStatusFilter: (status: User["status"] | null) => void;
  clearFilters: () => void;
  narrowed: boolean;
  isLoading: boolean;
  loadError: Error | null;
  forbidden: boolean;
  nextCursor: string | undefined;
  loadingMore: boolean;
  loadMoreError: boolean;
  loadMore: () => void;
  isSelf: (account: BillingAccountAdmin) => boolean;
  setRole: (account: BillingAccountAdmin, role: PlatformRole) => void;
  toggleStatus: (account: BillingAccountAdmin) => void;
  toggleComplimentary: (account: BillingAccountAdmin) => void;
  confirming: PendingConfirmation | null;
  confirm: () => void;
  dismiss: () => void;
  pendingUserId: string | null;
  error: Error | null;
};

export function useAdminSettingsController({
  actingUserId,
}: {
  actingUserId: string;
}): AdminSettingsController {
  const queryClient = useQueryClient();
  const [filters, setFilters] = useState<AccountFilters>(EVERY_ACCOUNT);
  const search = useDebounced(filters.search);
  const query = useInfiniteQuery(
    billingAccountsQueryOptions({ search, role: filters.role, status: filters.status }),
  );
  const [confirming, setConfirming] = useState<PendingConfirmation | null>(null);

  const command = useMutation({
    mutationFn: runCommand,
    onSuccess: (result, sent) => {
      patchAccount(queryClient, sent.userId, (row) =>
        "account" in result ? result.account : { ...row, user: result.user },
      );
      setConfirming(null);
    },
  });

  const isSelf = (account: BillingAccountAdmin) => account.user.id === actingUserId;

  const narrowed = Boolean(filters.search || filters.role || filters.status);

  const run = (next: Command) => {
    if (command.isPending) return;
    command.mutate(next);
  };

  const setRole = (account: BillingAccountAdmin, role: PlatformRole) => {
    if (command.isPending || platformRole(account.user) === role) return;
    if (role === "member") {
      if (isSelf(account)) return;
      setConfirming({ action: "demote", account });
      return;
    }
    run({ kind: "role", userId: account.user.id, role });
  };

  const toggleStatus = (account: BillingAccountAdmin) => {
    if (command.isPending) return;
    if (account.user.status === "active") {
      if (isSelf(account)) return;
      setConfirming({ action: "disable", account });
      return;
    }
    run({ kind: "status", userId: account.user.id, status: "active" });
  };

  const toggleComplimentary = (account: BillingAccountAdmin) => {
    if (command.isPending) return;
    if (account.complimentary_since) {
      setConfirming({ action: "revoke", account });
      return;
    }
    run({ kind: "complimentary", userId: account.user.id, complimentary: true });
  };

  const confirm = () => {
    if (!confirming || command.isPending) return;
    const userId = confirming.account.user.id;
    switch (confirming.action) {
      case "demote":
        run({ kind: "role", userId, role: "member" });
        return;
      case "disable":
        run({ kind: "status", userId, status: "disabled" });
        return;
      case "revoke":
        run({ kind: "complimentary", userId, complimentary: false });
        return;
    }
  };

  const { items: accounts, nextCursor } = selectInfiniteList(query.data, query.hasNextPage);

  return {
    accounts,
    filters,
    setSearch: (search) => setFilters((current) => ({ ...current, search })),
    setRoleFilter: (role) => setFilters((current) => ({ ...current, role })),
    setStatusFilter: (status) => setFilters((current) => ({ ...current, status })),
    clearFilters: () => setFilters(EVERY_ACCOUNT),
    narrowed,
    isLoading: query.isPending,
    loadError: query.error,
    forbidden: query.error instanceof ApiError && query.error.status === 403,
    nextCursor,
    loadingMore: query.isFetchingNextPage,
    loadMoreError: query.isFetchNextPageError,
    loadMore: () => void query.fetchNextPage(),
    isSelf,
    setRole,
    toggleStatus,
    toggleComplimentary,
    confirming,
    confirm,
    dismiss: () => {
      if (command.isPending) return;
      setConfirming(null);
    },
    pendingUserId: command.isPending ? command.variables.userId : null,
    error: command.error,
  };
}

export function platformRole(user: User): PlatformRole {
  return user.is_admin ? "administrator" : "member";
}

async function runCommand(sent: Command): Promise<CommandResult> {
  switch (sent.kind) {
    case "role":
      return { user: await updateUser(sent.userId, { role: sent.role }) };
    case "status":
      return { user: await updateUser(sent.userId, { status: sent.status }) };
    case "complimentary":
      return { account: await setComplimentary(sent.userId, sent.complimentary) };
  }
}

function patchAccount(
  queryClient: QueryClient,
  userId: string,
  patch: (row: BillingAccountAdmin) => BillingAccountAdmin,
): void {
  queryClient.setQueriesData<AccountPages>(
    { queryKey: accountQueryKeys.admin.accounts.root() },
    (current) => updateListItems(current, (row) => (row.user.id === userId ? patch(row) : row)),
  );
}
