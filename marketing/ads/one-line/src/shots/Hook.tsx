import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, ramp } from '../lib/Polish';
import { C, LIGHT, MONO, SANS } from '../theme';
import { HOOK, SHOTS } from '../timeline';
import { Lockup } from './Brand';
import { PILE, World, pullFor, type Cam, type CardState } from './World';

const L = LIGHT;
const LEFT = 140;
export const HOOK_SCALE = 0.44;
export const HOOK_CAM: Cam = { x: PILE.x - (1405 - 960) / HOOK_SCALE, y: PILE.y - (640 - 540) / HOOK_SCALE, pull: pullFor(HOOK_SCALE), yaw: 0, tilt: 0 };

type Word = { text: string; start: number; mark?: boolean };
const H1: Word[] = [{ text: 'One', start: HOOK.line1 }, { text: 'function.', start: HOOK.line1 + 2 }];
const H2: Word[] = [{ text: 'Then', start: HOOK.line2 }, { text: 'all this.', start: HOOK.line2 + 3, mark: true }];

const Words: React.FC<{ words: Word[]; top: number }> = ({ words, top }) => {
  const frame = useCurrentFrame();
  return (
    <div style={{
      position: 'absolute', left: LEFT - 4, top, display: 'flex', alignItems: 'baseline', gap: '0.24em', whiteSpace: 'nowrap',
      fontFamily: SANS, fontSize: 104, fontWeight: 600, lineHeight: 1, letterSpacing: '-0.04em', color: L.ink,
    }}>
      {words.map((w, i) => {
        const p = ramp(frame, w.start, 9, EASE.out);
        const sweep = ramp(frame, w.start + 3, 9, EASE.snappy);
        return (
          <span key={i} style={{ position: 'relative', display: 'inline-block', opacity: Math.min(1, p * 2), transform: `translateY(${((1 - p) * 48).toFixed(2)}px)` }}>
            {w.mark && (
              <span style={{
                position: 'absolute', left: '-0.09em', right: '-0.09em', top: '0.02em', bottom: '-0.12em', background: C.cyan,
                transform: `scaleX(${sweep.toFixed(4)})`, transformOrigin: '0 50%',
              }} />
            )}
            <span style={{ position: 'relative' }}>{w.text}</span>
          </span>
        );
      })}
    </div>
  );
};

export const hookCards = (frame: number): CardState[] =>
  HOOK.slam.map((at, i) => {
    const drop = 1 - ramp(frame, at - 7, 7, EASE.exit);
    let press = 0;
    for (let j = i + 1; j < HOOK.slam.length; j++) {
      const u = (frame - HOOK.slam[j]) / 8;
      if (u > 0 && u < 1) press += Math.sin(u * Math.PI) * 26;
    }
    return { on: ramp(frame, at - 7, 3, EASE.linear), drop, press, tip: ramp(frame, HOOK.tip + (3 - i) * 2, SHOTS.hook.dur - HOOK.tip - 6, EASE.smooth), fly: 0, squash: 0 };
  });

export const Hook: React.FC = () => {
  const frame = useCurrentFrame();
  const t = ramp(frame, 0, SHOTS.hook.dur, EASE.linear);
  const cam: Cam = { ...HOOK_CAM, pull: HOOK_CAM.pull + 90 * (1 - t), yaw: 2.5 * (1 - t) };
  const chip = ramp(frame, 5, 9, EASE.out);
  return (
    <AbsoluteFill>
      <Stage look={L} keyLight={{ x: 0.3, y: 0.18 }} fill={null} breathe={0.6} grain={0.06} vignette={0.1}>
        <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 46% 56% at 86% 78%, ${alpha(C.cyan, 0.22)}, ${alpha(C.cyan, 0)} 70%)` }} />
      </Stage>
      <World cam={cam} dark={false} cards={hookCards(frame)} />

      <Lockup size={46} tone="light" style={{ position: 'absolute', left: LEFT, top: 78 }} />
      <Words words={H1} top={196} />
      <Words words={H2} top={326} />
      <div style={{
        position: 'absolute', left: LEFT, top: 486, padding: '24px 30px', borderRadius: 18, background: C.black, opacity: Math.min(1, chip * 2),
        transform: `translateY(${((1 - chip) * 24).toFixed(2)}px)`, boxShadow: `0 18px 40px ${alpha('#1a2226', 0.2)}`,
        fontFamily: MONO, fontWeight: 500, fontSize: 30, lineHeight: '46px', color: C.white, whiteSpace: 'pre',
      }}>
        <div><span style={{ color: '#8d999f' }}>def </span>summarize(amounts: list[float]) -&gt; Summary:</div>
        <div>    ...</div>
      </div>
    </AbsoluteFill>
  );
};
