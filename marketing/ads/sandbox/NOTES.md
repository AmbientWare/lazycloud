# sandbox: "Your agent wants to run code. Not on your laptop."
Opening: an agent's `rm -rf ~/projects` stopped in a laptop terminal. Device: a glass box in 3D that closes around a
terminal. Payoff: `8 passed in 0.12s` inside the sealed box. Way out: the idle box shrinks away and an outline square lands as
the mark. Sound moment: the box sealing as a heavy door closing and locking.
`out.mp4`: 15.13 s picture, 1920x1080, 30 fps, H.264 + AAC 48k. Remotion (video-shotcraft), source in this folder. Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/sandbox`.
Picture: camera grammar of shot cards `terminal-3d` and `basic-3d-scene`; real 4x capture of
`docs.lazycloud.dev/concepts/sandboxes`; grain and vignette behind all text; every label the viewer reads is 40 px or more. Facts: `docs/concepts/sandboxes.mdx`, `docs/index.mdx`.
## Beats (seconds)
| Beat | Start | End | On screen |
|---|---|---|---|
| Hook | 0.00 | 3.33 | "Your agent wants to run code."; `rm -rf ~/projects` typed 0.47 to 0.98; stopped 1.2; "Not on your laptop." by 1.9, held 1.1 |
| Declared | 3.33 | 5.60 | docs code at 48 px; `app.sandbox(` marked 3.6, `sandbox.create()` 4.0; held 1.3 |
| Hero (no cut) | 5.60 | 9.33 | box seals 6.13; `instance.run("pytest -q")` goes in; `$ pytest -q` typed to 7.3; `8 passed in 0.12s` 8.13, lit 1.5 |
| After | 9.33 | 11.73 | "Stops itself when idle." by 9.7, held 1.9; box shrinks away 10.93 to 11.47 |
| End card | 11.73 | 15.13 | logo, "Run your agent's code in a sandbox.", `lazycloud.dev`; settled 12.67, held 2.5 |
## Sound plan (7 events besides typing; levels relative to the seal)
| Time | On screen | Layer | Sound, source, licence | Level |
|---|---|---|---|---|
| 0.47, 6.87 | typing | designed | `typing`, HyperFrames set (Pixabay Content License); low-passed at 2.2 kHz in the box | quietest |
| 0.00 | hook arrives | designed | `whoosh-short`, HyperFrames | -14 dB |
| 1.17 | command stopped | designed | `error` (0.3 s of it), HyperFrames | -8 dB |
| 3.0 | push to the dark stage | designed | `whoosh`, HyperFrames | -12 dB |
| 6.13 | box seals | real | fridge door closing from inside, Freesound 442999 (qubodup), CC0 | 0, the big moment |
| 6.43 | box seals | real | door lock, Freesound 734641 (Vrymaa), CC0 | -10 dB |
| 8.13 | `8 passed in 0.12s` | designed | `click`, HyperFrames | -8 dB |
| 3.33 to 15.13 | dark stage to the end | music | "Hazy After Hours", Alejandro Magaña (Mixkit 132, Mixkit Stock Music Free License), one stretch from track 11.09 s: a murmur (band-passed 200 to 400 Hz, so the intro's pad carries and its bass hits do not thud) from 3.33 s; from 6.6 s the filter opens and the level swells over 1.4 s (up to 3.5 dB extra on the approach, handed back as the song's own lift lands); its first full bar lands on "passed" at 8.13 s; open, a 9 dB dip at 400 Hz takes out a mid tone that tags as Speech; settles 5 dB by 10.6 s; fades over the last 1.5 s | murmur 9 to 10 dB under the seal, about 12 dB under its open level; open peak 2.4 dB under the seal |
| 12.47 | URL | designed | `click-soft`, HyperFrames | -10 dB |
| whole ad | | bed | drone, Freesound 277369 (myluckyfeet), CC0, as `agent-hyperframes` uses it | very quiet |
## Check: -15.2 LUFS, -1.2 dBTP, measured, not heard
Half-second levels (LUFS): murmur -18.8 to -17.0 (3.5 to 5.0 s); seal -8.2 (6.0), -9.9 (6.5);
swell -15.9, -14.4 (7.0, 7.5); lift -13.2 (8.0), a 1.2 dB step, rising to an open peak of -10.6 (9.5), 2.4 dB under the
seal; settled -14.1 to -14.9 (11 to 13.5).
| ears.sh, 2 s, dB | 0 | 2 | 4 | 6 | 8 | 10 | 12 | 14 |
|---|---|---|---|---|---|---|---|---|
| sandbox | -20.6 Beep | -22.8 Whoosh | -19.5 Sound effect | -14.8 Music, Speech 0.08 | **-13.5 Music** | -16.5 Music | -17.1 Music | -24.8 |
## Weak
- Nobody has heard it. The murmur alone tags Music 0.45 (it tagged Throbbing, Heart murmur when low-passed only); judged from tags and meters.
- The stop tone tags as "Beep, Buzzer". The door seal (pre-roll from 5.7 s) overlaps the murmur. Speech 0.08 at 6 to 8 s (gpu shows 0.11). The music, seal, lock and typing each tag no Speech alone; it comes from them together.
- Hook line 2 holds 1.1 s; stop red (#ff6a5c) is off-palette; mark is the 128 px PNG.
