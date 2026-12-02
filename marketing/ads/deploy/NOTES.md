# deploy
Opening: off-white card, "Developing with agents is fast." slides in fast, "Shipping isn't." rises under it.
Device: a wire in 3D from the decorator in the editor to the terminal; the camera rides it.
Payoff: `lazycloud deploy api` resolves to `✓ live`, then "With LazyCloud, it is." stands on the terminal.
Way out: the camera pulls back to both windows and the paper wipes up over them.
Sound moment: a riser climbing through the deploy command into a low hit on `✓ live`, its tail under the turn line.
`out.mp4`: 14.08s, 1920x1080, 30fps, H.264 + AAC, -15.8 LUFS, peak -1.7 dB. Remotion (video-shotcraft), source in this folder.
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/deploy`.
| Beat | Start | End | Secs | On screen |
|---|---|---|---|---|
| Hook | 0.0 | 2.5 | 2.5 | line 1 lands 0.3; "Shipping isn't." lands 1.2; marker on "isn't." 1.5; flood 2.2 |
| 1 Decorator | 2.5 | 5.3 | 2.8 | `api.py`; `@app.endpoint(` typed 2.9, one argument a line in bursts to 4.3, holds 1.0 |
| Flight | 5.3 | 5.8 | 0.5 | camera rides the wire |
| 2 Hero, no cut | 5.8 | 11.0 | 5.2 | command typed 5.9-6.5; `✓ live` 7.0 holds 0.8; "With LazyCloud, it is." lands 8.1, holds 1.9; pull-back 10.0 |
| End card | 11.0 | 14.1 | 3.1 | logo, "Ship as fast as you develop.", `lazycloud.dev`; landed 12.0, held 2.1 |

Features: shot card `terminal-3d` (inverse-pose camera, speed blur only in flight); the decorator as `docs/concepts/endpoints.mdx` spells it, one argument a line at 46px. Grain and vignette sit in the background layer, nothing on top.

## Sound plan (designed effects only; 8 events besides typing; no real-world sound, no music)
| Time | On screen | Sound | Level vs hit |
|---|---|---|---|
| 0.0 | line one slides in | `whoosh` | -5 dB |
| 1.0 | "Shipping isn't." lands | `click-soft` | -5 dB |
| 2.2 | flood into the stage | `whoosh`, pitched up | -6 dB |
| 2.9-4.3, 5.9-6.5 | decorator and command typed | `typing`, `key-press` per burst and Enter | quietest |
| 5.2 | camera move | `whoosh`, pitched down | -6 dB |
| 5.4-7.0 | command typed, deploying | `riser` | -3 dB |
| 7.0 | `✓ live` | `impact-bass-1`, slowed, tail to 10.8 | 0 |
| 11.0 | paper wipes up | `whoosh`, pitched up | -7 dB |
| 11.9 | URL lands | `click-soft` | -5 dB |
Bed: "drone_11.wav" by myluckyfeet, CC0, freesound.org/people/myluckyfeet/sounds/277369, very quiet throughout. Effects: HyperFrames media-use bundle, Pixabay Content License per its `CREDITS.md`.
| Check, dB per 2s | 0 | 2 | 4 | 6 | 8 | 10 | 12 |
|---|---|---|---|---|---|---|---|
| deploy | -25.7 | -26.4 | -22.6 | **-10.6** | -22.7 | -25.4 | -26.6 |
| agent-hyperframes | -29.9 | -26.9 | -27.1 | -31.4 | -22.2 | **-9.9** | -16.7 |
Loudest segment holds `✓ live` (7.0s), 16 dB above the typing; no silence over 0.5s; tags Whoosh, Sound effect, Computer keyboard, Rumble.
## Weak
- Nobody has heard it. The hit's tail is at a murmur by the end card, where the model ad's is still -17 dB.
- Same riser and bass hit as bumper and agent-hyperframes, as asked. The hero runs 5.2s; the ad is at the 14s floor.
