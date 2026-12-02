import React from 'react';
import { AbsoluteFill, Img, staticFile, useCurrentFrame } from 'remotion';
import { EASE, Grain, Vignette, mix, ramp } from '../lib/Polish';
import { alpha } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { OUTRO } from '../timeline';

const RULE_Y = 470;
const RULE_W = 760;

export const Outro: React.FC<{ dur: number }> = ({ dur }) => {
  const f = useCurrentFrame();
  const land = ramp(f, 0, OUTRO.land, EASE.smooth);
  const w = mix(2600, RULE_W, land);
  const hit = ramp(f, OUTRO.land - 1, 4, EASE.out) * (1 - ramp(f, OUTRO.land + 3, 22, EASE.out));
  const up = ramp(f, OUTRO.lockup, 12, EASE.out);
  const down = ramp(f, OUTRO.tagline, 12, EASE.out);
  const url = ramp(f, OUTRO.url, 9, EASE.out);
  const push = 1 + 0.016 * ramp(f, OUTRO.settled, dur - OUTRO.settled, EASE.smooth);
  return (
    <AbsoluteFill style={{ background: `linear-gradient(180deg, ${DARK.bg[0]} 0%, ${DARK.bg[1]} 60%, ${DARK.bg[2]} 100%)` }}>
      <Vignette strength={0.55} inner={0.4} color="#000000" />
      <Grain opacity={0.07} blend="soft-light" />
      <div style={{ position: 'absolute', inset: 0, transform: `scale(${push.toFixed(5)})`, transformOrigin: '960px 500px' }}>
        <div style={{
          position: 'absolute', left: 960 - 900, top: RULE_Y - 520, width: 1800, height: 1040, borderRadius: '50%', opacity: 0.35 + 0.3 * land,
          background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha(C.cyan, 0.26)} 0%, ${alpha(C.cyan, 0.08)} 40%, ${alpha(C.cyan, 0)} 70%)`,
        }} />

        <div style={{ position: 'absolute', left: 0, right: 0, top: RULE_Y - 240, height: 240, overflow: 'hidden' }}>
          <div style={{
            position: 'absolute', left: 0, right: 0, top: 40, height: 128, display: 'flex', justifyContent: 'center', alignItems: 'center', gap: 30,
            transform: `translateY(${((1 - up) * 210).toFixed(2)}px)`,
          }}>
            <Img src={staticFile('brand/lazycloud.png')} style={{ width: 128, height: 128 }} />
            <span style={{ fontFamily: SANS, fontWeight: 600, fontSize: 124, letterSpacing: '-0.03em', color: C.white, lineHeight: 1 }}>LazyCloud</span>
          </div>
        </div>

        <div style={{
          position: 'absolute', left: 960 - w / 2, top: RULE_Y - 2, width: w, height: 4, borderRadius: 2, background: C.cyan,
          boxShadow: `0 0 ${(14 + 50 * hit).toFixed(1)}px ${alpha(C.cyan, 0.45 + 0.5 * hit)}`,
        }} />

        <div style={{ position: 'absolute', left: 0, right: 0, top: RULE_Y + 2, height: 190, overflow: 'hidden' }}>
          <div style={{
            position: 'absolute', left: 0, right: 0, top: 58, textAlign: 'center', fontFamily: SANS, fontWeight: 600, fontSize: 62,
            letterSpacing: '-0.035em', lineHeight: 1, color: C.white, whiteSpace: 'nowrap',
            transform: `translateY(${((1 - down) * -170).toFixed(2)}px)`,
          }}>
            Say what your code needs. <span style={{ color: C.cyan }}>LazyCloud runs it.</span>
          </div>
        </div>

        <div style={{ position: 'absolute', left: 0, right: 0, top: RULE_Y + 196, display: 'flex', justifyContent: 'center', opacity: url, transform: `translateY(${((1 - url) * 18).toFixed(2)}px)` }}>
          <div style={{
            fontFamily: MONO, fontWeight: 700, fontSize: 66, color: '#06161c', padding: '24px 46px', borderRadius: 22, lineHeight: 1,
            background: C.cyan, boxShadow: `0 0 60px ${alpha(C.cyan, 0.25)}`,
          }}>lazycloud.dev</div>
        </div>
      </div>
    </AbsoluteFill>
  );
};
