# devbox: "Where do your agents run?"
Opening: the question on paper, four agent chips under it. Device: three pain cards dealt as a stack, then one terminal
on a dark 3D stage. Payoff: `lazycloud devbox box ssh` landing in `root@box:~#`, up behind both captions. Way out: the
terminal settles under the end card. Sound moment: the music, a murmur since the first pain card, opening as the shell lands.
`out.mp4`: 17.8 s (owner's choice to run slow), 1920x1080, 30fps, H.264 + AAC, -15.3 LUFS, -1.7 dBTP.
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/devbox`.
Shot cards: `title-demote-to-label`, `marker-underline-title`, `card-stack`, `terminal-3d`. Grain and vignette sit in the background layer, below all text.
## Beats
| Beat | Start | End | Sec | Words on screen |
|---|---|---|---|---|
| Hook | 0.0 | 2.5 | 2.5 | "Where do your agents run?" lands 0.8; chips 1.3 to 2.1; shrinks to a label |
| Pains 1 to 3 | 2.6 | 7.2 | 1.5 each | "Your own server?" `sudo apt upgrade`; "A tmux session?" `tmux attach`, `no sessions`; "A Mac mini each?"; each caption fades out in 0.1 s and is gone before the next one starts |
| Hero: ssh | 7.2 | 15.1 | 7.9 | `$ lazycloud devbox box ssh` typed 7.7 to 8.4; Enter 8.73; spinner `Connecting box · waking up`, then `· restoring disk` from 9.4; `root@box:~#` at 10.0, alone 1.3 s, up to the end |
| Captions | 11.3 | 15.4 | 2.0 each | "Your agents, off your computer." holds 1.6; "Its disk keeps your files." holds 1.6 |
| End card | 15.1 | 17.8 | 2.7 | LazyCloud, "Give your agents a place to run.", lazycloud.dev; settled 15.9 |
## Sound plan (9 events besides typing; no real-world sounds)
| Time | On screen | Layer | Sound, source | Level vs music |
|---|---|---|---|---|
| 0.0 | question rises | designed | `whoosh-short` | -14 dB |
| 1.3 | agent chips (one sound for the run) | designed | `pop`, pitched up | -16 dB |
| 2.8, 4.3, 5.9 | each pain card lands | designed | `pop`, pitch stepping down | -12 dB |
| 7.1 | paper to dark stage | designed | `whoosh-short`, pitched down | -13 dB |
| 7.7 to 8.4 | ssh command | designed | `typing` | -24 dB |
| 8.73; 10.0 | Enter; prompt appears | designed | `key-press`; `click-soft` | -20; -10 dB |
| 2.57 to 17.77 | pain cards to the end | music | "Coffee or Tea", Michael Ramir C. (Mixkit 1168), one stretch from 20.22 s in the track: murmur low-passed at 360 Hz, about 12 dB under open | -12 dB |
| 7.97 to 9.94 | ssh typed, Enter | music | swell: level and filter open over 2 s | -12 to -1 dB |
| 10.0 | prompt appears | music | the song's own lift (27.62 s in the track), filter open | 0 dB |
| 11.1 to 17.8 | both captions, end card | music | gain down 8 dB (heard 4 to 6 dB under the lift, the song grows louder there), fades from 16.3, linear in dB | -5 dB |
| all | gaps | designed | `drone`, very quiet, lower under the music | -30 dB |
Effects: HyperFrames' bundled set (Pixabay Content License per its `CREDITS.md`), `drone`
is Freesound 277369 by myluckyfeet, CC0. Music: Mixkit Stock Music Free License (online ads allowed).
Reading of `out.mp4` (2 s segments, dB; momentary LUFS per half second): 0-2 -25.8 Plop; 2-8 -21.5 to -18.1 Music, Plop
(murmur, -14.2 to -19.6); 8-10 -17.6 Music, keyboard (swell, -15.7 to -12.6); 10-12 -12.6 Music (lift, -8.9 to -11.5);
12-16 -18.3, -18.9 Music (settled, -13.4 to -18.1); 16-17.9 -24.3 Music (fading, -16.7 to -35.0).
## Facts
`docs/concepts/dev-machines.mdx`, `docs/getting-started/agents.mdx`: the agent runs in the cloud on a container whose disk
keeps its files. `root@box:~#` is a drawn prompt (docs: "a shell as root in /root"). Agent logos (MIT) are trademarks.
## Weak
Not listened to. The music runs 15.2 s, a murmur for 5.4 s of it; the open passage is 1.1 s before it settles.
