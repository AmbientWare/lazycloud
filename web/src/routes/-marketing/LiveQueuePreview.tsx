import { noise } from "./previewNoise";
import { usePreviewActivity, usePreviewClock } from "./usePreviewActivity";
import { MarketingCard } from "./MarketingPrimitives";

const CYCLE = 64;
const WINDOW = 31;
const STEP = 14;
const WIDTH = (WINDOW - 1) * STEP;
const CHART_HEIGHT = 168;
const TICK_MS = 450;
const START_TICK = 10;
const REDUCED_MOTION_TICK = 41;

const MAX_WORKERS = 8;
const TARGET_TASKS_PER_WORKER = 7;
const PROCESSED_PER_WORKER = 3;
const SCALE_EVALUATION_SAMPLES = 3;

type Sample = {
  depth: number;
  workers: number;
  targetWorkers: number;
  processing: number;
};

const EMPTY_SAMPLE: Sample = {
  depth: 0,
  workers: 0,
  targetWorkers: 0,
  processing: 0,
};

function burstAt(index: number, start: number, end: number, peak: number) {
  if (index < start || index > end) return 0;
  const progress = (index - start) / (end - start);
  const envelope = Math.sin(progress * Math.PI) * peak;
  return Math.max(0, Math.round(1 + envelope + (noise(index, peak) - 0.5) * 2));
}

function arrivalsAt(index: number) {
  return burstAt(index, 4, 18, 8) + burstAt(index, 32, 44, 5);
}

const SAMPLES: Sample[] = (() => {
  const samples: Sample[] = [];
  let depth = 0;
  let workers = 0;
  let targetWorkers = 0;
  let idleSamples = 0;

  for (let index = 0; index < CYCLE; index += 1) {
    const arrivals = arrivalsAt(index);
    const queuedBeforeProcessing = depth + arrivals;
    const processing = Math.min(queuedBeforeProcessing, workers * 2);
    const availableCapacity = workers * PROCESSED_PER_WORKER;
    const utilization = 0.78 + noise(index, 3) * 0.18;
    const completed = Math.min(
      queuedBeforeProcessing,
      Math.max(0, Math.round(availableCapacity * utilization)),
    );
    depth = queuedBeforeProcessing - completed;
    idleSamples = depth === 0 ? idleSamples + 1 : 0;

    if (index % SCALE_EVALUATION_SAMPLES === 0) {
      targetWorkers = Math.min(MAX_WORKERS, Math.ceil(depth / TARGET_TASKS_PER_WORKER));
    }
    if (workers < targetWorkers && index % 2 === 1) {
      workers += 1;
    } else if (
      workers > targetWorkers &&
      idleSamples >= 5 &&
      index % SCALE_EVALUATION_SAMPLES === 0
    ) {
      workers -= 1;
    }

    samples.push({ depth, workers, targetWorkers, processing });
  }
  return samples;
})();

const TASK_CEILING =
  Math.ceil(Math.max(...SAMPLES.flatMap((sample) => [sample.depth, sample.processing])) / 10) * 10;

function plotY(value: number, ceiling: number, height: number) {
  const top = 5;
  const bottom = height - 4;
  return bottom - (value / ceiling) * (bottom - top);
}

function tracePath(
  samples: Sample[],
  value: (sample: Sample) => number,
  ceiling: number,
  height: number,
) {
  return samples
    .map((sample, index) => {
      const command = index === 0 ? "M" : "L";
      return `${command}${index * STEP} ${plotY(value(sample), ceiling, height)}`;
    })
    .join(" ");
}

export function LiveQueuePreview() {
  const { active, previewRef, animationState } = usePreviewActivity();
  const visibleTick = usePreviewClock({
    active,
    tickMs: TICK_MS,
    initial: START_TICK,
    settled: REDUCED_MOTION_TICK,
  });
  const cycleTick = ((visibleTick % CYCLE) + CYCLE) % CYCLE;
  const current = SAMPLES[cycleTick] ?? EMPTY_SAMPLE;

  const windowSamples = Array.from({ length: WINDOW }, (_, index) => {
    const sampleIndex = cycleTick - WINDOW + 1 + index;
    return sampleIndex < 0 ? EMPTY_SAMPLE : (SAMPLES[sampleIndex] ?? EMPTY_SAMPLE);
  });

  const queuedPath = tracePath(windowSamples, (sample) => sample.depth, TASK_CEILING, CHART_HEIGHT);
  const processingPath = tracePath(
    windowSamples,
    (sample) => sample.processing,
    TASK_CEILING,
    CHART_HEIGHT,
  );
  const workersPath = tracePath(
    windowSamples,
    (sample) => sample.workers,
    MAX_WORKERS,
    CHART_HEIGHT,
  );

  return (
    <div
      className="flex min-h-0 flex-1 flex-col gap-3"
      data-animation-state={animationState}
      ref={previewRef}
    >
      <div className="queue-metrics">
        <QueueMetric
          label="Queued tasks"
          value={`${current.depth}`}
          detail="waiting"
          tone="warning"
        />
        <QueueMetric
          label="Processing"
          value={`${current.processing}`}
          detail="tasks running"
          tone="positive"
        />
        <QueueMetric
          label="Workers online"
          value={`${current.workers}`}
          detail={`target ${current.targetWorkers} · max ${MAX_WORKERS}`}
          tone="brand"
        />
      </div>

      <MarketingCard surface="inset" className="queue-chart">
        <div className="queue-chart-heading">
          <strong>Queue activity</strong>
          <span>tasks left · workers right · last 60 seconds</span>
        </div>
        <div className="queue-chart-canvas">
          <QueueAxis ceiling={TASK_CEILING} />
          <svg
            aria-label="Queued tasks, processing tasks, and online workers over the last 60 seconds"
            preserveAspectRatio="none"
            role="img"
            viewBox={`0 0 ${WIDTH} ${CHART_HEIGHT}`}
          >
            <ChartGrid ceiling={TASK_CEILING} height={CHART_HEIGHT} />
            <g className="queue-sample-shift" key={cycleTick}>
              <path className="queue-queued-line" d={queuedPath} />
              <path className="queue-processing-line" d={processingPath} />
              <path className="queue-workers-line" d={workersPath} />
            </g>
          </svg>
          <QueueAxis ceiling={MAX_WORKERS} workers />
        </div>
        <div className="queue-time-axis" aria-hidden="true">
          <span>60s ago</span>
          <span>30s</span>
          <span>now</span>
        </div>
      </MarketingCard>
    </div>
  );
}

function QueueMetric({
  label,
  value,
  detail,
  tone,
}: {
  label: string;
  value: string;
  detail: string;
  tone: "brand" | "positive" | "warning";
}) {
  return (
    <MarketingCard surface="raised" className={`queue-metric is-${tone}`}>
      <span className="queue-metric-label">
        <i aria-hidden="true" /> {label}
      </span>
      <strong>{value}</strong>
      <small>{detail}</small>
    </MarketingCard>
  );
}

function QueueAxis({ ceiling, workers = false }: { ceiling: number; workers?: boolean }) {
  return (
    <span className={`queue-y-axis ${workers ? "is-workers" : ""}`} aria-hidden="true">
      <span>{ceiling}</span>
      <span>{ceiling / 2}</span>
      <span>0</span>
    </span>
  );
}

function ChartGrid({ ceiling, height }: { ceiling: number; height: number }) {
  return [ceiling, ceiling / 2, 0].map((value) => {
    const y = plotY(value, ceiling, height);
    return <line className="queue-grid-line" key={value} x1={0} x2={WIDTH} y1={y} y2={y} />;
  });
}
