---
name: ad-sound
description: Design the sound of a LazyCloud video ad: a base of designed effects, a hint of the real world where it fits, and one short passage of music in the right place. Use whenever an ad's sound is made, changed, reviewed or regenerated, and before placing any sound in an ad.
---

# Ad sound

The sound of an ad in `marketing/ads/` is three layers in fixed proportion. It took six rounds
to find, each round overcorrecting the one before, so this skill holds the balance still: a note
from the owner turns one dial below, it does not replace the recipe.

## The recipe

1. **Designed effects carry it.** Most of what is heard is clean, synthetic sound design: typing
   under typing, a soft whoosh across a move between scenes, a small pop or click when something
   lands, and one build into one hit. These are the sounds of the three ads the owner approved
   first (`gpu`, `bumper`, `agent-hyperframes`); they come from HyperFrames' bundled set
   (`typing`, `key-press`, `whoosh`, `whoosh-short`, `pop`, `click`, `click-soft`, `riser`,
   `impact-bass-1`) and it is right for ads to share them.
2. **A hint of the real world, where it makes sense.** At most one kind of real-world sound in
   an ad, two if both are plainly earned, and many ads have none. A kind may be heard twice
   (two paper drops), rarely three times. It is earned when the thing on
   screen does what the real thing does and a viewer would hear the likeness unprompted: the
   sandbox sealing is a vault door closing and locking, which the owner singled out as what
   they like. It replaces or sits under the designed sound for that one moment. A beat with no
   honest likeness keeps its designed sound.
3. **One track made for this ad, grown into, never dropped in.** Not a stock track at full
   level under the whole ad, and not a clip that starts cold at the payoff: the owner on a round
   that did that, "the music is feeling too abrupt and weirdly added, it doesn't seem to fit
   with the flow." `gpu` is the shape (its `NOTES.md` has the cut): the music is there from
   early in the ad as a quiet, low-passed murmur under the designed sounds, so the ear has its
   tempo and key before it matters; at the lift (the hero action starting, or the payoff) the
   filter opens and the level comes up on a downbeat, the passage the viewer notices, 2 to 6
   seconds long; then it settles under the end card and leaves on a phrase end or a fade. A
   bumper has none, and an ad whose big moment is a designed build and hit
   (`agent-hyperframes`) can go without.

## The budget

For a 14 to 16 second ad:

- Typing aside, 6 to 10 sound events in the whole ad. Count them in the sound plan.
- Not every cut, card and label gets a sound. Sound the moves and results that matter; let the
  rest pass. With the music playing, use fewer effects, not more.
- Never two effects on the same frame, except the build and hit of the big moment, which are
  made to go together and sit in different ranges (a rising high sound, a low hit).
- One loud moment. Small effects are felt more than heard: if a viewer would notice a whoosh, it
  is too loud. Typing is the quietest thing; the big moment and the music are the only things
  at full level.
- A whoosh starts a hair before its move and tails off after it. A build starts 1 to 2 seconds
  before the moment it serves, not on it.
- Repeats of one sample are varied in level or pitch, and a rapid run is thinned or replaced by
  one sound.
- No silent stretch over half a second; a very quiet bed under dark scenes fills the gaps. It
  should not be noticed either.

## What changes from ad to ad

The small designed sounds may repeat across ads: they are the same things happening. What an
ad has of its own is its music passage (a different track or section from the others), its real
hint if it has one, and the shape of its big moment. Not every ad ends on the same riser into
the same bass hit: the big moment can be the music arriving, a designed hit, or the one real
sound.

## Music

A new ad's music is made for it with ACE-Step 1.5 XL turbo, which runs on this Mac (`setup.sh`
installs it; the weights are shared under `~/.cache/ace-step-1.5`). Stock tracks sounded
"corporate" and "not modern and cool"; a track made at the ad's exact length and tempo, played
straight through, made the music the owner of a sister product liked. `scripts/compose.py` makes
takes from `<ad>/music/brief.json`.

- **Ask in production terms**: the genre, the instruments, the drums, bass and hook, the mix.
  Mood words alone get stock music. Modern and energetic, never lounge, elevator or corporate.
  Instrumental.
- **Write the shape into the structure**, one section a paragraph with its bars and what changes:
  sparse, filtered bars under the opening (the murmur), the full groove arriving on the hero
  beat (the lift), a thinner bar or a final hit under the end card. Set `bpm` so the ad's beats
  fall on bars, and `duration` to the ad's length.
- **Make it once.** Make another take only if one fails the brief: wrong length, a slow or
  muffled start, vocals, no hook, no lift where it was asked. The planner is not fully seeded,
  so the chosen take is the master: save it as `<ad>/music/<take>.flac` and commit it with
  `brief.json`. Everything after it is cut from the master.
- **Cut together.** Slide the picture so its moves and landings sit on the track's downbeats
  (find them in the master, then adjust the beat table), and if the take runs a beat or two off
  the asked tempo, `atempo` it to the picture. Where the track lacks a change the ad needs, make
  it in the edit with the `kit.py` tools: a low-pass for the murmur, a level ride for the lift, a
  swept filter for a break, a riser cut dead on a downbeat, an impact.
