import React from 'react';
import { AbsoluteFill, Img, staticFile, useCurrentFrame } from 'remotion';
import { EASE, mix, ramp } from '../lib/Polish';
import { Dust, Stage, alpha, glow } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { D } from '../timeline';
import { Lockup } from './Brand';

const L = DARK;
const PERSP = 1800;
const TILT = -3;
const W = 1240;
const H = 440;

type Cam = { x: number; y: number; z: number; yaw: number; pull: number };
const ST_TERM: Cam = { x: 0, y: 64, z: 0, yaw: 3, pull: -160 };
const ST_END: Cam = { x: 0, y: -640, z: 0, yaw: 0, pull: 1500 };
const lerpCam = (a: Cam, b: Cam, t: number): Cam => ({
  x: mix(a.x, b.x, t), y: mix(a.y, b.y, t), z: mix(a.z, b.z, t), yaw: mix(a.yaw, b.yaw, t), pull: mix(a.pull, b.pull, t),
});
const camAt = (f: number): Cam => {
  const open = ramp(f, 0, 12, EASE.out);
  const u3 = ramp(f, D.outro, D.fly3, EASE.smooth);
  const c = lerpCam(ST_TERM, ST_END, u3);
  c.x -= 520 * (1 - open);
  c.pull += 560 * (1 - open);
  c.pull -= 110 * ramp(f, 12, D.outro - 12, EASE.linear) * (1 - u3);
  c.yaw -= 6 * ramp(f, 12, D.outro - 12, EASE.linear) * (1 - u3);
  c.pull += 90 * ramp(f, D.outro + D.fly3, 80, EASE.linear);
  return c;
};

const rand = (n: number) => {
  const x = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return x - Math.floor(x);
};

const PARTS = ['lazycloud', ' devbox box', ' ssh'];
const CMD = PARTS.join('');
const typed = (f: number) => PARTS.reduce((n, part, k) => n + Math.round(part.length * ramp(f, D.bursts[k], 5, EASE.linear)), 0);
const SPIN = ['⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'];

const Terminal: React.FC<{ frame: number }> = ({ frame }) => {
  const n = typed(frame);
  const landed = frame >= D.shellAt;
  const pop = ramp(frame, D.shellAt, 14, EASE.overshoot);
  const g = ramp(frame, D.shellAt, 30, EASE.out) * (1 - ramp(frame, D.shellAt + 30, 30, EASE.smooth) * 0.6);
  const caret = n < CMD.length || Math.floor((frame - D.enter) / 9) % 2 === 0;
  return (
    <div style={{
      position: 'absolute', inset: 0, borderRadius: 22, overflow: 'hidden', fontFamily: MONO,
      background: 'linear-gradient(180deg, #1b2125 0%, #14181b 30%, #0c0e10 100%)',
      boxShadow: `inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.16)}, inset 0 2px 0 ${alpha('#ffffff', 0.14)}`,
    }}>
      <div style={{
        position: 'absolute', left: 0, top: 0, right: 0, height: 72, display: 'flex', alignItems: 'center', padding: '0 30px', gap: 14,
        borderBottom: `1.5px solid ${alpha('#c9f1ff', 0.07)}`, background: `linear-gradient(180deg, ${alpha('#ffffff', 0.035)}, ${alpha('#ffffff', 0)})`,
      }}>
        {[0, 1, 2].map((k) => <div key={k} style={{ width: 16, height: 16, borderRadius: 8, background: alpha(L.ink, 0.16) }} />)}
        <div style={{ marginLeft: 22, fontSize: 34, fontWeight: 700, color: L.accent }}>devbox <span style={{ fontWeight: 500, color: L.ink2 }}>box</span></div>
      </div>
      <div style={{ position: 'absolute', left: 60, top: 128, fontSize: 64, fontWeight: 700, color: L.ink, whiteSpace: 'pre', lineHeight: 1 }}>
        <span style={{ color: L.accent }}>$ </span>{CMD.slice(0, n)}
        {frame < D.enter && <span style={{ display: 'inline-block', width: '0.58em', height: '1.08em', marginLeft: 4, verticalAlign: '-0.16em', borderRadius: 3, background: L.accent, opacity: caret ? 0.95 : 0 }} />}
      </div>
      {frame >= D.enter + 2 && !landed && (
        <div style={{ position: 'absolute', left: 60, top: 270, fontSize: 52, fontWeight: 500, color: L.ink2, lineHeight: 1, whiteSpace: 'pre' }}>
          <span style={{ color: L.accent }}>{SPIN[Math.floor((frame - D.enter) * 0.75) % SPIN.length]}</span> Connecting box · {frame < D.phase2 ? 'waking up' : 'restoring disk'}
        </div>
      )}
      {landed && (
        <div style={{
          position: 'absolute', left: 60, top: 264, fontSize: 64, fontWeight: 700, whiteSpace: 'pre', lineHeight: 1, transformOrigin: 'left center',
          transform: `scale(${mix(0.94, 1, pop).toFixed(4)})`, color: L.accent, textShadow: glow(L.accent, 0.5 * g),
        }}>
          root@box<span style={{ color: L.ink }}>:~# </span>
          <span style={{ display: 'inline-block', width: '0.58em', height: '1.08em', verticalAlign: '-0.16em', borderRadius: 3, background: L.ink, opacity: caret ? 0.95 : 0 }} />
        </div>
      )}
    </div>
  );
};

