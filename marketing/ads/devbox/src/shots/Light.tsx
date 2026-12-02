import React from 'react';
import { Img, staticFile, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, bezier, mix, ramp } from '../lib/Polish';
import { C, LIGHT, MONO, SANS } from '../theme';
import { HOOK_OUT, PAIN } from '../timeline';
import { Lockup } from './Brand';

const L = LIGHT;
const LEFT = 120;
const DEMOTE = bezier(0.6, 0, 0.18, 1);
const TITLE = ['Where', 'do', 'your', 'agents', 'run?'];
const RED = '#ff7a70';
const LOGOS = ['agents/codex-light.svg', 'agents/claude-code-light.svg', 'agents/opencode.svg', 'agents/pi.svg'];

const Title: React.FC<{ frame: number }> = ({ frame }) => {
  const dem = ramp(frame, HOOK_OUT, 14, DEMOTE);
  const push = 1 + 0.035 * ramp(frame, 0, HOOK_OUT, EASE.linear) * (1 - dem);
  const word = (w: string, i: number) => {
    const p = ramp(frame, 1 + i * 3.5, 10, EASE.out);
    return (
      <span key={i} style={{ display: 'inline-block', overflow: 'hidden', padding: '0.08em 0.03em 0.2em', margin: '-0.08em -0.03em -0.2em' }}>
        <span style={{ display: 'inline-block', transform: `translateY(${((1 - p) * 112).toFixed(2)}%)` }}>{w}</span>
      </span>
    );
  };
  return (
    <div style={{
      position: 'absolute', left: mix(960, LEFT, dem), top: mix(500, 214, dem), transformOrigin: '0 50%',
      transform: `translate(${(-(1 - dem) * 50).toFixed(3)}%, -50%) scale(${(mix(1, 0.36, dem) * push).toFixed(4)})`,
      display: 'flex', gap: '0.25em', whiteSpace: 'nowrap',
      fontFamily: SANS, fontSize: 132, fontWeight: 600, lineHeight: 1, letterSpacing: '-0.045em', color: L.ink,
    }}>
      {TITLE.slice(0, 3).map(word)}
      <span style={{ position: 'relative', display: 'flex', gap: '0.25em' }}>
        {TITLE.slice(3).map((w, i) => word(w, i + 3))}
        <svg viewBox="0 0 400 30" preserveAspectRatio="none" style={{ position: 'absolute', left: '-0.02em', right: '-0.04em', bottom: '-0.2em', width: '100%', height: '0.2em', overflow: 'visible' }}>
          <path d="M3,19 C70,11 150,15 228,11 S352,9 397,12" fill="none" stroke={C.cyan} strokeWidth={13} strokeLinecap="round" pathLength={1} strokeDasharray={1} strokeDashoffset={1 - ramp(frame, 27, 9, EASE.out)} />
          <path d="M12,24 C110,19 220,20 384,17" fill="none" stroke={C.cyan} strokeWidth={5} strokeLinecap="round" opacity={0.75} pathLength={1} strokeDasharray={1} strokeDashoffset={1 - ramp(frame, 30, 8, EASE.out)} />
        </svg>
      </span>
    </div>
  );
};

export const CHIP_AT = (i: number) => 38 + i * 5;
const Chips: React.FC<{ frame: number }> = ({ frame }) => (
  <div style={{ position: 'absolute', left: 0, right: 0, top: 640, display: 'flex', justifyContent: 'center', gap: 30 }}>
    {LOGOS.map((logo, i) => {
      const p = ramp(frame, CHIP_AT(i), 9, EASE.overshoot);
      const q = ramp(frame, HOOK_OUT - 4 + i, 7, EASE.exit);
      return (
        <div key={logo} style={{
          width: 112, height: 112, borderRadius: 28, background: '#16191b', display: 'flex', alignItems: 'center', justifyContent: 'center',
          opacity: Math.min(1, p * 2) * (1 - q), transform: `translateY(${((1 - p) * 40 + q * 60).toFixed(2)}px) scale(${mix(0.6, 1, p).toFixed(4)})`,
          boxShadow: `0 18px 34px ${alpha(L.shadow, 0.22)}`,
        }}>
          <Img src={staticFile(logo)} style={{ width: 66, height: 66, objectFit: 'contain' }} />
        </div>
      );
    })}
  </div>
);

