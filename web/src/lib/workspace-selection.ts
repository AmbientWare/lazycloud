import { create } from "zustand";
import { persist } from "zustand/middleware";

type WorkspaceSelectionState = {
  lastWorkspaceName: string | null;
  rememberWorkspaceName: (workspaceName: string) => void;
  forgetWorkspaceName: (workspaceName: string) => void;
};

export const useWorkspaceSelection = create<WorkspaceSelectionState>()(
  persist(
    (set) => ({
      lastWorkspaceName: null,
      rememberWorkspaceName: (workspaceName) => {
        set({ lastWorkspaceName: workspaceName });
      },
      forgetWorkspaceName: (workspaceName) => {
        set((state) =>
          state.lastWorkspaceName === workspaceName ? { lastWorkspaceName: null } : state,
        );
      },
    }),
    {
      name: "lazycloud.selected-workspace",
    },
  ),
);
