import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { PanelErrorBoundary } from ".";

function Bomb({ armed }: { armed: boolean }) {
  if (armed) throw new Error("schema drift broke this panel");
  return <div>panel content</div>;
}

describe("PanelErrorBoundary", () => {
  beforeEach(() => {
    vi.spyOn(console, "error").mockImplementation(() => {});
  });

  it("contains a throwing child to its own fallback while siblings keep rendering", () => {
    render(
      <div>
        <p>sibling panel</p>
        <PanelErrorBoundary title="Logs could not be displayed">
          <Bomb armed />
        </PanelErrorBoundary>
      </div>,
    );

    const fallback = screen.getByRole("alert");
    expect(fallback).toHaveTextContent("Logs could not be displayed");
    expect(fallback).toHaveTextContent("schema drift broke this panel");
    expect(screen.getByText("sibling panel")).toBeInTheDocument();
    expect(screen.queryByText("panel content")).not.toBeInTheDocument();
  });
});
