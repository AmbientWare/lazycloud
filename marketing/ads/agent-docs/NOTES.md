# agent-docs: "A cloud your agent already knows how to use"

`out.mp4`: 14.0 s, 1920x1080, 30 fps, H.264 yuv420p + AAC. Toolchain: HyperFrames. Source: `index.html`. Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/agent-docs`. Idea: an agent guesses flags on some other cloud and fails; LazyCloud lists every docs page in one file and its CLI needs no browser or prompt, so the agent deploys first time. Facts: `docs/getting-started/agents.mdx`, `quickstart.mdx`, `cli/overview.mdx`, the published llms.txt.
## Beats
| Beat | Start | End | Seconds | On screen |
|---|---|---|---|---|
| Hook, off-white | 0.0 | 2.2 | 2.2 | "Your agent is guessing." inks in by 0.4; `cloud deploy app.py` with three flags, errors at 0.45, 1.2, 1.9 |
| Caret opens the dark world | 2.2 | 2.5 | 0.3 | LazyCloud lockup |
| 1. Docs | 2.5 | 4.9 | 2.4 | "Every page, one file." landed 3.1, held 1.8; sheet `https://docs.lazycloud.dev/llms.txt`, real lines arriving one by one to 4.5 |
| 2. CLI, after a 0.4 s whip | 4.9 | 7.5 | 2.6 | "No browser. No prompt."; `lazycloud --json run quickstart:hello` typed 5.6 to 6.2, held 1.3; "one JSON document on stdout" 6.6; caret blinks to 7.5 |
| 3. Hero, after a 0.4 s camera drop, no cut | 7.5 | 11.0 | 3.5 | `quickstart.py`: decorator, `def hello`, `return` typed 8.0 to 8.85; `lazycloud deploy quickstart` 9.1 to 9.6; `✓ live` 10.0, held 1.0 |
| End card out of the pill | 11.0 | 14.0 | 3.0 | LazyCloud, "Built for agents to use.", `lazycloud.dev`; landed 11.95, held 2.05 |
Features: FractalNoise shader behind the content (registry); no grain layer over the frame, caret-as-curtain, whip, camera drop, pill-as-iris flood; motion blur on the moves only.
## Sound plan (ad-sound recipe: designed base, no real-world sounds, one continuous music stretch; 7 events besides typing)
| Time | On screen | Layer | Sound, source | Level vs big moment |
|---|---|---|---|---|
| 0.45, 1.2, 1.9 | each failed flag | designed | `error` blip at 1.0, 0.88, 0.78 speed (HyperFrames bundled) | about -10 dB |
| 2.14 | caret opens the dark world | designed | `whoosh-short` (bundled) | -12 dB |
| 2.95 | "Every page, one file." lands | designed | `pop` at 0.9 speed (bundled) | -16 dB |
| 5.2 | CLI beat lands | designed | `pop` (bundled) | -16 dB |
| 2.5 to 14.0 | dark world to the end | music | Deep Urban, Eugenio Mininni (Mixkit 623), 155.43 to 166.93 s, one stretch: murmur (350 Hz low-pass) to 8.5, swell to 10.0, the song's own lift on `✓ live`, settle to 0.34 from 11.0 to 12.0, fade from 12.5 | murmur about -9 dB, lift full |
| under typing | five typed lines | designed | `typing` (bundled) | quietest |
| 0 to 3.6 | hook bed | designed | `drone` ("drone_11.wav", myluckyfeet, CC0, Freesound 277369) | -18 dB |
Bundled effects: Pixabay Content License per HyperFrames' `CREDITS.md`. Music: Mixkit Stock Music Free License; `gpu` uses 9.26 to 24.26 s of the same track. No riser: the song's fill before the lift is the build. Whip, camera drop, JSON label and URL have no sound. Measured, not heard: -16.3 LUFS integrated, -2.3 dBFS peak. Half-second levels (`work/judge/levels.txt`): murmur about -19, 9.0 s -16.7, 9.5 s -12.2, lift at 10.0 s -10.2 (a 2.0 dB step) held to 11.0, settled at 12.0 s -15.5 (5.3 dB under the lift), fading from 12.5.
## Check (2 s segments, level and top tags)
| Seconds | agent-docs | gpu |
|---|---|---|
| 0-2 | -25.2 effects | -19.8 Music |
| 2-4 | -21.5 Music (murmur), Plop | -19.3 Coin, Music |
| 4-6 | -20.4 Music (murmur), Plop | -19.8 Music |
| 6-8 | -20.1 Music (murmur) | -14.4 Music (kick enters) |
| 8-10 | -16.0 Music (swell), Typing | -16.1 Music |
| 10-12 | -12.7 Music (lift on `✓ live`) | -17.8 Music |
| 12-14 | -21.1 Music (settled, fading) | -13.2 Music |
Loudest segment holds the lift; the music is a murmur from 2.5 s, as `gpu`'s is from 0; no silent segment; `Speech` at 0.05 or less.
## Weak
- Nobody has listened to it. Whether the murmur reads as the song and the fade ends on a phrase is unheard.
- "one JSON document on stdout" is a label, not output. The code omits the quickstart's imports and `print` line. llms.txt lines are truncated.
