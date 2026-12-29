import { useNavigate } from "@tanstack/react-router";

import { RangeControl } from "@/components/shared/RangeControl";
import { METRIC_RANGES, type MetricRange } from "@/lib/queries/metric-range";

export function MetricRangeControl({ value }: { value: MetricRange }) {
  const navigate = useNavigate();
  return (
    <RangeControl
      ariaLabel="Metrics range"
      options={METRIC_RANGES}
      value={value}
      onChange={(range) => void navigate({ to: ".", search: { range }, replace: true })}
    />
  );
}