const CAPS = [['Your own', 'server?'], ['A tmux', 'session?'], ['A Mac mini', 'each?']];
const Caption: React.FC<{ frame: number; i: number }> = ({ frame, i }) => {
  const t0 = PAIN[i];
  const t1 = PAIN[i + 1];
  if (frame < t0 - 1 || (t1 !== undefined && frame >= t1)) return null;
  const p = ramp(frame, t0, 7, EASE.out);
  const q = t1 !== undefined ? ramp(frame, t1 - 3, 3, EASE.exit) : 0;
  return (
    <div style={{
      position: 'absolute', left: LEFT, top: 432, opacity: p * (1 - q), transform: `translateY(${((1 - p) * 56 - q * 44).toFixed(2)}px)`,
      fontFamily: SANS, fontSize: 124, fontWeight: 600, lineHeight: 1.04, letterSpacing: '-0.042em', color: L.ink, whiteSpace: 'nowrap',
    }}>
      {CAPS[i].map((l) => <div key={l}>{l}</div>)}
    </div>
  );
};

const CW = 880;
const CH = 470;
const REST = [{ x: -34, y: -30, r: -4 }, { x: 8, y: 6, r: 2.6 }, { x: 46, y: 40, r: -1.4 }];

const Term: React.FC<{ frame: number; t0: number; cmd: string; out?: string }> = ({ frame, t0, cmd, out }) => {
  const f = frame - t0;
  const n = Math.round(cmd.length * ramp(f, 6, 7, EASE.linear));
  const o = out ? ramp(f, 17, 4, EASE.snappy) : 0;
  const sh = Math.sin((f - 17) * 2.4) * 9 * (1 - ramp(f, 17, 9, EASE.out));
  return (
    <div style={{
      position: 'absolute', inset: 0, borderRadius: 22, overflow: 'hidden', fontFamily: MONO,
      background: 'linear-gradient(180deg, #1c2226 0%, #14181b 34%, #0d0f11 100%)', boxShadow: `inset 0 0 0 1.5px ${alpha('#ffffff', 0.08)}`,
    }}>
      <div style={{ height: 66, display: 'flex', alignItems: 'center', padding: '0 28px', gap: 13, borderBottom: `1.5px solid ${alpha('#ffffff', 0.07)}` }}>
        {[0, 1, 2].map((k) => <div key={k} style={{ width: 15, height: 15, borderRadius: 8, background: alpha(C.white, 0.17) }} />)}
      </div>
      <div style={{ position: 'absolute', left: 54, top: 136, fontSize: 60, fontWeight: 700, color: C.white, whiteSpace: 'pre', lineHeight: 1 }}>
        <span style={{ color: '#7e888d' }}>$ </span>{cmd.slice(0, n)}
        {!o && <span style={{ display: 'inline-block', width: '0.58em', height: '1.06em', marginLeft: 4, verticalAlign: '-0.16em', borderRadius: 3, background: C.white, opacity: f < 14 || Math.floor(f / 7) % 2 === 0 ? 0.95 : 0 }} />}
      </div>
      {o > 0 && (
        <div style={{ position: 'absolute', left: 54, top: 260, fontSize: 60, fontWeight: 700, color: RED, whiteSpace: 'pre', lineHeight: 1, opacity: Math.min(1, o * 2), transform: `translateX(${sh.toFixed(2)}px)` }}>{out}</div>
      )}
    </div>
  );
};

export const MINI_AT = (i: number) => 5 + i * 4;
const Minis: React.FC<{ frame: number; t0: number }> = ({ frame, t0 }) => (
  <div style={{ position: 'absolute', inset: 0, borderRadius: 22, overflow: 'hidden', background: 'linear-gradient(180deg, #ffffff 0%, #f1f2f1 100%)', boxShadow: `inset 0 0 0 1.5px ${alpha(C.black, 0.12)}` }}>
    {LOGOS.map((logo, i) => {
      const p = ramp(frame, t0 + MINI_AT(i), 6, bezier(0.5, 0, 0.9, 0.6));
      const y = 356 - i * 88;
      const fall = `translateY(${((1 - p) * -170).toFixed(2)}px)`;
      return (
        <React.Fragment key={logo}>
          <div style={{
            position: 'absolute', left: 150, top: y, width: 400, height: 76, borderRadius: 20, opacity: Math.min(1, p * 3), transform: fall,
            background: 'linear-gradient(180deg, #f4f5f6 0%, #d5d8db 62%, #b9bdc1 100%)',
            boxShadow: `inset 0 2px 0 #ffffff, inset 0 -3px 0 ${alpha(C.black, 0.16)}, 0 10px 16px ${alpha(C.black, 0.16)}`,
          }}>
            <div style={{ position: 'absolute', right: 26, top: 33, width: 10, height: 10, borderRadius: 5, background: '#ffffff', boxShadow: `0 0 0 1.5px ${alpha(C.black, 0.22)}` }} />
            <div style={{ position: 'absolute', left: 26, top: 31, width: 46, height: 14, borderRadius: 7, background: alpha(C.black, 0.2) }} />
          </div>
          <div style={{ position: 'absolute', left: 610, top: y + 4, width: 68, height: 68, borderRadius: 18, background: '#16191b', display: 'flex', alignItems: 'center', justifyContent: 'center', opacity: Math.min(1, p * 3), transform: fall }}>
            <Img src={staticFile(logo)} style={{ width: 42, height: 42, objectFit: 'contain' }} />
          </div>
        </React.Fragment>
      );
    })}
  </div>
);

