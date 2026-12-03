import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from "react";
import { focusManager, useQueryClient, type Query, type QueryKey } from "@tanstack/react-query";

import { useEventStream } from "@/hooks/useEventStream";
import type { Schemas } from "@/lib/api/client";
import { accountQueryKeys, workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import {
  WorkspaceLiveUpdatesContext,
  type WorkspaceLiveUpdatesContextValue,
} from "@/lib/workspace-context";
import {
  workspaceInvalidationTargets,
  type WorkspaceInvalidationTarget,
} from "./workspace-invalidations";

const ORDINARY_BATCH_MS = 150;

const EXPENSIVE_MIN_INTERVAL_MS = 15_000;

const RECOVERY_INTERVAL_MS = 300_000;

type ExpensiveTarget = {
  queryKey: QueryKey;
  invalidatedAt: number;
  timer: ReturnType<typeof setTimeout> | undefined;
};

export function WorkspaceLiveUpdatesProvider({
  workspace,
  children,
}: {
  workspace: string;
  children: ReactNode;
}) {
  const queryClient = useQueryClient();
  const ordinaryTargets = useRef(new Map<string, QueryKey>());
  const ordinaryTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const expensiveTargets = useRef(new Map<string, ExpensiveTarget>());
  const resumable = useRef(false);
  const [contractInvalid, setContractInvalid] = useState(false);

  const visible = useSyncExternalStore(subscribeToVisibility, isVisible, alwaysVisible);
  const streamUrl = `/v1/workspaces/${encodeURIComponent(workspace)}/changes/stream`;

  const invalidateTarget = useCallback(
    (queryKey: QueryKey) =>
      queryClient.invalidateQueries({
        queryKey,
        refetchType: "active",
        predicate: (query) =>
          query.meta?.workspaceLiveEnabled === true &&
          (query.state.status !== "error" || query.meta.workspaceLiveRecoverErrors !== false),
      }),
    [queryClient],
  );

  const flushOrdinary = useCallback(() => {
    const queryKeys = [...ordinaryTargets.current.values()];
    ordinaryTargets.current.clear();
    for (const queryKey of queryKeys) void invalidateTarget(queryKey);
  }, [invalidateTarget]);

  const enqueue = useCallback(
    (target: WorkspaceInvalidationTarget) => {
      const id = JSON.stringify(target.queryKey);
      if (!target.expensive) {
        ordinaryTargets.current.set(id, target.queryKey);
        if (ordinaryTimer.current !== undefined) return;
        ordinaryTimer.current = setTimeout(() => {
          ordinaryTimer.current = undefined;
          flushOrdinary();
        }, ORDINARY_BATCH_MS);
        return;
      }

      const now = Date.now();
      const pending = expensiveTargets.current.get(id);
      if (pending === undefined) {
        expensiveTargets.current.set(id, {
          queryKey: target.queryKey,
          invalidatedAt: now,
          timer: undefined,
        });
        void invalidateTarget(target.queryKey);
        return;
      }
      if (pending.timer !== undefined) return;
      const waitMs = EXPENSIVE_MIN_INTERVAL_MS - (now - pending.invalidatedAt);
      if (waitMs <= 0) {
        pending.invalidatedAt = now;
        void invalidateTarget(pending.queryKey);
        return;
      }
      pending.timer = setTimeout(() => {
        pending.timer = undefined;
        pending.invalidatedAt = Date.now();
        void invalidateTarget(pending.queryKey);
      }, waitMs);
    },
    [flushOrdinary, invalidateTarget],
  );

  const reconcileCriticalQueries = useCallback(() => {
    const critical = (query: Query) =>
      query.meta?.workspaceLiveEnabled === true &&
      query.meta.workspaceLiveCritical === true &&
      (query.state.status !== "error" || query.meta.workspaceLiveRecoverErrors !== false);
    for (const queryKey of [workspaceQueryKeys.root(workspace), accountQueryKeys.root()]) {
      void queryClient.invalidateQueries({
        queryKey,
        refetchType: "active",
        predicate: critical,
      });
    }
  }, [queryClient, workspace]);

  const onEvent = useCallback(
    (frame: { id: string; event: string; data: string }) => {
      if (frame.id) resumable.current = true;
      if (frame.event === "reset") {
        reconcileCriticalQueries();
        return;
      }
      if (frame.event !== "change") return;
      let event: Schemas["ChangeEvent"];
      try {
        event = JSON.parse(frame.data) as Schemas["ChangeEvent"];
      } catch {
        setContractInvalid(true);
        return;
      }
      setContractInvalid(false);
      for (const change of event.changes) {
        for (const target of workspaceInvalidationTargets(workspace, change)) enqueue(target);
      }
    },
    [enqueue, reconcileCriticalQueries, workspace],
  );

  const onOpen = useCallback(() => {
    if (resumable.current) return;
    reconcileCriticalQueries();
  }, [reconcileCriticalQueries]);

  useEffect(() => {
    resumable.current = false;
  }, [streamUrl, visible]);

  const streamStatus = useEventStream(streamUrl, { enabled: visible, onEvent, onOpen });

  useEffect(() => {
    if (!visible) return;
    const timer = setInterval(reconcileCriticalQueries, RECOVERY_INTERVAL_MS);
    return () => clearInterval(timer);
  }, [reconcileCriticalQueries, visible]);

  useEffect(() => {
    const ordinary = ordinaryTargets.current;
    const expensive = expensiveTargets.current;
    return () => {
      if (ordinaryTimer.current !== undefined) clearTimeout(ordinaryTimer.current);
      for (const target of expensive.values()) {
        if (target.timer !== undefined) clearTimeout(target.timer);
      }
      ordinary.clear();
      expensive.clear();
    };
  }, []);

  const value = useMemo<WorkspaceLiveUpdatesContextValue>(
    () => ({ status: contractInvalid ? "error" : streamStatus }),
    [contractInvalid, streamStatus],
  );

  return (
    <WorkspaceLiveUpdatesContext.Provider value={value}>
      {children}
    </WorkspaceLiveUpdatesContext.Provider>
  );
}

function subscribeToVisibility(onChange: () => void): () => void {
  return focusManager.subscribe(onChange);
}

function isVisible(): boolean {
  return focusManager.isFocused();
}

function alwaysVisible(): boolean {
  return true;
}
