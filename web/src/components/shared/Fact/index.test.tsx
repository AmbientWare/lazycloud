import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";

import { Fact } from "./index";

it("wraps a label too long for its tile instead of cutting it off", () => {
  render(<Fact label="CPU containers at once" value="7 of 4,000" />);

  expect(screen.getByText("CPU containers at once")).not.toHaveClass("truncate");
});