export const Light: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const rule = ramp(frame, HOOK_OUT + 8, 14, EASE.snappy);
  const y = -1300 * ramp(frame, dur - 6, 6, EASE.exit);
  return (
    <>
    <Stage look={L} keyLight={{ x: 0.62, y: 0.12 }} fill={null} breathe={0.6} grain={0.06} vignette={0.1}>
      <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 46% 56% at 2% 100%, ${alpha(C.cyan, 0.2)}, ${alpha(C.cyan, 0)} 70%)` }} />
    </Stage>
    <div style={{ position: 'absolute', inset: 0, overflow: 'hidden' }}>
      <div style={{ position: 'absolute', inset: 0, transform: `translateY(${y.toFixed(1)}px)` }}>
        <div style={{ position: 'absolute', left: LEFT, right: LEFT, top: 62, display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
          <Lockup size={42} tone="light" />
          <span style={{ fontFamily: MONO, fontSize: 32, fontWeight: 500, color: L.ink2 }}>lazycloud.dev</span>
        </div>
        <Title frame={frame} />
        <Chips frame={frame} />
        <div style={{ position: 'absolute', left: LEFT, top: 262, width: 1920 - LEFT * 2, height: 2, background: alpha(L.ink, 0.2), transform: `scaleX(${rule.toFixed(4)})`, transformOrigin: '0 50%' }} />

        {[0, 1, 2].map((i) => <Caption key={i} frame={frame} i={i} />)}

        <div style={{ position: 'absolute', left: 1326, top: 640, width: 0, height: 0, perspective: 1700 }}>
          <div style={{ position: 'absolute', transformStyle: 'preserve-3d', transform: `rotateY(${(-13 + 3 * ramp(frame, PAIN[0], dur - PAIN[0], EASE.linear)).toFixed(3)}deg) rotateX(4deg)` }}>
            {[0, 1, 2].map((i) => {
              const t0 = PAIN[i];
              if (frame < t0) return null;
              const p = ramp(frame, t0, 10, EASE.out);
              const buried = i < 2 ? ramp(frame, PAIN[i + 1], 8, EASE.out) : 0;
              const r = REST[i];
              return (
                <div key={i} style={{
                  position: 'absolute', left: -CW / 2, top: -CH / 2, width: CW, height: CH, borderRadius: 22, opacity: Math.min(1, p * 2.5),
                  transform: `translate3d(${(r.x + (1 - p) * 760).toFixed(2)}px, ${(r.y + (1 - p) * 300).toFixed(2)}px, ${(i * 26 + (1 - p) * 300).toFixed(1)}px) rotate(${(r.r + (1 - p) * 16).toFixed(3)}deg)`,
                  boxShadow: `0 ${mix(70, 34, p).toFixed(0)}px ${mix(130, 70, p).toFixed(0)}px ${alpha(L.shadow, 0.3)}, 0 4px 10px ${alpha(L.shadow, 0.2)}`,
                }}>
                  {i === 0 && <Term frame={frame} t0={t0} cmd="sudo apt upgrade" />}
                  {i === 1 && <Term frame={frame} t0={t0} cmd="tmux attach" out="no sessions" />}
                  {i === 2 && <Minis frame={frame} t0={t0} />}
                  <div style={{ position: 'absolute', inset: 0, borderRadius: 22, background: alpha(i === 2 ? C.black : '#f2f2f2', 0.3 * buried) }} />
                </div>
              );
            })}
          </div>
        </div>
      </div>
    </div>
    </>
  );
};
