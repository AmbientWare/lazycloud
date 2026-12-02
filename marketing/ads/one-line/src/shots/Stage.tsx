import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { EASE, ramp } from '../lib/Polish';
import { Dust, Stage } from '../lib/Look';
import { DARK } from '../theme';
import { STAGE } from '../timeline';
import { HOOK_CAM } from './Hook';
import { ARGS, CMD, DECORATOR, LINE, World, mixCam, pullFor, type Cam, type CardState, type EditorState, type TermState } from './World';

const L = DARK;
const POSES: Cam[] = [
  HOOK_CAM,
  { x: 0, y: 30, pull: pullFor(0.5), yaw: 4, tilt: 2 },
  { x: LINE.cx + 30, y: 0, pull: pullFor(0.56), yaw: 0, tilt: 1 },
  { x: 0, y: 290, pull: pullFor(0.53), yaw: -3, tilt: 2 },
];
const BUMP = [420, 0, 0];

const camAt = (f: number, dur: number): Cam => {
  let s = 0, pull = 0;
  STAGE.fly.forEach(([a, b], i) => {
    s += ramp(f, a, b - a, EASE.swift);
    const raw = Math.min(1, Math.max(0, (f - a) / (b - a)));
    pull += Math.sin(Math.PI * raw) * BUMP[i];
  });
  const i0 = Math.min(POSES.length - 2, Math.floor(s));
  const cam = mixCam(POSES[i0], POSES[i0 + 1], s - i0);
  const push = 30 * ramp(f, 30, 36, EASE.linear) + 30 * ramp(f, 80, 86, EASE.linear) + 24 * ramp(f, 179, dur - 179, EASE.linear);
  return { ...cam, pull: cam.pull + pull - push };
};

const CUT = [ARGS[0].a / DECORATOR.length, (ARGS[0].b + 2) / DECORATOR.length, 1];

export const StageShot: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const cam = camAt(frame, dur);

  const cards: CardState[] = STAGE.cardStart.map((st) => ({
    on: 1, drop: 0, press: 0, tip: 1,
    fly: ramp(frame, st, STAGE.cardDur, EASE.smooth),
    squash: ramp(frame, st, STAGE.cardDur * 0.7, EASE.swift),
  }));

  let line = 0;
  STAGE.burst.forEach((t, i) => { line += (CUT[i] - (i ? CUT[i - 1] : 0)) * ramp(frame, t, STAGE.burstDur, EASE.out); });
  const editor: EditorState = {
    open: ramp(frame, 6, 16, EASE.smooth),
    line,
    flash: ramp(frame, STAGE.burst[0] - 2, 4, EASE.out) * (1 - ramp(frame, STAGE.burst[2] + 4, 22, EASE.out)),
    dim: 0,
    lit: STAGE.arg.map((t) => ramp(frame, t, 8, EASE.out)),
    pill: STAGE.arg.map((t) => ramp(frame, t, 10, EASE.overshoot)),
  };

  let chars = 0;
  const cuts = [10, 17, CMD.length];
  STAGE.type.forEach(([t0, t1], i) => {
    const from = i ? cuts[i - 1] : 0;
    chars += Math.round((cuts[i] - from) * ramp(frame, t0, t1 - t0, EASE.linear));
  });
  const typing = STAGE.type.some(([t0, t1]) => frame >= t0 && frame <= t1);
  const term: TermState = {
    on: ramp(frame, STAGE.termIn, 12, EASE.out),
    chars,
    caret: typing || Math.floor(frame / 8) % 2 === 0,
    ran: frame >= STAGE.enter ? 1 : 0,
    done: frame >= STAGE.resolve ? ramp(frame, STAGE.resolve, 12, EASE.overshoot) : 0,
    spin: Math.floor((frame - STAGE.enter) * 0.75),
  };

  return (
    <AbsoluteFill style={{ background: L.bg[2] }}>
      <Stage look={L} keyLight={{ x: 0.4, y: -0.04 }} fill={{ x: 0.84, y: 1.0 }} horizon={0.5} intensity={1} breathe={0.4}>
        <Dust look={L} count={36} seed={11} drift={0.35} opacity={0.45} color="#9fdcf0" />
      </Stage>
      <World cam={cam} dark cards={cards} editor={editor} term={term} />
    </AbsoluteFill>
  );
};
