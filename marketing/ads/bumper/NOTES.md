# Bumper: one command (cut 3)
`out.mp4`: 6.0 s, 1920x1080, 30 fps, H.264 yuv420p + AAC. A YouTube bumper for people who have seen a longer LazyCloud ad.
The owner preferred the first cut's sound and pacing to the second's, so cut 3 is cut 1 plus "Now it can deploy it.".
## Idea
"Your agent wrote it." on off-white; the dark "wrote it." block grows into a dark cloud deck where `$ lazycloud deploy api` is typed and resolves to a `✓ live` pill; "Now it can deploy it." lands under it; the pill floods the frame cyan into the end card (logo, `lazycloud.dev`). The LazyCloud lockup is top-left from frame 0. "Ship as fast as you develop." is cut: the card holds 1.2 s.
## Beat table
| Beat | Start | End | Seconds | Words on screen |
|---|---|---|---|---|
| Hook (block wipes in by 0.3, grows from 0.76) | 0.00 | 1.20 | 1.20 | LazyCloud / Your agent wrote it. |
| Command typed | 1.25 | 2.30 | 1.05 | $ lazycloud deploy api |
| Result pops with a ring | 2.80 | 2.95 | 0.15 | ✓ live |
| Line arrives (settled 3.29), holds 0.89 | 2.95 | 4.18 | 1.23 | Now it can deploy it. |
| Flood through the pill | 4.18 | 4.54 | 0.36 | |
| End card (settled 4.80, held 1.20) | 4.50 | 6.00 | 1.50 | LazyCloud / lazycloud.dev |

Hook, typing and `✓ live` are at the first cut's times. The holds are under the skill's Pace rules, as a 6 s bumper has to be.
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/bumper`. Source: `index.html`, one timeline.
## Features used
- From `ads/agent-hyperframes`: fonts, logo, typing technique, block-to-world and pill-to-world transitions.
- Registry: `fractal-noise` shader (the grain overlay was removed at the owner's request). `data-motion-blur="on"` blurs only the two zoom-throughs.
- `check` (0 errors; lint wants sub-compositions, craft wants a 2 s closing hold), `snapshot`, `audio`.
## Sound plan (designed effects only; no music, no real-world sounds: the cut the owner approved)
All from HyperFrames' bundled set, Pixabay Content License per its `CREDITS.md` (no per-file links, so that rests on HeyGen's statement).

| Time | On screen | Layer | Sound | Level vs the hit |
|---|---|---|---|---|
| 1.25–2.3 | Command typed | designed | `typing.mp3` | about -18 dB, quietest |
| 0.7–2.9 | Build to live | designed | `riser.mp3`, its measured peak at 2.8 | about -8 dB |
| 2.74 | `✓ live` (big moment) | designed | `hit.mp3` = `impact-bass-1.mp3` with a cubic fade-out, 0.85x, tail to 4.3 | 0 dB |
| 4.2 | Flood | designed | `whoosh-short.mp3` | about -9 dB |
| 4.44 | End card lands | designed | `hit.mp3` at 0.75x, softer, tail to 5.9 | about -5 dB |

Four events besides typing. Mix measured, not heard: -14.1 LUFS integrated, -1.6 dBTP.
`ears.sh` segments: 0–2 s -30.0 dB (Crackle); 2–4 s -12.3 dB (Music 0.10, Sound effect); 4–6 s -16.7 dB (Whoosh 0.23, Music 0.12). The loudest segment holds the hit, 17.7 dB over the typing segment; no Speech; the weak `Music` tag is the tonal hit, there is no music.
## Weak
- Nobody has listened to it. Both hits are mostly sub-bass and may vanish on phone speakers; the first 0.7 s is silent, against ad-sound's half-second rule, as in the approved cut.
- "Now it can deploy it." holds 0.89 s settled, the end card 1.2 s.
- The logo mark is the 128 px PNG, small beside the wordmark; the end card has no line.
- The name is off screen for about 0.3 s during the flood.
