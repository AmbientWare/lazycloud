---
name: lazycloud-video
description: Create, edit, score or review an ad or video, including animated stories, product demos, tutorials and short films. Caption writing and publishing are separate tasks.
---

# Video production

The output is a finished film a first-time viewer follows without the brief, plus the project that rebuilds it. Let the subject decide the style, length and sound. For a revision, start from the selected cut and keep what works.

- **One change on screen.** Know the viewer's starting point, the action that changes it and the image that proves it. An ad shows a need the viewer recognizes, the product resolving it and one next step.
- **True to the product.** Check claims, commands and screens against the current docs and rendered app, and use the assets in `marketing/brand/`. Say which shots are a real run and which are illustration. No private data in the picture.
- **Hardest shot first.** Test it cheaply, then watch a rough cut at speed before spending time on a render. Cut what repeats a point.
- **Editable source.** Blender scenes and Python for 3D, real screen captures for interfaces, editable graphics for type. One source of timing drives animation, cuts, titles and audio. Render in short ranges, so a fix rebuilds only its part.
- **Continuity.** Objects keep their identity, light and direction across cuts, and a result follows the action that caused it. Text stays anchored, steady and up long enough to read at delivery size.
- **Sound.** Impacts land on visible contact, and speech has room. Use only cleared or original audio, with separate stems. Respect a silent brief.

## Before handing it over

- Watch the export itself, whole, once muted and once with sound at normal speed. Then check cuts, fast motion, contact and text changes frame by frame. After a repair, recheck the whole film.
- Check streams, frame count, duration and audio layout with FFprobe, decode the whole file with FFmpeg, and measure loudness and true peak. A clean decode says nothing about how it plays.
- Name any check you could not do.

Deliver the playable master with its project, inputs, rights and rebuild steps. Keep review material private. Paid services, publishing and ad spend each need the user's go-ahead.