- **Lift the hook.** If the hook is buried, split the master with Demucs once
  (`marketing/.tools/demucs-venv/bin/python -m demucs -n htdemucs -o work/stems <master>`) and
  add its `other` stem back a few dB, saved as a second master beside the first.

A brief and the steps from it, for a 15-second ad whose hero beat starts at 7.7 s (four bars
of 128 BPM is 7.5 s, so the lift lands near a bar line):

```json
{
  "caption": "Modern minimal tech house. Tight punchy kick, crisp offbeat hats, a rolling sub bass, a short bright plucked synth hook, airy pads. Clean, wide, current club production. Instrumental, no vocals.",
  "structure": "[Intro - 4 bars, kick and hats filtered low, the pad and a hint of the hook]\n\n[Drop - 3 bars, full groove, the hook up front, the biggest moment]\n\n[Outro - 1 bar, the groove thins to the pad and one last hit]",
  "bpm": 128, "key": "A minor", "duration": 15
}
```

```sh
marketing/.tools/ace-venv/bin/python .agents/skills/ad-sound/scripts/compose.py marketing/ads/<name> 1 2
```

Keep `music/brief.json` and the chosen take (as `music/take-2.flac`) in the ad folder. Make the
murmur, lift and settle from it with `kit.py` in a scratch script under `work/`, save the result
where the render reads it, and write in `NOTES.md` how it was cut.

The murmur and lift have numbers, read off the half-second levels: under the murmur, about 12
dB below the open level, low-passed at 300 to 400 Hz so it is heard as the song rather than a
thud. Over the 1 to 2 seconds before the lift, swell it so the step at the lift itself is under
about 8 dB, and no half-second row in those 2 seconds jumps more than about 6 dB (a filter snapped
open in a tenth of a second read as a 15 dB jump). After the lift, settle 4 to 6 dB so the lift,
not the end card, is the loudest moment, and start the fade about 1.5 seconds before the end.

The approved ads cut their music from Mixkit stock tracks (Mixkit Stock Music Free License:
online ads, no attribution, no TV or radio); each ad's `NOTES.md` names its track. A new ad does
not use them.

## What was tried and sent back

So that a new note does not lead back to one of these:

- A full-length track under the whole ad, in any genre: hip-hop, house, funk, upbeat pop
  ("corporate", "not modern and cool").
- Sound design with a drone held for many seconds before anything happens ("lots of quiet at
  start"). The fix was pace, not more sound.
- A programmed percussion groove with kalimba phrases.
- A few seconds of music starting cold on the payoff ("too abrupt and weirdly added").
- Every ad given the same whoosh, pop, riser and bass hit and nothing of its own ("a lot of
  repetition").
- A real-world sound on every beat: paper, staplers, relays, wine glasses, a bike freewheel
  ("overdone", "the real world is supposed to actually relate"; one ad "has wayyyy too much
  going on").

## Tools

`scripts/compose.py` makes music takes (see Music). `scripts/kit.py` is a sound kit for a
scratch sound script: decode and write audio, swept filters and level rides for the edit, designed
sounds tuned to a note (whoosh, riser, downlifter, impact, bell, pluck, sub drop) in a synthetic
room, `place()` on the ad's clock, and the master. Run the scratch script with
`uv run --no-project --with numpy --with scipy python` and import the kit from
`.agents/skills/ad-sound/scripts`. A designed sound made in the track's key sits
in the music instead of on top of it; HyperFrames' bundled effects stay fine for typing, pops
and clicks.

## Sound plan

Before placing anything, write the plan in `NOTES.md` as a table and check it against the
budget: time, what happens on screen, layer (designed, real, music), the sound, its source and
licence, and its level relative to the big moment. If the table has more than ten rows besides
typing, cut rows.

## Check

Nobody making the ad can hear it. `.agents/skills/ad-judge/scripts/pack.sh <ad>` reads the mix
with audio-understand into `work/judge/ears.txt` and the half-second levels into `levels.txt`;
compare them with `gpu`, `bumper` or `agent-hyperframes` read the same way, and put both segment
tables in `NOTES.md`.

- The loudest segment holds the big moment or the music's arrival, and stands well above the
  typing passages (about 8 dB or more).
- The level steps up where the music opens and the segments before it are clearly quieter and
  read as effects or faint music. `Music` at one steady level in every segment means a track
  has crept under the whole ad; music appearing from nothing in one segment means it was
  dropped in.
- No silent segment; no `Speech` or `Singing` at 0.15 or more (faint readings come from dense
  mixes: approved `gpu` reads 0.11).
- About -15 LUFS overall, peaks under -1 dBTP after the AAC encode. `render.sh` sets the
  level; a mix that still peaks over after it needs its loudest sound brought down.
- Still heard on a phone speaker: `kit.loudness(file, phone=True)` high-passes at 400 Hz first;
  the big moment stays the loudest and the music does not vanish.

This catches the failures above. It does not show the ad sounds good; the report says nobody
has heard it.
