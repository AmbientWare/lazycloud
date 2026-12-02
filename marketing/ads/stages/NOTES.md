# stages: "Same file. Laptop to production." (fifth cut)
`out.mp4`: 14.0 s, 1920x1080, 30 fps, H.264 + AAC. Source `index.html`. Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/stages`.
Idea: the `reports.py` card sits at the same pixels for the whole film and nothing in it animates; the world behind it changes on each command's Enter. The file is `docs/index.mdx`'s cut down to be valid at 38 px: `summarize` returns `sum(amounts)` as a float (no `Summary` model), so the result is `50.5`. Texture is only behind the text (the FractalNoise skies); there is no grain layer over the frame.
## Beats
| Beat | Start | End | Seconds | Words on screen |
|---|---|---|---|---|
| Hook, paper | 0.0 | 1.8 | 1.8 | "Same file." + "Laptop to production." (held to 1.8); `uv run pytest` typed 0.6-1.05 |
| 1 laptop | 1.8 | 3.5 | 1.7 | "Develop locally."; Enter 1.95; "passed" at headline size 2.5, held 1.0; label and panel leave at 3.5 |
| 2 cloud (hero) | 3.5 | 7.5 | 4.0 | command in 3 bursts 3.5-4.3, Enter and iris 4.6; "Test in the cloud."; `50.5` at headline size 6.0, at the prompt 6.9 |
| 3 deploy | 7.5 | 10.8 | 3.3 | command 7.55-8.05, Enter and bars 8.6; "Deploy." 8.9; live + "ready" 9.4, held 1.4 |
| End card, cyan | 10.8 | 14.0 | 3.2 | "One file, every stage."; LazyCloud and lazycloud.dev; held 2.4 |
## Sound plan: 6 events besides typing, no real-world sounds (measured, not heard: -16.3 LUFS integrated, -1.3 dBTP)
| Time | On screen | Layer | Sound | Level against the open music |
|---|---|---|---|---|
| 0.0-9.6 | all three worlds | designed | `drone`, a very quiet bed in two overlapping takes | about -20 dB |
| 0.6, 3.5, 7.55 | each command typing | designed | `typing`, at three playback rates | about -17 dB, the quietest effect |
| 2.5 | "passed" | designed | `pop` | about -15 dB |
| 4.6 | iris into the cloud | designed | `whoosh`, starting 0.14 s before | about -14 dB |
| 6.0 | `50.5` | designed | `pop`, pitched up | about -15 dB |
| 8.6 | bars into deployed | designed | `whoosh-short`, starting 0.14 s before | about -14 dB |
| 4.6-8.0 | cloud world | music | "Tech House vibes" from 10.98 s, one continuous stretch, as a murmur low-passed at 380 Hz | about -12 dB |
| 8.0-9.4 | deploy typed and run | music | the same stretch swells: a 1.6 kHz band rises over the murmur | rising to about -3 dB |
| 9.4-14.0 | live, flood, end card | music | opens over 0.1 s on the downbeat where its groove enters (15.78 s); settles 5 dB from 10.4 to 11.2; fades over the last 1.5 s | full level at live, the loudest moment |
Sources: `typing`, `pop`, `whoosh`, `whoosh-short` bundled with HyperFrames' media-use skill (Pixabay Content License per its `CREDITS.md`); `drone` is "drone_11.wav" by myluckyfeet, Freesound 277369, CC0; music `tech-house-vibes.mp3`, Alejandro Magaña, Mixkit 130, Mixkit Stock Music Free License.
## Check (`ears.sh analyze --seg 2`), this ad beside agent-hyperframes
| Segment | stages | reads as | agent-hyperframes | reads as |
|---|---|---|---|---|
| 0-2 | -31.8 dB | sfx: Sound effect, Typing | -29.9 dB | sfx: Plop |
| 2-4 | -30.0 dB | sfx: Plop | -26.9 dB | sfx: Rumble, Sound effect |
| 4-6 | -24.4 dB | sfx: Heart murmur, Music 0.10 (murmur begins) | -27.1 dB | sfx: Plop, Typing |
| 6-8 | -19.7 dB | music 0.30 (murmur, pop) | -31.4 dB | sfx: Plop, Typing |
| 8-10 | -14.8 dB | music 0.44 (swell, opens at 9.4) | -22.2 dB | sfx |
| 10-12 | -13.8 dB | music 0.54 (open, then settling) | -9.9 dB | the impact |
| 12-14 | -18.8 dB | music 0.50 (settled, fading) | -16.7 dB | tail |
Half-second levels across the lift: 7.5 s -24, 8.0 -17, 8.5 -15, 9.0 -14, 9.5 -13, 10.0 -10, 10.5 -13, 11.0 -18 dB: no step over 7 dB, the peak half-second follows live, the end card sits 5 to 8 dB under it. No silent stretch over 0.5 s; Speech at most 0.03.
## Caucus (seats Developer, Marketer, Editor)
Round 1 (second cut): 6.8, 6.6, 6.6. Round 2 (third cut): 7.2, 6.7, 6.8. Round 3 (fourth cut): 7.4, 7.2, 7.0, gate 3 failed on a grain layer over the frame. This cut applies round 3's findings (grain removed, music swelled into the lift, typing from 0.6 s, `50.5` hold trimmed); not yet re-read.
## What is weak
- Nobody has heard it. The lift is now gentle (3 dB at the downbeat after a 1.4 s swell): it may not read as a moment. The murmur still tags partly as "Heart murmur". The right column is empty from 3.5 to 4.7 s while the cloud command types. Stage 1 is 1.7 s; no real CLI output. The mix is about 1.5 dB under -15 LUFS.
