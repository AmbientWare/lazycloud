# one-line
Opening: files dropping into a 3D pile beside "One function. Then all this."
Device: the pile and the one decorator line it becomes.
Payoff: the pile flattens into `@app.function(...)`, its three arguments get labels, `lazycloud deploy reports` goes `✓ live`.
Way out: cut from the held result to the end card; a cyan rule lands and the lockup rises out of it.
Sound moment: the song, already murmuring under the hook, opens up on the beat the pile becomes the line.

`out.mp4`: 14.06s, 1920x1080, 30fps, H.264 + AAC, -14.8 LUFS, -1.3 dBTP. Render:
`.agents/skills/video-ads/scripts/render.sh marketing/ads/one-line`. Source: `src/`.
Features (video-shotcraft): one 3D world with an inverse-pose camera (terminal-3d card), card-stack landings, Look/Polish
stage light. Grain and vignette sit under all content. The camera holds the line at 0.56 scale and the deploy at 0.53, and
the labels are 96 px in world space ("memory" sits 70 px right of its argument so it clears "CPU").
## Beats (`src/timeline.ts`; collapse to deploy is one uncut shot, 8.4 s)
| beat | start | end | s | on screen |
|---|---|---|---|---|
| Hook | 0.0 | 2.8 | 2.8 | "One function." by 0.4, "Then all this." by 1.0; files land 0.4, 0.9, 1.4, 1.8 (paper on the first two); pile tips from 2.1 |
| Collapse | 2.8 | 5.0 | 2.2 | files flatten 2.8 to 4.1; decorator lands in three bursts 3.8 to 4.3, held 1.2 alone |
| Arguments | 5.0 | 8.3 | 3.3 | "packages + Python version", "CPU", "memory" light 5.5 to 6.1, held 2.2 |
| Deploy | 8.3 | 11.2 | 2.9 | command typed 8.8 to 9.5, `✓ live` at 10.0, held 1.2 |
| End card | 11.2 | 14.0 | 2.8 | lockup, "Say what your code needs. LazyCloud runs it.", lazycloud.dev by 11.8, held 2.2 |
## Sound plan (ad-sound recipe; 5 events besides typing; level is relative to the music's lift)
| s | on screen | layer | sound | source, licence | dB |
|---|---|---|---|---|---|
| 0-14 | whole ad | music | House 02, one stretch from 66.47 s: murmur (380 Hz low-pass) to 2.3, swell to 3.83, lift on the song's downbeat at 3.83, settles 5 dB from 6.5, fades from 12.5 | Lily J, Mixkit 744, Mixkit free licence | 0 |
| 0.4 | first file lands | real | paper drop, just over the murmur | Freesound 267482, LightDJ, CC0 | -19 |
| 0.9 | second file | real | paper drop, lower | Freesound 267481, LightDJ, CC0 | -20 |
| 5.5 | three labels light | designed | one click | HyperFrames `click`, Pixabay licence | -14 |
| 8.8-9.5 | command typed | designed | typing | HyperFrames `typing`, Pixabay | -18 |
| 10.0 | `✓ live` | designed | pop | HyperFrames `pop`, Pixabay | -12 |
Levels (LUFS per half second): murmur with the drops -21.5 to -21.0 over 0 to 1.0, murmur alone
-22.6 at 2.0 (no dip); swell -20.5 at 3.0, -14.9 at 3.5; lift -10.5 at 4.0 (a 4.4 dB step); settled about -15.3 from
8.0; fade from 12.5. ears.sh segments (dB): 0-2 -22.3, 2-4 -18.1, 4-6 -11.1, 6-8 -13.1, 8-10 -16.4, 10-12 -16.2, 12-14 -19.0, all read `Music` (model agent-hyperframes:
-29.9, -26.9, -27.1, -31.4, -22.2, -9.9, -16.7). Loudest is the lift; no silent segment; no Speech or Singing.
The riser and bass hit are gone: the swell is the build and the lift is the song's own.
## Weak
Nobody has heard it. Music now runs under the whole ad (murmur, lift, settled), so every segment reads `Music` and
the typing sits under it; file contents are texture; the lower third is empty under the labels.
