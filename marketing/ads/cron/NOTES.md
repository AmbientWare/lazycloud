# cron: "It's 3am. Your job ran." (fourth cut, ad-sound recipe)

`out.mp4`: 14.0s (420 frames), 1920x1080, 30fps, H.264 yuv420p bt709 + AAC 48k stereo, -15.5 LUFS, -1.3 dBTP. Toolchain: video-shotcraft (Remotion), source in this folder.
Idea: a bedside clock in a dark room turns to 03:00; one line of cron is typed into a decorator; on a rail of nightly runs one attempt fails and the task retries on its own; "Crons in one line of Python."
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/cron`.
## Beats
| Beat | Start | End | Seconds | Words on screen |
|---|---|---|---|---|
| Hook: clock flips to 03:00 at 0.2s, colon keeps blinking | 0.0 | 2.5 | 2.5 | "It's 3am." up by 0.7; "Your job ran." up by 1.4, holds 1.0s |
| Code: light editor card, slow push | 2.5 | 5.4 | 2.9 | `cron=` then `"0 3 * * *"` in two bursts, done at 3.7; marked 3.8; `# daily, 03:00 UTC` by 4.3, holds 1.1s |
| Runs (hero, no cut): Mon, Tue, Wed stand up, camera stops on Thu | 5.4 | 11.2 | 5.8 | "attempt 1 failed" 6.7 (1.1s); "queued · retry delay" 7.8 (0.9s); "running", attempt 2 of 4, 8.7, with the caption "Retried on its own. Nobody awake." up by 9.0; log line 9.1; "succeeded" 10.0, holds 1.2s |
| End card (straight cut) | 11.2 | 14.0 | 2.8 | LazyCloud, "Crons in one line of Python.", lazycloud.dev; all in by 11.8, holds 2.2s |
## Sound plan (8 events besides typing; levels relative to the music at its lift)
| Time | On screen | Layer | Sound | Source, licence | Level |
|---|---|---|---|---|---|
| 0.0-6.5 | dark room, code card | designed | very quiet drone bed, fading out under the murmur | Freesound 277369 (myluckyfeet), CC0 | about -16 dB |
| 0.2 | clock flips to 03:00 | real | relay clunk | Freesound 384701 (bassmosphere), CC0 | -20 dB |
| 2.4 | move to code card | designed | whoosh | HyperFrames set, Pixabay Content License | -18 dB |
| 3.0-3.7 | cron typed | designed | typing, two bursts | HyperFrames | -18 dB |
| 3.8 | line marked | designed | key-press | HyperFrames | -18 dB |
| 5.3 | move to rail | designed | whoosh-short, pitched down | HyperFrames | -18 dB |
| 6.3 | third night lands | designed | click-soft | HyperFrames | -18 dB |
| 6.7 | "attempt 1 failed" | designed | click, pitched down | HyperFrames | -17 dB |
| 8.7 | attempt 2 running | designed | pop | HyperFrames | -20 dB |
| 1.0-14.0 | hook to end card | music | Hazy After Hours (Alejandro Magaña, Mixkit 132), one stretch, 38.647-51.697s of the track, the groove with no break in it: a murmur (350 Hz low-pass, 12 dB under open) from 1.0; swell of level and filter 8.2-10.0; the phrase at 47.647s, where a hi-hat layer joins, lands on "succeeded" at 10.0; settled 8 dB (gain) from 10.3 to 10.8, before the end card; fading from 12.5 | Mixkit Stock Music Free License | murmur -11 dB, lift 0 dB, end card -4 dB |
## Check (`ears.sh analyze`, 2 s segments; cron beside gpu)
| Ad | 0-2 | 2-4 | 4-6 | 6-8 | 8-10 | 10-12 | 12-14 |
|---|---|---|---|---|---|---|---|
| cron | -27.4 Music (murmur), Sound effect | -20.5 Music, Computer keyboard, Typing | -20.5 Music, Throbbing, Whoosh | -21.5 Music, Coin (murmur) | -15.4 Music, Plop (swell) | -11.7 Music, Techno (lift) | -16.7 Music (settled, fading) |
| gpu | -19.8 Music | -19.3 Coin, Music | -19.8 Music | -14.4 Music (kick in) | -16.1 Music | -17.8 Music (low-passed) | -13.2 Music (opens) |
Passes: Music from the murmur at 1.0 on, effects tagged beside it; the loudest segment holds the lift; nothing under -50 dB for 0.5s; no Speech above 0.05. Half-second levels: murmur -17.6 to -21.1 from 2.0 to 8.0, swell -15.4 at 8.5, -10.1 at 9.0, -12.2 at 9.5, lift -7.9 at 10.0 (no half-second row before it rises more than 5.7 dB), end card -11.6 to -13.2 from 11.0 to 12.5, -20.0 at 13.5.
## Caucus
Round 1, on the third cut: 7.2, 7.3, 7.3, all six gates passed; its seven confirmed findings are fixed (attempt wording, valid code, time moved to the failure, caption with "running", no text blur, straight cut to the end card, sizes). Not re-judged since; the sound has been replaced.
Nobody has heard it. Picture: grain and vignette are below all content. Features: shot card `timeline-travel` in 3D with the `terminal-3d` camera; `Look.tsx` / `Polish.tsx`. Facts: `docs/concepts/schedules.mdx`, `timeouts-and-retries.mdx`, `tasks-and-logs.mdx`.
## Weak
- The Thursday card shows the traceback's last line and one print; "logs · live" is on screen for 0.4s before that print arrives. The run cards are a drawing, not the dashboard; `/tmp` and the OSError are example user code.
- Mon to Wed pass in 1.2s as texture and are not readable at phone size. The end card's first two frames show only the lockup. The song's own accent at 9.0 makes that row louder than 9.5; the lift in the song is a hi-hat layer joining, which is modest, so the swell carries most of it; the relay clunk stands in for a flip clock (no flip-clock sample was found). The logo is the 128px PNG at native size.
