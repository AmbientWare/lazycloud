# LazyCloud video playbook

A viewer should be able to say what changed and who benefited after one
muted viewing. Use one [audience](AUDIENCES.md), one task and one visible
result. Give the viewer a reason to care before showing the command.

## Choose the moment

| Story | What the viewer sees | What the viewer hears |
| --- | --- | --- |
| [The standing desk](../docs/examples/purchase-approvals.mdx) | An agent deploys an approvals app. Dana requests a desk, Sam approves it and the decision reaches Slack. | Warm keyboard chords leave space for the approval click. The next chord carries the confirmation. |
| [The transcript](../docs/examples/video-highlights.mdx) | The configured pipeline calls `transcribe.remote(video)`. A waveform becomes a transcript. | A soft electronic pulse supports the GPU action. The words appear quietly. |
| [Your agent wrote it](ads/bumper/NOTES.md) | The agent types `lazycloud deploy api`. A Live badge opens into the end card. | A short bass pattern pauses for Return. One accent marks Live. |

These examples describe the current creative direction. Older project notes
record the sound used in their own cuts. Start each new story with a blank
audio timeline.

Write down the hook, the action, the result and the next step. Check the
source example and record the revision and setup. Use fictional data.
Label illustrations in review and distinguish them from recorded runs.

The approvals app requires workspace access and a configured Slack webhook.
The video pipeline stages the input and extracts audio before the GPU call.
The bumper assumes a [signed-in agent](../docs/getting-started/agents.mdx)
and [one app in api.py](../docs/cli/overview.mdx#handler-references).
Use the caption to explain prerequisites that would crowd the picture.

## Make the action easy to follow

Use [Instrument Sans](brand/InstrumentSans.woff2) for headlines and
[JetBrains Mono](brand/JetBrainsMono.woff2) for code. Set ink `#0E1113` on
paper `#F4F4F2`. Use deep blue `#102630` for the work and sky `#78DAF9` for
the reveal. Keep the [mark](brand/lazycloud.png) legible at top left.
Finish with LazyCloud and `lazycloud.dev` on cyan.

| Beat | 14-second story | 6-second bumper |
| --- | --- | --- |
| A short opening line and a revealing second line | 0 to 2.5 s | 0 to 1.2 s |
| The request or code | 2.5 to 6 s | 1.2 to 2.4 s |
| The visible result | 6 to 12 s | 2.4 to 4.8 s |
| End card | 12 to 14 s | 4.8 to 6 s |

Adjust the timing for readability. Let one element carry a transition.
A highlighted word can expand into the terminal. The success badge can
fill the frame. Cut extra words before shrinking type. Compose square and
wide separately and keep the same action timing.

## Keep the sound simple

Give each ad a new score and new effects, including the clicks. The square
and wide versions of one story share a mix. Keep the energy in a single
groove from the opening beat. Let the rhythm come through on small speakers.

Choose the one action worth hearing. Pull the music back around it. If the
typing already sets the rhythm, leave space in the percussion. Avoid
competing leads, bouncy brass, toy-like plucks, a whoosh on every cut or
a chime on every word. Remove a distracting sound before adding another.

For an audio revision, match playback loudness on the unchanged picture.
Listen to the music and effects separately, then together at normal speed
and in mono. A busy mix can pass every meter check. Record which moments
you actually heard and whether you tested a physical phone.

## Deliver for review

- Check the story muted at phone size. Inspect the type, logo and transitions
  in each layout. Check that the main click or impact lands with its action.
- For social cuts, export 1080 by 1080 and 1920 by 1080 at 30 fps in MP4
  with H.264, yuv420p, faststart and 48 kHz stereo AAC. The reference mixes
  sit near -15 LUFS integrated. Check true peaks, full decoding, duration
  and sync. A filtered listening pass only approximates a phone speaker.
- Keep editable sources, timing notes, asset licenses, separate music and
  effects tracks and previous versions. Give reviewers private playback
  with one player audible at a time, plus X and LinkedIn drafts naming
  the attachment and a link to the relevant example.

## Rebuild an existing ad

For existing HyperFrames and Remotion projects, run
`marketing/scripts/setup.sh` from the repo root with Node and npm available.
With FFmpeg, ffprobe and bc installed, use the command in the project's
`NOTES.md`, for example `marketing/scripts/render.sh marketing/ads/stages`.
This rebuilds that historical cut and writes `out.mp4` and `sheet.png`
inside the project. Save any existing outputs you need first.

Extra arguments after the project path go to the renderer. On a machine
with a suitable GPU, try `--browser-gpu -w 4` for the HyperFrames stages ad.
Allow extra time for the original bumper's motion blur.
For a Remotion project that times out loading its fonts, try
`--timeout=120000` to allow two minutes for loading.
