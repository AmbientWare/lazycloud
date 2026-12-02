# workloads: "One app. Every workload."

`out.mp4`: 16.5 s, 1920x1080, 30 fps, H.264 yuv420p + AAC. Source: `index.html` (HyperFrames).
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/workloads`. One file, `product.py`: four calls each turn part of it into a workload in one
shot with no cut (the hero, 9.2 s), then one `lazycloud deploy product` brings all four on.
| Beat | Start | End | s | On screen |
|---|---|---|---|---|
| Hook | 0.0 | 2.4 | 2.4 | LazyCloud, `product.py`, "One app. Every workload." at frame 0; chip opens into the editor from 1.98 |
| API | 2.4 | 4.7 | 2.3 | `@app.endpoint(route="/count")` by 3.1; picture and "API" from 3.2 |
| GPU job | 4.7 | 7.0 | 2.3 | `@app.function(gpu=GpuType.L4)` by 5.4; picture and "GPU job" from 5.5 |
| Cron | 7.0 | 9.3 | 2.3 | `@app.function(cron="0 3 * * *")` by 7.7; picture and "Cron" from 7.8 |
| Agent sandbox | 9.3 | 11.6 | 2.3 | `app.sandbox(...)` by 10.0; picture and "Agent sandbox" from 10.1 |
| Deploy | 11.6 | 13.5 | 1.9 | four pictures in a row; command by 12.4; `✓ live` and chips at 12.6 |
| End card | 13.5 | 16.5 | 3.0 | pill floods cyan; logo, "Ship the whole product.", `lazycloud.dev` by 14.8 |

Features: registry `fractal-noise` behind the content, no grain layer over the frame; motion blur on moves;
`clip-path` world changes. Facts: a deploy starts every kind except sandboxes, so that chip reads "on demand".
## Sound (ad-sound recipe; measured, not heard: -15.3 LUFS, -1.3 dBTP).
| s | On screen | Layer | Sound | Level vs open music |
|---|---|---|---|---|
| 0-4.2 | hook | designed | quiet bed: `drone.mp3` ("drone_11.wav", myluckyfeet, CC0, Freesound 277369) | about -15 dB |
| 1.88 | chip opens into the editor | designed | `whoosh-short`, at half its earlier gain | -18 dB |
| 2.55, 4.85, 7.15, 9.45, 11.85 | each call and the command typed | designed | `typing` (not counted), under the pops | -15 dB |
| 3.35, 5.65, 7.95, 10.26 | each picture and name land | designed | `pop` x4, pitch 0.9 / 1.0 / 1.12 / 1.26, level rising | -11 dB |
| 2.4-11.0 | dark editor world | music | House 02 as a murmur: low-passed at 350 Hz, 12 dB under open | -12 dB |
| 11.0-12.6 | deploy command | music | swell: murmur rises, unfiltered track mixed in under it | -8 to -3 dB |
| 12.6 | `✓ live` | music | filter and level open where the track's hi-hats return | 0 |
| 13.5-16.5 | flood, end card | music | settles 7 dB (about 4 after the limiter), fades from 15.0 | -4 dB |
House 02, Lily J (Mixkit 744, Mixkit Stock Music Free License), 59.13 to 73.23 s, one continuous cut. Six events
besides typing. Effects are HyperFrames' bundled set (Pixabay Content License).
Check (`ears.sh analyze --seg 2`): 0-2 Rumble -24.4; 2-4 Music, Plop -18.8; 4-6 -17.6; 6-8 -17.8; 8-10 -16.9;
10-12 -15.1; 12-14 Music -10.2 (`✓ live`, the loudest); 14-16 -13.7; 16-16.5 -25.0. `agent-hyperframes`: -29.9,
-26.9, -27.1, -31.4, -22.2, -9.9, -16.7. Half-second steps into the lift: -15, -13, -10. None silent; no Speech.

## Caucus
Developer 7.2, Marketer 7.4, Editor 7.3; all gates pass. Applied from it: the swell, the settle, the quieter
whoosh and typing, the level.
Weak: nobody has heard it. After the limiter the murmur sits about 7 dB under the open music, not 12.
