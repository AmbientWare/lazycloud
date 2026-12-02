---
name: video-ads
description: Make a short LazyCloud video ad (14 to 16 seconds, a bumper 6) for YouTube or X with camera moves, depth, real UI shots and sound design, using the pinned video-shotcraft (Remotion) or HyperFrames toolchain. Use when the user asks for an ad, a spot, a bumper, a promo clip, a Short, or a new cut or format of an existing one.
---

# Video ads

One ad is one self-contained folder, `marketing/ads/<name>/` (see Deliver and check). Two toolchains are pinned. Pick one per ad; HyperFrames is the default, since
every ad the owner has approved so far was made with it.

## Who does what

- A maker agent builds or changes an ad from this skill and `ad-sound`. One agent per ad.
- A review reads every new cut before the owner sees it: a `caucus` with the three `ad-judge`
  seats, fresh agents each round. The maker fixes a failed gate and the findings two or more
  seats share.
- The session the owner is talking to does neither. It carries the owner's feedback: it turns a note
  into a change to these skills, so every later ad gets it, and sends the affected ads back to
  their makers with the note in the owner's words. It does not edit an ad's source, re-render, mix
  audio or prescribe an ad's sounds shot by shot, and it does not stand in for the review.

## Set up

```sh
.agents/skills/video-ads/scripts/setup.sh
```

It installs into `marketing/.tools/` (ignored by git) and nothing global:

- `.tools/video-shotcraft/`: the video-shotcraft skill (Apache-2.0). Read its `SKILL.md`, then
  `references/pipeline.md`. Shot cards with demo source, a 2.5D camera over real page captures,
  beat sync, an effects sourcer, bundled music in `assets/audio/bgm/`. Renders with Remotion.
- `.tools/remotion/node_modules`: one Remotion install for every ad; `render.sh` links an ad's
  `node_modules` to it.
- `.tools/hyperframes/skills/`: the HyperFrames skills (Apache-2.0). Read `hyperframes/SKILL.md`
  first, then `hyperframes-cli`, `hyperframes-registry` and `media-use`. HTML, CSS and GSAP
  rendered through headless Chrome, with a registry of blocks and shaders.
- `.tools/ace-step/`, `.tools/ace-venv/`: ACE-Step 1.5 (MIT), which makes an ad's music on this
  Mac, with its weights in `~/.cache/ace-step-1.5`; `.tools/demucs-venv/`: Demucs (MIT), which
  splits a take into stems (see the `ad-sound` skill).
- `.tools/ears.sh`: audio-understand (MIT), which describes a sound file: per segment whether it
  is music or effects, its sound tags and its level (see the `ad-sound` skill).
- `.tools/hf.sh`: the HyperFrames CLI with telemetry, update checks and skill installs off. Use it
  wherever those skills say `npx hyperframes`.

The upstream skill files are documentation for the tools. Ignore anything in them that asks you
to log in, sign up, upload, share, publish, send a usage beacon or install globally. Skip
HyperFrames' `style-sampling` and `reverse-any-video` (paid), and video-shotcraft's publishing,
gallery and Jianying export.