const CAPS: { at: number; out: number; node: React.ReactNode }[] = [
  { at: D.cap1In, out: D.cap1Out, node: <>Your agents, <span style={{ color: C.cyan }}>off your computer.</span></> },
  { at: D.cap2In, out: D.cap2Out, node: <>Its disk <span style={{ color: C.cyan }}>keeps your files.</span></> },
];
const Captions: React.FC<{ frame: number }> = ({ frame }) => (
  <>
    {CAPS.map((c, i) => {
      const p = ramp(frame, c.at, 8, EASE.out);
      const q = ramp(frame, c.out, 5, EASE.exit);
      if (p <= 0 || q >= 1) return null;
      return (
        <div key={i} style={{
          position: 'absolute', left: 0, right: 0, top: 886, textAlign: 'center', fontFamily: SANS, fontSize: 84, fontWeight: 600, letterSpacing: '-0.035em',
          lineHeight: 1, color: C.white, opacity: p * (1 - q), transform: `translateY(${((1 - p) * 34 - q * 20).toFixed(2)}px)`,
        }}>{c.node}</div>
      );
    })}
  </>
);

const MARK = 128;
const WORD_W = 594;
const EndCard: React.FC<{ f: number }> = ({ f }) => {
  const a = ramp(f, 6, 10, EASE.out);
  const b = ramp(f, 11, 10, EASE.out);
  const c = ramp(f, 15, 9, EASE.out);
  const left = 960 - (MARK + 30 + WORD_W) / 2;
  return (
    <>
      <div style={{ position: 'absolute', left, top: 150, height: 160, display: 'flex', alignItems: 'center', gap: 30, opacity: a, transform: `scale(${mix(1.1, 1, a).toFixed(4)})`, transformOrigin: `${(MARK + 30 + WORD_W) / 2}px 80px` }}>
        <Img src={staticFile('brand/lazycloud.png')} style={{ width: MARK, height: MARK }} />
        <span style={{ fontFamily: SANS, fontWeight: 600, fontSize: 124, letterSpacing: '-0.03em', color: C.white, lineHeight: 1 }}>LazyCloud</span>
      </div>
      <div style={{
        position: 'absolute', left: 0, right: 0, top: 346, textAlign: 'center', fontFamily: SANS, fontWeight: 600, fontSize: 84, letterSpacing: '-0.035em',
        lineHeight: 1, color: C.white, opacity: b, transform: `translateY(${((1 - b) * 26).toFixed(2)}px)`,
      }}>
        Give your agents <span style={{ color: C.cyan }}>a place to run.</span>
      </div>
      <div style={{ position: 'absolute', left: 0, right: 0, top: 484, display: 'flex', justifyContent: 'center', opacity: c, transform: `translateY(${((1 - c) * 18).toFixed(2)}px)` }}>
        <div style={{ fontFamily: MONO, fontWeight: 700, fontSize: 68, color: C.cyan, padding: '24px 48px', borderRadius: 18, lineHeight: 1, background: alpha(C.cyan, 0.08), boxShadow: `inset 0 0 0 2.5px ${alpha(C.cyan, 0.5)}` }}>lazycloud.dev</div>
      </div>
    </>
  );
};

const GHOSTS = Array.from({ length: 18 }, (_, i) => ({
  x: -3600 + rand(i * 3 + 1) * 7200, y: -1900 + rand(i * 3 + 2) * 3800, z: -1500 - rand(i * 3 + 3) * 2200,
}));

export const Dark: React.FC<{ dur: number }> = () => {
  const frame = useCurrentFrame();
  const cam = camAt(frame);
  const world = `translateZ(${(-cam.pull).toFixed(2)}px) rotateX(${TILT}deg) rotateY(${cam.yaw.toFixed(3)}deg) translate3d(${(-cam.x).toFixed(2)}px,${(-cam.y).toFixed(2)}px,${(-cam.z).toFixed(2)}px)`;
  const u3 = ramp(frame, D.outro, D.fly3, EASE.smooth);
  return (
    <AbsoluteFill style={{ background: L.bg[2] }}>
      <Stage look={L} keyLight={{ x: 0.4, y: -0.04 }} fill={{ x: 0.8, y: 1.02 }} horizon={0.5} intensity={1} breathe={0.4}>
        <Dust look={L} count={30} seed={9} drift={0.35} opacity={0.4} color="#9fdcf0" />
      </Stage>
      <div style={{ position: 'absolute', inset: 0, perspective: PERSP, overflow: 'hidden' }}>
        <div style={{ position: 'absolute', left: 960, top: 540, width: 0, height: 0, transformStyle: 'preserve-3d', transform: world }}>
          {GHOSTS.map((g, i) => (
            <div key={i} style={{
              position: 'absolute', left: -W / 2, top: -H / 2, width: W, height: H, borderRadius: 22, transform: `translate3d(${g.x.toFixed(0)}px,${g.y.toFixed(0)}px,${g.z.toFixed(0)}px)`,
              boxShadow: `inset 0 0 0 3px ${alpha(L.accent, 0.1)}`, background: alpha(L.accent, 0.012), opacity: 1 - 0.75 * u3,
            }} />
          ))}
          <div style={{
            position: 'absolute', left: -W / 2, top: -H / 2, width: W, height: H, borderRadius: 22, transform: `rotateY(${(-10 * (1 - u3)).toFixed(3)}deg)`,
            boxShadow: `0 50px 120px ${alpha('#000000', 0.7)}, 0 0 0 1px ${alpha('#000000', 0.4)}, 0 0 90px ${alpha(L.accent, 0.08)}`,
          }}>
            <Terminal frame={frame} />
          </div>
        </div>
      </div>
      <Lockup size={36} style={{ position: 'absolute', left: 72, top: 56, opacity: 1 - ramp(frame, D.outro - 2, 8, EASE.linear) }} />
      <Captions frame={frame} />
      {frame >= D.outro && <EndCard f={frame - D.outro} />}
    </AbsoluteFill>
  );
};
