import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Dust, Stage, alpha } from '../lib/Look';
import { EASE, mix, ramp } from '../lib/Polish';
import { C, DARK, MONO, SANS } from '../theme';
import { HOOK } from '../timeline';
import { Lockup } from './Brand';

const L = DARK;

const T = 20;
const h = (x0: number, x1: number, y: number) =>
  `${x0},${y} ${x0 + T / 2},${y - T / 2} ${x1 - T / 2},${y - T / 2} ${x1},${y} ${x1 - T / 2},${y + T / 2} ${x0 + T / 2},${y + T / 2}`;
const v = (x: number, y0: number, y1: number) =>
  `${x},${y0} ${x + T / 2},${y0 + T / 2} ${x + T / 2},${y1 - T / 2} ${x},${y1} ${x - T / 2},${y1 - T / 2} ${x - T / 2},${y0 + T / 2}`;
const SEG: Record<string, string> = {
  a: h(13, 87, 10), g: h(13, 87, 90), d: h(13, 87, 170),
  f: v(10, 13, 87), b: v(90, 13, 87), e: v(10, 93, 167), c: v(90, 93, 167),
};
const DIGIT: Record<string, string> = {
  '0': 'abcdef', '1': 'bc', '2': 'abged', '3': 'abgcd', '4': 'fgbc', '5': 'afgcd', '6': 'afgedc', '7': 'abc', '8': 'abcdefg', '9': 'abcdfg',
};

const Digit: React.FC<{ ch: string; glow: number }> = ({ ch, glow }) => (
  <svg width={150} height={270} viewBox="0 0 100 180" style={{ overflow: 'visible' }}>
    {Object.entries(SEG).map(([k, pts]) => {
      const on = DIGIT[ch].includes(k);
      return (
        <polygon key={k} points={pts} fill={on ? '#c9f1ff' : alpha(C.cyan, 0.045)}
          style={on ? { filter: `drop-shadow(0 0 ${(5 + 5 * glow).toFixed(1)}px ${alpha(C.cyan, 0.95)}) drop-shadow(0 0 ${(22 + 26 * glow).toFixed(1)}px ${alpha(C.cyan, 0.55 + 0.3 * glow)})` } : undefined} />
      );
    })}
  </svg>
);

const Clock: React.FC<{ time: string; glow: number; colon: number }> = ({ time, glow, colon }) => (
  <div style={{
    width: 900, height: 420, borderRadius: 44, position: 'relative',
    background: 'linear-gradient(180deg, #1c2226 0%, #111517 34%, #090b0c 100%)',
    boxShadow: `inset 0 2px 0 ${alpha('#ffffff', 0.1)}, inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.08)}, 0 60px 120px ${alpha('#000000', 0.8)}`,
  }}>
    <div style={{
      position: 'absolute', left: 34, right: 34, top: 34, bottom: 34, borderRadius: 22, background: '#040506',
      boxShadow: `inset 0 0 0 1.5px ${alpha('#000000', 0.9)}, inset 0 0 ${(70 + 50 * glow).toFixed(0)}px ${alpha(C.cyan, 0.07 + 0.07 * glow)}`,
      display: 'flex', alignItems: 'center', justifyContent: 'center', gap: 26,
    }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 26, transform: 'skewX(-5deg)' }}>
        <Digit ch={time[0]} glow={glow} />
        <Digit ch={time[1]} glow={glow} />
        <div style={{ display: 'flex', flexDirection: 'column', gap: 62, opacity: colon }}>
          {[0, 1].map((k) => (
            <div key={k} style={{ width: 28, height: 28, borderRadius: 6, background: '#c9f1ff', boxShadow: `0 0 8px ${alpha(C.cyan, 0.95)}, 0 0 30px ${alpha(C.cyan, 0.6)}` }} />
          ))}
        </div>
        <Digit ch={time[3]} glow={glow} />
        <Digit ch={time[4]} glow={glow} />
      </div>
      <div style={{ position: 'absolute', right: 26, bottom: 16, fontFamily: MONO, fontSize: 30, fontWeight: 700, letterSpacing: '0.12em', color: alpha(C.cyan, 0.75) }}>UTC</div>
    </div>
  </div>
);

