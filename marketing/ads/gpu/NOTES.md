# gpu: "Need a GPU for 1 day / 1 hour / 1 minute / 40 seconds?"
`out.mp4`: 15.0 s, 1920x1080, 30 fps, H.264 yuv420p + AAC. Toolchain: HyperFrames. Source: `index.html`.
Idea: whatever the length, you pay per second while it runs. The amount in the hook's chip rolls through
1 day, 1 hour, 1 minute and lands on 40 seconds; one decorator line asks for the GPU, one `lazycloud run`
starts it, a clock runs 00:00 to 00:40 and stops dead, and its 40 ticks become the end card. The chip, the
clock, the 40-tick meter and the 40 end-card ticks agree. No price, no claim that exactly 40 seconds are billed.
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/gpu`. Music: `assets/music/bed.mp3`.
## Beats
| Beat | Start | End | s | On screen |
|---|---|---|---|---|
| Hook, amount rolls at 0.4, 0.92, 1.44 (0.12 s each, 0.4 s still between) | 0.0 | 2.2 | 2.2 | Need a GPU for [1 day, 1 hour, 1 minute, 40 seconds]? |
| Chip opens as a window (band, then frame) | 2.2 | 2.9 | 0.7 | LazyCloud lockup, editor, terminal |
| Decorator typed 3.2-4.25, command 4.85-5.6 | 2.9 | 5.8 | 2.9 | `@app.function(gpu=GpuType.L4)`, `lazycloud run search:embed`, One line asks for it. |
| Whip to the clock, kick enters at 6.25 | 5.8 | 6.25 | 0.45 | |
| Hero: clock and meter run | 6.25 | 9.15 | 2.9 | 00:00 to 00:40, It starts when you call. |
| Stop, `done`, second line at 10.1 | 9.15 | 11.45 | 2.3 | It stops when it's done. You pay per second while it runs. |
| Ticks flood to cyan, end card | 11.45 | 15.0 | 3.55 | LazyCloud, GPUs by the second., lazycloud.dev (from 12.9) |
Features: FractalNoise shader (registry `fractal-noise`), slot-roll chip, chip-as-window open, two-screen whip, tick flood, `data-motion-blur`; no grain.
## Sound plan (designed effects and one music file; no real-world sounds)
Effects are HyperFrames' bundled set (Pixabay Content License per its `CREDITS.md`). Level is relative to the end card.
| Time | On screen | Layer | Sound | Level |
|---|---|---|---|---|
| 0.0-15.0 | whole ad | music | "Deep Urban", Eugenio Mininni, Mixkit 623, Mixkit Stock Music Free License (`.tools/music/deep-urban.mp3`, the same file as video-shotcraft's `bgm-tech-house.mp3`), cut from 9.26 s | -7 dB before the kick |
| 0.4, 0.92, 1.44 / 1.5 | amount rolls / lands on 40 seconds | designed | `click-soft`, pitched up each time / `click` | small |
| 2.3 | chip opens as a window | designed | `whoosh-short` | small |
| 3.2, 4.85 | typing | designed | `typing` x2 | quietest |
| 5.7 / 5.9 | Enter / whip | designed | `key-press` / `whoosh` slowed | small |
| 6.25 | clock starts | music | the kick enters | -1.5 dB |
| 9.11-12.05 | clock stops | designed + music | `click`; pulse low-passed at 380 Hz | -3 to -5 dB |
| 12.0 / 12.9 | ticks flood to the end card / URL pill | designed + music | `impact-bass-1`, pulse full, faded from 13.9 / `click-soft` | 0 dB, the loud moment / small |
Ten events besides typing. Outside the recipe, kept because the owner approved it: the pulse plays quietly from frame 0.
Check, measured not heard: -15.1 LUFS, -2.0 dBTP. ears.sh, 2 s segments, dB: -19.8, -19.3, -19.8, -14.4 (kick),
-16.1, -17.8 (low-passed), -13.2 (end card), -20.2. All read `music`; none silent; `Speech` at 0.08 to 0.11 in two. This ad is the model, so no second table.
## Weak
- Nobody has listened to it. "40 seconds" holds 0.64 s before the window opens.
- The clock screen is drawn, not real UI. `search.py` and `search:embed` are example names; the command omits `uv run`.
