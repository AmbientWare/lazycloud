import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, ramp } from '../lib/Polish';
import { C, LIGHT, MONO, SANS } from '../theme';
import { OUTRO } from '../timeline';
import { Mark } from './Brand';

const L = LIGHT;
const WORDS = ['Ship', 'as', 'fast', 'as', 'you', 'develop.'];

export const Outro: React.FC<{ dur: number }> = ({ dur }) => {
  const f = useCurrentFrame();
  const wipe = ramp(f, 0, OUTRO.wipe, EASE.snappy);
  const draw = ramp(f, OUTRO.mark, 16, EASE.smooth);
  const word = ramp(f, OUTRO.word, 8, EASE.out);
  const under = ramp(f, OUTRO.under, 9, EASE.snappy);
  const url = ramp(f, OUTRO.url, 9, EASE.out);
  const push = 1 + 0.03 * ramp(f, 0, dur, EASE.linear);
  return (
    <AbsoluteFill style={{ clipPath: `inset(${((1 - wipe) * 100).toFixed(3)}% 0 0 0)` }}>
      <Stage look={L} keyLight={{ x: 0.5, y: 0.1 }} fill={null} breathe={0.5} grain={0.06} vignette={0.1}>
        <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 60% 46% at 50% 108%, ${alpha(C.cyan, 0.26)}, ${alpha(C.cyan, 0)} 70%)` }} />
      </Stage>
      <div style={{ position: 'absolute', inset: 0, transform: `scale(${push.toFixed(5)}) translateY(${((1 - wipe) * 120).toFixed(2)}px)`, transformOrigin: '960px 520px' }}>
        <div style={{ position: 'absolute', left: 0, right: 0, top: 214, display: 'flex', justifyContent: 'center', alignItems: 'center', gap: 26 }}>
          <div style={{ width: 112, height: 112, borderRadius: 26, background: C.black, display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
            <Mark size={98} draw={draw} />
          </div>
          <span style={{
            fontFamily: SANS, fontWeight: 600, fontSize: 80, letterSpacing: '-0.03em', color: C.black, lineHeight: 1,
            opacity: Math.min(1, word * 2), transform: `translateX(${((1 - word) * 40).toFixed(2)}px)`,
          }}>LazyCloud</span>
        </div>

        <div style={{
          position: 'absolute', left: 0, right: 0, top: 410, display: 'flex', justifyContent: 'center', gap: '0.24em', whiteSpace: 'nowrap',
          fontFamily: SANS, fontWeight: 600, fontSize: 128, letterSpacing: '-0.045em', lineHeight: 1, color: C.black,
        }}>
          {WORDS.map((w, i) => {
            const p = ramp(f, OUTRO.line + i * 1.5, 8, EASE.out);
            return (
              <span key={i} style={{
                position: 'relative', display: 'inline-block', opacity: Math.min(1, p * 2), transform: `translateY(${((1 - p) * 60).toFixed(2)}px)`,
              }}>
                {i === 2 && (
                  <span style={{
                    position: 'absolute', left: '-0.08em', right: '-0.08em', top: '0.02em', bottom: '-0.12em', background: C.cyan,
                    transform: `scaleX(${under.toFixed(4)})`, transformOrigin: '0 50%',
                  }} />
                )}
                <span style={{ position: 'relative' }}>{w}</span>
              </span>
            );
          })}
        </div>

        <div style={{ position: 'absolute', left: 0, right: 0, top: 640, display: 'flex', justifyContent: 'center', opacity: url, transform: `translateY(${((1 - url) * 20).toFixed(2)}px)` }}>
          <div style={{ fontFamily: MONO, fontWeight: 500, fontSize: 84, color: C.cyan, background: C.black, padding: '30px 56px', borderRadius: 26, lineHeight: 1 }}>lazycloud.dev</div>
        </div>
      </div>
    </AbsoluteFill>
  );
};