const Line: React.FC<{ at: number; top: number; children: React.ReactNode }> = ({ at, top, children }) => {
  const frame = useCurrentFrame();
  const p = ramp(frame, at, 10, EASE.out);
  return (
    <div style={{
      position: 'absolute', left: 1040, top, whiteSpace: 'nowrap', fontFamily: SANS, fontSize: 124, fontWeight: 600, lineHeight: 1,
      letterSpacing: '-0.04em', color: C.white, opacity: p, transform: `translateY(${((1 - p) * 44).toFixed(2)}px)`,
    }}>{children}</div>
  );
};

export const Hook: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const flipped = frame >= HOOK.flip;
  const pulse = flipped ? 1 - ramp(frame, HOOK.flip, 22, EASE.out) + 0.5 * ramp(frame, HOOK.line2, 6, EASE.out) * (1 - ramp(frame, HOOK.line2 + 6, 20, EASE.out)) : 0;
  const glow = 0.25 + 0.75 * pulse;
  const push = ramp(frame, 0, dur, EASE.smooth);
  const bloom = ramp(frame, HOOK.bloom, dur - HOOK.bloom, EASE.exit);
  const colon = Math.floor((frame - HOOK.flip + 16) / 8) % 2 === 0 ? 1 : 0.3;
  const CX = 540, CY = 500;

  return (
    <AbsoluteFill style={{ background: '#050607' }}>
      <Stage look={L} keyLight={{ x: 0.27, y: 0.46 }} fill={null} intensity={0.5 + 0.35 * pulse} grain={0.1} vignette={0.75}>
        <div style={{ position: 'absolute', left: 1180, top: -60, width: 620, height: 420, transform: 'skewX(-22deg)', opacity: 0.07, display: 'grid', gridTemplateColumns: '1fr 1fr', gridTemplateRows: '1fr 1fr', gap: 22, filter: 'blur(7px)' }}>
          {[0, 1, 2, 3].map((k) => <div key={k} style={{ background: '#bfe9f7' }} />)}
        </div>
        <div style={{ position: 'absolute', left: 0, right: 0, top: 748, bottom: 0, background: 'linear-gradient(180deg, #0d1012 0%, #060708 70%)', boxShadow: `inset 0 1.5px 0 ${alpha('#c9f1ff', 0.07)}` }} />
        <div style={{
          position: 'absolute', left: CX - 760, top: 748 - 40, width: 1520, height: 420, borderRadius: '50%',
          background: `radial-gradient(ellipse 50% 50% at 50% 30%, ${alpha(C.cyan, 0.2 + 0.2 * pulse)} 0%, ${alpha(C.cyan, 0.05)} 46%, ${alpha(C.cyan, 0)} 72%)`,
          clipPath: 'inset(40px 0 0 0)',
        }} />
        <Dust look={L} count={22} seed={9} drift={0.18} opacity={0.35} color="#9fdcf0" />
      </Stage>

      <div style={{ position: 'absolute', inset: 0, perspective: 1700, perspectiveOrigin: '960px 540px' }}>
        <div style={{
          position: 'absolute', left: CX - 450, top: CY - 210, transformOrigin: '50% 50%',
          transform: `rotateY(${mix(19, 14, push).toFixed(3)}deg) rotateX(3deg) scale(${mix(0.96, 1.01, push).toFixed(4)})`,
        }}>
          <Clock time={flipped ? '03:00' : '02:59'} glow={glow} colon={colon} />
        </div>
      </div>

      <Lockup size={40} style={{ position: 'absolute', left: 72, top: 56 }} />

      <Line at={HOOK.line1} top={372}>It&rsquo;s 3am.</Line>
      <Line at={HOOK.line2} top={520}>Your job <span style={{ color: C.cyan }}>ran.</span></Line>

      {bloom > 0 && (
        <div style={{
          position: 'absolute', inset: 0, opacity: Math.min(1, bloom * 1.15),
          background: `radial-gradient(circle at ${CX}px ${CY}px, #f7f7f5 0%, #f7f7f5 ${(bloom * 70).toFixed(1)}%, ${alpha('#dff6ff', 0.75)} ${(bloom * 100 + 12).toFixed(1)}%, ${alpha('#dff6ff', 0.3)} 100%)`,
        }} />
      )}
    </AbsoluteFill>
  );
};
