---
name: ad-judge
description: Judge a LazyCloud video ad before the owner sees it: build its evidence pack (timed frames, a reading of the soundtrack, the facts), check the hard gates, and score it on a rubric from three seats. Use when asked to judge, score, review, critique or rank an ad or spot, to pick the best of several cuts, or as the seats for a caucus on marketing content.
---

# Ad judge

Judges one ad in `marketing/ads/<name>/`, made with the `video-ads` skill. The rubric and the
three seats are adapted from creatify-ai/ad-creative-evaluator (MIT) and recalibrated on what
the owner of these ads has accepted and sent back.

## Evidence

```sh
.agents/skills/ad-judge/scripts/pack.sh marketing/ads/<name> [video]
```

writes `marketing/ads/<name>/work/judge/`:

- `facts.txt`: size, frame rate, duration, loudness, and how to read the sheets' time grid.
- `open.png`: the first 5 seconds, a frame every 0.25 seconds, one second a row.
- `full-N.png`: the whole ad, a frame every 0.5 seconds, two seconds a row.
- `ears.txt`: audio-understand's reading of the soundtrack in 2-second segments: music or
  effects, sound and genre tags, and level.
- `levels.txt`: the level every half second, which shows how the music and the big moment
  arrive: built into, or dropped in.
- `notes.md`: the ad's own notes: the idea, the beat table, the sound plan.

A judge reads all of it. A judge cannot watch motion or hear sound: pace is judged from how many
frames a thing stays on screen, and sound from `ears.txt`, `levels.txt` and the sound plan. That
is enough to catch a cold start, a hole, a wall of music or too many sounds. It is not enough to
tell whether the sound is pleasing or fits the mood: only the owner's ear does that, and a
verdict says so. Do not describe how something moves or sounds as if observed.

## Gates

Any one of these fails the ad whatever its score. Check them first and report each as pass or
fail with the frame time or line that shows it.

1. A claim, command, API call or number on screen that `docs/` does not support.
2. The hook, the name "LazyCloud" or the product on screen later than `video-ads` (The ad)
   allows.
3. Text that is blurred, clipped by the frame, overlapping other text, or too small to read at
   phone size while it is meant to be read; or a grain, noise or blur layer over the whole frame
   (in the source, a full-frame overlay above the content: texture belongs behind text).
4. Length outside the range in `video-ads` (The ad), unless the owner asked for or approved a
   longer one (`devbox`, `workloads`), or no audio stream.
5. No end card as `video-ads` (The ad) describes it, or one held shorter than it says.
6. Sound that fails the `ad-sound` skill's budget, recipe or Check, read from `ears.txt`,
   `levels.txt` and the sound plan in `notes.md`: a silent row, no single loud moment, a track
   at one level under the whole ad, speech or singing, too many sound events or real-world
   kinds, or music dropped in cold instead of grown from the murmur by its lift numbers.

## Rubric

Each dimension is 0 to 10. Anchor on 5 as "an ordinary ad for a developer tool" and 8 as "the
owner would run this as it is"; a 10 is rare.

| Dimension | Weight | The question |
|---|---|---|
| Hook | 1.5 | Do the first 3 seconds give a developer a reason not to skip: a question they have, a pain they know, something happening? |
| Clarity | 1.3 | After one viewing, could they say in a sentence what LazyCloud does for them? One idea, not three. |
| Proof | 1.2 | Is the product shown doing the thing, with code and commands a developer believes, rather than described? |
| Pace | 1.2 | Does every second earn the next? Nothing idle, nothing that leaves before it can be read once. |
| Fun | 1.0 | Is it energetic and enjoyable to watch, the mood the owner asked for, without being noise? |
| Craft | 1.0 | Composition, type, transitions, consistency with the brand and with the other ads. |
| End card | 1.0 | Does it land on the name, one line worth remembering and where to go? |
| Sound off | 0.8 | Does the whole message survive with the sound muted? |

Overall = sum of score × weight, divided by 9.0.

The gates and the findings decide, not the number. On the first test the owner's approved cut
of `workloads` scored 7.0 to 7.3 from the three seats and a cut of `stages` the owner had sent back
scored 6.6 to 6.8: half a point apart. What separated them was that `stages` failed gates 4 and 6
at every seat and `workloads` passed all six. So: an ad that fails a gate goes back. An ad that
passes goes to the owner once the findings two or more seats share are fixed. Use the score to
compare cuts of the same ad, where a move of half a point or more means something.

Calibrate against what the owner has said: `video-ads` records the ads they call the best and
what they sent back on picture and pace, `ad-sound` what they accepted and sent back on sound.

## Seats

Used alone, judge from all three in turn. As the seats of a `caucus`, one delegate takes each,
and all three get the evidence pack, the gates and the rubric.

- **Developer in the audience.** A Python developer who builds with coding agents, seeing this
  before a video they chose. Accountable for the hook, proof and clarity scores and for gate 1:
  reads `docs/` (`docs/index.mdx`, `docs/getting-started/`, the `docs/concepts/` page for the
  feature shown) and checks every claim, command and line of code on screen against it. Asks:
  would I skip at 5 seconds, do I believe this, is the code real, do I know what to do next.
- **Performance marketer.** Buys YouTube in-stream and X video ads for developer tools.
  Accountable for hook, end card, sound off and platform fit (gates 2, 4 and 5). Asks: what is on
  screen at the skip point, can the message be said in ten words, does it read muted in a feed,
  is there one thing to do at the end. Does not ask for urgency, discounts or social proof: this
  product has none to show, and inventing them is gate 1.
- **Editor.** Cuts short ads for a living. Accountable for pace, fun, craft and the sound gate
  (3 and 6). Works from the frame grid and the beat table: counts how long each line, command
  and result stays up, finds the idle stretches and the things that leave too soon, and reads
  `ears.txt` against the picture.

## Verdict

Under 250 words a seat:

```markdown
**Seat:** Editor   **Score:** 7.4/10   **Gates:** 5 pass, 1 fail (gate 3 at 6.5s)

| Hook | Clarity | Proof | Pace | Fun | Craft | End card | Sound off |
|---|---|---|---|---|---|---|---|
| 8 | 7 | 8 | 6 | 7 | 8 | 8 | 7 |

Findings, most important first: what, where (seconds), what would fix it.
Keep: what is working and should not change.
Not observed: what this seat could not judge from the evidence.
```

Give the score the rubric gives. An ad that fails a gate is reported as failing even when its
score is high.
