import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, ramp } from '../lib/Polish';
import { C, LIGHT, MONO, SANS } from '../theme';
import { HOOK } from '../timeline';
import { Lockup } from './Brand';

const L = LIGHT;
const LEFT = 150;
const SIZE = 116;
const TOP = [436, 604];
const line: React.CSSProperties = {
  position: 'absolute', left: LEFT, whiteSpace: 'nowrap', fontFamily: SANS, fontSize: SIZE, fontWeight: 600,
  lineHeight: 1, letterSpacing: '-0.045em', color: L.ink,
};
const FLOOD = { x: 700, y: 664 };

export const Hook: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const rule = ramp(frame, 0, 22, EASE.snappy);
  const drift = ramp(frame, 0, dur, EASE.linear);
  const x1 = -1700 * (1 - ramp(frame, HOOK.l1, 8, EASE.snappy));
  const under = ramp(frame, HOOK.l1 + 8, 8, EASE.snappy);
  const back = ramp(frame, HOOK.l2, 10, EASE.smooth);
  const mark = ramp(frame, HOOK.mark, 9, EASE.snappy);
  const flood = ramp(frame, HOOK.flood, dur - HOOK.flood - 1, EASE.exit);

  return (
    <AbsoluteFill>
      <Stage look={L} keyLight={{ x: 0.7, y: 0.1 }} fill={null} breathe={0.6} grain={0.06} vignette={0.1}>
        <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 46% 56% at 0% 100%, ${alpha(C.cyan, 0.2)}, ${alpha(C.cyan, 0)} 70%)` }} />
      </Stage>

      <div style={{
        position: 'absolute', right: 40, top: -150, fontFamily: MONO, fontSize: 1100, fontWeight: 700, lineHeight: 1,
        color: alpha(L.ink, 0.05), transform: `translateX(${(140 - 240 * drift).toFixed(2)}px) rotate(${(-6 + 10 * drift).toFixed(2)}deg)`,
      }}>@</div>

      <Lockup size={46} tone="light" style={{ position: 'absolute', left: LEFT, top: 84 }} />
      <div style={{ position: 'absolute', left: LEFT, top: 184, width: 1920 - LEFT * 2, height: 2, background: alpha(L.ink, 0.2), transform: `scaleX(${rule.toFixed(4)})`, transformOrigin: '0 50%' }} />

      <div style={{ position: 'absolute', inset: 0, transform: `scale(${(1 + 0.035 * drift).toFixed(5)})`, transformOrigin: `${LEFT}px 600px` }}>
        <div style={{ ...line, top: TOP[0], opacity: 1 - 0.55 * back, transform: `translateX(${x1.toFixed(1)}px)` }}>
          Developing with agents is{' '}
          <span style={{ position: 'relative', display: 'inline-block' }}>
            fast.
            <span style={{
              position: 'absolute', left: 0, right: '0.12em', bottom: '-0.1em', height: 9, borderRadius: 5, background: L.ink,
              transform: `scaleX(${under.toFixed(4)})`, transformOrigin: '0 50%',
            }} />
          </span>
        </div>
        <div style={{ ...line, top: TOP[1], display: 'flex', gap: '0.24em' }}>
          {['Shipping', 'isn’t.'].map((w, i) => {
            const p = ramp(frame, HOOK.l2 + i * 3, 8, EASE.out);
            return (
              <span key={i} style={{ position: 'relative', display: 'inline-block', opacity: Math.min(1, p * 2), transform: `translateY(${((1 - p) * 60).toFixed(2)}px)` }}>
                {i === 1 && <span style={{ position: 'absolute', left: '-0.08em', right: '-0.08em', top: '0.02em', bottom: '-0.12em', background: C.cyan, transform: `scaleX(${mark.toFixed(4)})`, transformOrigin: '0 50%' }} />}
                <span style={{ position: 'relative' }}>{w}</span>
              </span>
            );
          })}
        </div>
      </div>

      {flood > 0 && (
        <div style={{ position: 'absolute', inset: 0, background: C.cyan, clipPath: `circle(${(40 + flood * 1700).toFixed(1)}px at ${FLOOD.x}px ${FLOOD.y}px)` }} />
      )}
    </AbsoluteFill>
  );
};