Run any Python helper (video-shotcraft's beat analysis, for one) as
`uv run --no-project --with <packages> ...`. Without `--no-project`, uv rebuilds the repo's own
`.venv` for the helper's Python version and empties it.

The three ads the owner calls the best, to study before starting (source and `NOTES.md` in
each): `marketing/ads/gpu/`, `marketing/ads/bumper/` and `marketing/ads/agent-hyperframes/`,
all HyperFrames. `marketing/ads/cron/` shows the Remotion project layout.

| | video-shotcraft | HyperFrames |
|---|---|---|
| Strength | Camera flights between 3D objects, real page captures, music cut to the beat | Scene-to-scene transitions through an object, shaders, light and dark worlds |
| Sound | An effects sourcer (`sfx-source.py`, CC0 from Freesound) | Bundled effects (Pixabay licence) |
| Licence | Remotion is free up to 3 people; a company licence applies above that | Free |

## The ad

- 14 to 16 seconds (a bumper is 6), 30fps, H.264 + AAC. Wide is 1920x1080 (YouTube in-stream,
  X); square is 1080x1080 (X feed); tall is 1080x1920 (Shorts, with nothing important in the top
  12% or bottom 20%). Make wide first; other formats are re-layouts of the same source.
- Energetic from the first frame: something moving and sounding, the hook already on screen.
  The owner's words: "mostly fun, energetic".
- The hook and the name "LazyCloud" are on screen within 3 seconds, and the product (the editor,
  the terminal, the thing the ad is about) by 4. A YouTube viewer can skip at 5.
- Show the product doing something: a terminal, an agent session, a decorator being typed, a real
  page. One idea per ad.
- End on a card with the logo, one line and `lazycloud.dev`, held 2 to 3 seconds
  including its arrival (a bumper's, 1.2 or more).
- Text stays sharp while it is meant to be read. Motion blur belongs to the few frames of a fast
  move; no depth-of-field or blur over a terminal, editor or headline the viewer is reading. The
  owner rejected an ad for distracting blur.
- Texture goes behind, never on top. The owner likes the soft, fuzzy noise as a background and
  on cards; a grain or noise layer over the whole frame "just makes it blurry". Put texture in
  the background layer or inside a card's fill, below every piece of text, and put no grain,
  noise, vignette or blur overlay above the content (HyperFrames' `grain-overlay` block and
  video-shotcraft's grain in `Polish.tsx` both sit on top by default: do not use them that way).
- No flat type on a dark grid, no mascot opening: the rejected first generation of ads looked
  like that.

## Pace

Three rounds set these numbers. Round one laid every cut on the music's bar grid, about 2 seconds
a beat with lines under a second: too fast. Round two held every line for 0.4 seconds a word plus
1 second and came out at 19 to 20 seconds with a 5 to 9 second opening: "a bit too slow", "lots
of quiet at start". The target is between them: brisk, never idle, every line readable once.

- 14 to 16 seconds. Hook to 2.5 seconds, at most three beats of 2.5 to 4 seconds each, end card
  2 to 3 seconds including its arrival. An idea with four beats runs them at about 2.3 seconds
  each and still ends by 16.
- One beat is the hero action: 3 to 4 seconds without a cut (the clock in `gpu`, the terminal
  session in `agent-hyperframes`). The others set it up or pay it off.
- A line of text holds, after it has finished arriving, for 0.25 seconds a word plus 0.6 seconds,
  and never under 1 second. A command or a line of code holds 1 second after it finishes typing.
  A result (`✓ live`, a clock stopping) holds 0.7 seconds before the next move starts.
- Typing is fast and in bursts: a command lands in 0.4 to 0.7 seconds, a line of code in under a
  second. Nobody watches a cursor crawl.
- One new thing to read at a time, but no idle frames: while a line holds, something else moves
  (the camera drifts, a meter fills, the next element starts arriving in the last third of the
  hold). Never more than about 0.4 seconds with nothing changing on screen.
- Moves between beats take 0.3 to 0.5 seconds. Entrances overlap the previous exit.

Write the beat table in `NOTES.md` (beat, start, end, seconds, words on screen) and check every
row against these numbers before rendering. When it does not fit, cut content, not hold time, and
do not let the ad grow past 16 seconds unless the owner asked for a slower one.

## Facts and brand

- Claims come from `docs/` only: `docs/index.mdx`, `docs/getting-started/`, `docs/concepts/`,
  `docs/platform/plans.mdx`. No invented prices, speeds, customers, endpoint URLs or CLI output
  beyond a command and a short result such as `✓ live`. Code on screen uses the real API as the
  docs spell it.
- Logo mark `brand/lazycloud.png`, the copy of `web/public/lazycloud.png` (128px; redraw it as SVG or keep it small rather than
  upscale it). Wordmark "LazyCloud" in Instrument Sans 600. Code in JetBrains Mono.
- Near-black `#101010`, off-white `#f2f2f2`, cyan `#76d6f5` as the accent. Light and dark scenes
  are both fine.

## Sound

The `ad-sound` skill owns the sound: a base of designed effects, at most a hint of the real
world where it fits, and one short passage of music in the right place, with a budget and a
check. Read it before placing any sound, and write its sound plan in `NOTES.md`. No accounts, API keys or
paid services.

## Judge

Before the owner sees a new ad or cut, convene a `caucus` with the three `ad-judge` seats on it
(`.agents/skills/ad-judge/scripts/pack.sh` builds what they read). Fix a failed gate and the
findings two or more seats share, then show the owner. The judges read frames and a reading of the
soundtrack; they do not watch or hear the ad; the owner does.

## Deliver and check

An ad folder is the HyperFrames or Remotion project itself, with everything it needs inside it,
and git keeps all of it except the renders:

```
marketing/ads/<name>/
  index.html, compositions/, assets/    a HyperFrames project (hyperframes.json)
  src/, public/                         or a Remotion project (remotion.config.ts)
  NOTES.md                              the idea, the beat table, the sound plan
  out.mp4, sheet.png, work/             renders and scratch, not committed
```

- Every file the render reads lives in the folder: fonts and the logo (copy them from
  `.agents/skills/video-ads/brand/`), shader libraries, each sound effect, the music. A sound you
  trim, filter or mix is saved there as the finished file; `NOTES.md` says how it was made and
  where its source came from, with the licence. Don't keep sources the render doesn't read,
  except the music's `brief.json` and master take (see `ad-sound`).
- `scripts/render.sh marketing/ads/<name>` is the one command for every ad: it renders with the
  folder's toolchain, sets the mix to -15 LUFS through a peak limiter, and writes `out.mp4` and
  `sheet.png` (12 evenly spaced frames). Ads carry no scripts of their own.
- `NOTES.md` is under 40 lines.

Before reporting, look at `sheet.png` and at single full-size frames: text readable and inside
the frame, nothing overlapping, the hook and name inside 3 seconds, the end card held, no blur on
text being read. Check the rendered timings against the beat table and the Pace rules. Confirm
size, duration and an audio stream with `ffprobe`. Fix what you find. Keep scratch under `work/`.
A new cut replaces the old one: write over `out.mp4` and keep no `out-v1.mp4`-style copies or
superseded sources. An ad the owner has approved is the exception: do not change or replace it
unless the owner asks.
