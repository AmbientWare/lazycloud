---
name: lazycloud-video
description: Create, edit, score or review an ad or video, including animated stories, product demos, tutorials and short films. Use for the creative brief, shots, motion, sound, rendering and private delivery. Caption writing and publishing are separate tasks.
---

# Video production

Build an editable film around what the viewer should see, understand or feel.
Let the subject determine the visual style, cast, setting, duration and sound.
For a revision, start with the selected cut and preserve what already works.

## What changes on screen?

Write the viewer's starting point, the action that changes it and the image
that proves it changed. For an ad, show a recognizable need, let the product
resolve it and give one next step. For a tutorial, show the starting state,
the actual interaction and how to recognize success. A story can end on a
reaction. Check that the ending makes sense from the opening alone.

Use the brief and available footage to choose the channel, framing, runtime
and sound requirements. Check factual claims, commands and screen states
against current sources. Separate a real run from an illustration. For
LazyCloud, use the current docs, rendered app and assets in `marketing/brand/`.
Keep private data out of the picture.

## Find the shot before spending time on the render

Give each shot a purpose. Record its incoming state, visible action, outgoing
state and sound cue on one timeline. Choose a point of view that reveals the
action. If the viewer has to guess where something went, show the handoff.
Decide where a close view needs a wider shot to establish the space.

Test the hardest moment first at low cost. Check the frames before, during
and after it, then watch a rough cut at speed. Use representative lighting,
type and sound early enough to judge the result. Change the staging or
timing while the edit is cheap. Cut material that repeats a point.

## Keep the source editable

Use local Blender scenes and Python for repeatable 3D action. Use real
screen captures for interfaces when available, editable graphics for precise
type and diagrams, or source footage for live action. Combine them when the
story calls for it. Keep one source of timing for animation, titles, cuts
and audio. Derive frame and sample positions from the same events.

- For 3D, block the set and camera at a consistent scale. Establish weight,
  sight lines and contact points before polishing surfaces. Animate the
  approach, contact, transfer and release. Check both geometry and camera
  view for collisions, slipping, occlusion and reflections. Sample between
  frames where motion is fast. Give moving objects persistent identities
  across cuts. A result must follow the action that produced it.
- Anchor text to the surface it belongs to. Use the scene camera, tracked
  perspective or a screen recording. Keep baselines steady, check spelling
  and judge reading time after the last word appears at delivery size.
- Match motion, light and spatial direction across cuts. Show elapsed time
  through a change the viewer can track. Fix a continuity error in the
  scene or edit before adding a transition.
- Render in shots or short reels. Rebuild only the affected ranges with
  enough frames on each side for transitions. Check the joins against the
  previous cut. Keep sources, frame ranges, render settings and dependencies
  together so another editor can rebuild the result.

## Sound carries the action

Build the mix around the sounds that explain what happened. Align impacts
with visible contact and allow for the distance of the source. Carry room
tone across cuts. Leave space for speech, pauses and changes of pace.
Use cleared recordings or original work with documented rights. Keep
separate stems for dialogue, effects, ambience and music as applicable.
Compare mix revisions at matched loudness. Respect a silent brief.

## Review the actual export and iterate

Watch the whole cut muted at the intended viewing size and again with
sound at normal speed. Check what a first-time viewer can infer without
the brief. Inspect cuts, fast motion, contact and text changes frame by
frame. For detailed animation, review every frame in sequence on numbered
sheets and enlarge suspect ranges. Check for missing, early or repeated
actions. Recheck the whole film after repairs, including unaffected shots.

Use FFprobe for stream details, frame count, duration and audio layout.
Decode the entire file with FFmpeg. Measure loudness and true peak for
sound mixes and compare key cues with the decoded picture. Record what
was seen, heard and measured separately. Name any unavailable checks.
A successful decode alone says nothing about how the film plays.

## Private handoff

Deliver the playable master directly as soon as it is ready. A short
excerpt can help with a specific revision. Keep the editable project,
necessary inputs, rights, mix and rebuild instructions with the master.
Verify that it opens without earlier drafts before retiring superseded
exports. Keep review material private. Paid services, publishing and ad
spend each need authorization for the requested action.
