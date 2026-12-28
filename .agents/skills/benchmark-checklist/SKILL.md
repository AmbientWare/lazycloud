---
name: benchmark-checklist
description: "Check a performance number before reporting or acting on it. Use when you run a benchmark or measure a speedup, a regression, a latency or a throughput."
---

# Benchmark checklist

First write the claim you expect to ship ("export is 30% faster at p50 on the 60k-row dataset") and the result that would change the decision. Then answer each question with evidence from a run. For a ballpark the user asked for, one run and questions 4 and 7 are enough; say it was one run.

1. **Why not double?** Name what limits the result, from a profile or counters, in a run you don't report. Check that the load generator isn't the limit.
2. **Was every side tuned?** Release builds, production settings, caches as production sees them, same versions and data. Don't pick a winner from a run where one side was on defaults.
3. **Is it possible?** Compare with disk, network and core limits, and with the share of time the changed piece took. A result past a limit measured something else.
4. **Did anything fail?** Count errors, timeouts and retries, and check the outputs are correct.
5. **Does it repeat?** At least 5 runs per side, alternating, on a quiet machine. Report the median and range. A gap smaller than the spread is no difference.
6. **Does it matter?** Give the effect on the path a user waits on, with realistic sizes and concurrency.
7. **Did the work happen?** Confirm it ran inside the timed region and its result was used.

Lead the report with the verdict: faster, slower, no measurable difference or inconclusive. Give the number, unit, run count, range and limiter. It is inconclusive when you can't name the limiter, a side was untuned, or questions 4 and 7 are open.

Adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the MIT license in [no-comments](../no-comments/LICENSE).
