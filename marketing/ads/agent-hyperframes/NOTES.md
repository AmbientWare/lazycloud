# HyperFrames trial notes
Result: `out.mp4`, 14.0 s, 1920x1080, 30 fps, H.264 yuv420p + AAC. Source: `index.html`.
Render: `.agents/skills/video-ads/scripts/render.sh marketing/ads/agent-hyperframes`. JetBrains Mono is bundled.
## Skill features actually used
- Render contract, `check`, `snapshot`, `render`, `audio` (measuring where each sound peaks), `catalog`/`add`, `media-use resolve`.
- Registry: the `fractal-noise` WebGPU shader (dark cloud deck behind the terminal, pale one on the end card), `grain-overlay` (made finite) and the typing technique from `code-terminal-run` (rewritten for three commands in one window), both inlined in `index.html`.
- `data-motion-blur="on"` on the root: the camera moves and both zoom-throughs are blurred by the renderer.
- motion.md / launch.md: three worlds each entered through an object ("ship it?" block grows into the dark world, the `✓ live` pill grows into the cyan end card), camera punch-ins per command then a pull-back, eases by role, end card performed then held 2.2 s.

## Sound: designed effects only, as approved (no real-world sounds, no music)
Nine events besides typing; the big moment is the riser into the impact on the flood. Level is each clip's peak relative to the impact's.

| Time (s) | On screen | Layer | Sound | Source, licence | Level |
|---|---|---|---|---|---|
| 0 to 14 | whole ad | designed bed | `drone.mp3`, two overlapping clips | "drone_11.wav", myluckyfeet, Freesound 277369 (its HQ preview), CC0 | -7 dB |
| 0.98 | "ship it?" block lands | designed | `pop` at 0.9 speed | HyperFrames bundled set, Pixabay Content License | -5 dB |
| 2.4 | block grows into the dark world | designed | `whoosh-short` | bundled, Pixabay | -3 dB |
| 3.3, 5.15, 7.25 | three commands type | designed | `typing`, a different section each | bundled, Pixabay | -4 dB |
| 4.3 | `passed` | designed | `pop` | bundled, Pixabay | -5 dB |
| 6.45 | `done` | designed | `pop` at 1.1 speed | bundled, Pixabay | -5 dB |
| 8.45 | `live` pill | designed | `pop` at 0.8 speed | bundled, Pixabay | 0 dB |
| 8.9 | pull back | designed | `whoosh` at 0.8 speed | bundled, Pixabay | -8 dB |
| 9.1 to 10.5 | camera goes into the pill | designed build | `riser` (clip starts 7.0, audible from 9.1) | bundled, Pixabay | -2 dB |
| 10.47 | flood to cyan | designed hit | `impact-bass-1` | bundled, Pixabay | 0 dB |
| 11.52 | URL pill opens | designed | `click-soft` | bundled, Pixabay | -1 dB |

- The Pixabay licence for the bundled set rests on the media-use skill's `CREDITS.md`; it gives no per-file links.
- Check, measured not heard: -15.7 LUFS, -1.1 dBTP. `ears.sh` 2 s segments: 0-2 -29.9 dB Plop; 2-4 -26.9 Rumble, Sound effect; 4-6 -27.1 Plop, Computer keyboard, Typing; 6-8 -31.4 Plop, Computer keyboard, Typing; 8-10 -22.2 Plop, Sound effect; 10-12 -9.9 Music 0.20, Sound effect (the riser and hit); 12-14 -16.7 Sound effect, Rumble. Loudest segment is the flood, 17 dB over the typing; no silent segment, no speech.

## With another hour
- A real music bed (the owner's licensed track) cut to the three results, and listen to the mix: nobody has heard it.
- Split into scenes, use a registry shader transition at one seam, and add a real agent transcript above the commands instead of a bare shell.
- A vector logo: the 128 px PNG limits the end-card mark to 128 px.
