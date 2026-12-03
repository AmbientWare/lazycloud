import { useMemo, useRef, useState } from "react";
import { useInfiniteQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";

import type { Schemas } from "@/lib/api/client";
import {
  createToken,
  revokeToken,
  tokensQueryOptions,
  type CreateTokenInput,
} from "@/lib/queries/tokens";
import {
  prependListItem,
  selectInfiniteList,
  updateListItems,
  type InfiniteListQueryData,
} from "@/lib/queries/infinite-list";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { asError } from "@/lib/utils";

type Token = Schemas["Token"];
type TokenPages = InfiniteListQueryData<Token>;

type CreateMode = "closed" | "drafting" | "creating" | "issued" | "error";
type ActionMode = "idle" | "running" | "error";

export type IssuedToken = {
  secret: string;
  name: string;
  prefix: string;
};

type CreateState =
  | { mode: "closed" | "drafting" | "creating" }
  | { mode: "issued"; issued: IssuedToken }
  | { mode: "error"; error: Error };

type ActionState =
  | { mode: "idle" }
  | { mode: "running"; tokenId: string }
  | { mode: "error"; tokenId: string; error: Error };

type ControllerState = {
  create: CreateState;
  action: ActionState;
};

export type AccessTokensController = {
  tokens: readonly Token[];
  isLoading: boolean;
  loadError: Error | null;
  nextCursor: string | undefined;
  loadingMore: boolean;
  loadMoreError: boolean;
  loadMore: () => void;
  createMode: CreateMode;
  createError: Error | null;
  issued: IssuedToken | null;
  beginCreate: () => void;
  cancelCreate: () => void;
  create: (input: CreateTokenInput) => void;
  dismissIssued: () => void;
  actionMode: ActionMode;
  actionTokenId: string | null;
  actionError: Error | null;
  revoke: (token: Token) => void;
  isCommandPending: boolean;
};

const IDLE: ControllerState = {
  create: { mode: "closed" },
  action: { mode: "idle" },
};

export function useAccessTokensController(showDeviceTokens: boolean): AccessTokensController {
  const queryClient = useQueryClient();
  const query = useInfiniteQuery(tokensQueryOptions(showDeviceTokens));
  const { items: tokens, nextCursor } = useMemo(
    () => selectInfiniteList(query.data, query.hasNextPage, (token) => token.id),
    [query.data, query.hasNextPage],
  );
  const [state, setState] = useState<ControllerState>(IDLE);
  const commandRunning = useRef(false);

  const beginCreate = () => {
    if (commandRunning.current || state.create.mode !== "closed" || state.action.mode !== "idle") {
      return;
    }
    setState({ create: { mode: "drafting" }, action: { mode: "idle" } });
  };

  const cancelCreate = () => {
    if (commandRunning.current || !isDraftable(state.create.mode)) return;
    setState(IDLE);
  };

  const runCreate = (input: CreateTokenInput) => {
    if (commandRunning.current || !isDraftable(state.create.mode)) return;
    commandRunning.current = true;
    setState({ create: { mode: "creating" }, action: { mode: "idle" } });
    void createToken(input)
      .then((result) => {
        insertTokenRecord(queryClient, result.record);
        setState({
          create: {
            mode: "issued",
            issued: {
              secret: result.token,
              name: result.record.name,
              prefix: result.record.prefix,
            },
          },
          action: { mode: "idle" },
        });
      })
      .catch((error: unknown) => {
        setState({ create: { mode: "error", error: asError(error) }, action: { mode: "idle" } });
      })
      .finally(() => {
        commandRunning.current = false;
      });
  };

  const dismissIssued = () => {
    if (state.create.mode !== "issued") return;
    setState(IDLE);
  };

  const revoke = (token: Token) => {
    if (commandRunning.current || state.create.mode !== "closed") return;
    const tokenId = token.id;
    commandRunning.current = true;
    setState({ create: { mode: "closed" }, action: { mode: "running", tokenId } });
    void revokeToken(tokenId)
      .then(() => removeTokenRecord(queryClient, tokenId))
      .then(() => setState(IDLE))
      .catch((error: unknown) => {
        setState({
          create: { mode: "closed" },
          action: { mode: "error", tokenId, error: asError(error) },
        });
      })
      .finally(() => {
        commandRunning.current = false;
      });
  };

  return {
    tokens,
    isLoading: query.isPending,
    loadError: query.error,
    nextCursor,
    loadingMore: query.isFetchingNextPage,
    loadMoreError: query.isFetchNextPageError,
    loadMore: () => void query.fetchNextPage(),
    createMode: state.create.mode,
    createError: state.create.mode === "error" ? state.create.error : null,
    issued: state.create.mode === "issued" ? state.create.issued : null,
    beginCreate,
    cancelCreate,
    create: runCreate,
    dismissIssued,
    actionMode: state.action.mode,
    actionTokenId: state.action.mode === "idle" ? null : state.action.tokenId,
    actionError: state.action.mode === "error" ? state.action.error : null,
    revoke,
    isCommandPending: state.create.mode === "creating" || state.action.mode === "running",
  };
}

function isDraftable(mode: CreateMode): boolean {
  return mode === "drafting" || mode === "error";
}

function insertTokenRecord(queryClient: QueryClient, record: Token): void {
  queryClient.setQueriesData<TokenPages>({ queryKey: accountQueryKeys.tokens() }, (current) =>
    prependListItem(withoutToken(current, record.id), record),
  );
}

function removeTokenRecord(queryClient: QueryClient, tokenId: string): void {
  queryClient.setQueriesData<TokenPages>({ queryKey: accountQueryKeys.tokens() }, (current) =>
    withoutToken(current, tokenId),
  );
}

function withoutToken(current: TokenPages | undefined, tokenId: string): TokenPages | undefined {
  return updateListItems(current, (token) => (token.id === tokenId ? null : token));
}
