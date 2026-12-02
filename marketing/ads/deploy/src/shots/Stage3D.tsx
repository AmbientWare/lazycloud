import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { EASE, SpeedBlur, mix, ramp } from '../lib/Polish';
import { Dust, Stage, alpha, glow } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { STAGE } from '../timeline';
import { Lockup } from './Brand';

const L = DARK;
const PERSP = 1800;
const FLOOR_Y = 980;
const PULL_PEAK = 900;
const [FLY0, FLY1] = STAGE.fly;

type Pose = { x: number; y: number; z: number; ry: number };
const ED: Pose = { x: -640, y: -260, z: -300, ry: 16 };
const TM: Pose = { x: 1040, y: 560, z: 380, ry: -18 };
const EW = 1400, EH = 842;
const TW = 1180, TH = 400;
const LABEL_H = 118;
const VIEW = [6, -7];
const CLOSE = [-60, -300];
const TILT = [-2, 3];

const rand = (n: number) => {
  const x = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return x - Math.floor(x);
};
const clamp01 = (x: number) => Math.min(1, Math.max(0, x));

const camAt = (f: number) => {
  const open = ramp(f, 0, 14, EASE.out);
  const raw = clamp01((f - FLY0) / (FLY1 - FLY0));
  const k = ramp(f, FLY0, FLY1 - FLY0, EASE.swift);
  const pushA = -50 * ramp(f, 14, FLY0 - 14, EASE.linear);
  const pushB = -70 * ramp(f, FLY1, STAGE.pull - FLY1, EASE.linear);
  const back = ramp(f, STAGE.pull, STAGE.dur - STAGE.pull + 10, EASE.smooth);
  const pull = mix(CLOSE[0], CLOSE[1], k) + 700 * (1 - open) + Math.sin(Math.PI * Math.pow(raw, 0.85)) * (PULL_PEAK + 250) + mix(pushA, pushB, k) + 1500 * back;
  const pose: Pose = {
    x: mix(ED.x, TM.x, k - 0.5 * back) - 260 * (1 - open),
    y: mix(ED.y - 26, TM.y - LABEL_H / 2, k - 0.5 * back) - 520 * (1 - open),
    z: mix(ED.z, TM.z, k - 0.5 * back),
    ry: mix(ED.ry, TM.ry, k),
  };
  return { k, back, pull, pose, yaw: mix(VIEW[0], VIEW[1], k - 0.5 * back) - pose.ry, tilt: mix(TILT[0], TILT[1], k) + 7 * (1 - open) };
};
type Cam = ReturnType<typeof camAt>;

const project = (cam: Cam, p: [number, number, number]) => {
  const x0 = p[0] - cam.pose.x, y0 = p[1] - cam.pose.y, z0 = p[2] - cam.pose.z;
  const ty = (cam.yaw * Math.PI) / 180, tx = (cam.tilt * Math.PI) / 180;
  const x1 = x0 * Math.cos(ty) + z0 * Math.sin(ty);
  const z1 = -x0 * Math.sin(ty) + z0 * Math.cos(ty);
  const y2 = y0 * Math.cos(tx) - z1 * Math.sin(tx);
  const z2 = y0 * Math.sin(tx) + z1 * Math.cos(tx) - cam.pull;
  return { x: x1, y: y2, z: z2 };
};
const toScreen = (q: { x: number; y: number; z: number }) => {
  const k = PERSP / (PERSP - q.z);
  return { x: 960 + q.x * k, y: 540 + q.y * k, k };
};
const onWindow = (p: Pose, lx: number, ly: number): [number, number, number] => {
  const r = (p.ry * Math.PI) / 180;
  return [p.x + lx * Math.cos(r), p.y + ly, p.z - lx * Math.sin(r)];
};

const Floor: React.FC<{ cam: Cam }> = ({ cam }) => {
  const dots: React.ReactNode[] = [];
  const CELL = 250;
  for (let i = -18; i <= 22; i++) {
    for (let j = -16; j <= 8; j++) {
      const q = project(cam, [i * CELL, FLOOR_Y, j * CELL]);
      if (q.z > PERSP - 260) continue;
      const s = toScreen(q);
      if (s.x < -20 || s.x > 1940 || s.y < -20 || s.y > 1100) continue;
      const op = clamp01(1.2 - (PERSP - q.z) / 5200);
      if (op < 0.03) continue;
      dots.push(<circle key={`${i}.${j}`} cx={s.x} cy={s.y} r={Math.max(0.8, 3.4 * s.k)} fillOpacity={op * op * 0.6} />);
    }
  }
  return <svg width={1920} height={1080} style={{ position: 'absolute', inset: 0 }}><g fill={L.accent}>{dots}</g></svg>;
};

const Pool: React.FC<{ cam: Cam; at: [number, number, number]; on: number; w: number; h: number; a: number; color: string }> = ({ cam, at, on, w, h, a, color }) => {
  if (on < 0.02) return null;
  const q = project(cam, at);
  if (q.z > PERSP - 200) return null;
  const s = toScreen(q);
  return (
    <div style={{
      position: 'absolute', left: s.x - (w * s.k) / 2, top: s.y - (h * s.k) / 2, width: w * s.k, height: h * s.k, borderRadius: '50%',
      background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha(color, a * on)} 0%, ${alpha(color, a * 0.34 * on)} 46%, ${alpha(color, 0)} 72%)`,
    }} />
  );
};

const WIRE_A = onWindow(ED, EW / 2, -34);
const WIRE_B = onWindow(TM, -TW / 2, -44);
const WIRE_C1: [number, number, number] = [WIRE_A[0] + 560, WIRE_A[1] + 40, WIRE_A[2] + 380];
const WIRE_C2: [number, number, number] = [WIRE_B[0] - 620, WIRE_B[1] - 60, WIRE_B[2] + 120];
const wireAt = (t: number): [number, number, number] => {
  const u = 1 - t;
  const b = [u * u * u, 3 * u * u * t, 3 * u * t * t, t * t * t];
  return [0, 1, 2].map((i) => b[0] * WIRE_A[i] + b[1] * WIRE_C1[i] + b[2] * WIRE_C2[i] + b[3] * WIRE_B[i]) as [number, number, number];
};
const Wire: React.FC<{ cam: Cam; frame: number }> = ({ cam, frame }) => {
  const d = ramp(frame, FLY0 - 8, FLY1 - FLY0 + 6, EASE.swift);
  if (d <= 0) return null;
  const N = 48;
  const pts: string[] = [];
  let head: { x: number; y: number; k: number } | null = null;
  for (let i = 0; i <= N; i++) {
    const t = (i / N) * d;
    const q = project(cam, wireAt(t));
    if (q.z > PERSP - 220) continue;
    const s = toScreen(q);
    pts.push(`${s.x.toFixed(1)},${s.y.toFixed(1)}`);
    head = s;
  }
  const rest = ramp(frame, FLY1 + 4, 20, EASE.out);
  return (
    <svg width={1920} height={1080} style={{ position: 'absolute', inset: 0 }}>
      <polyline points={pts.join(' ')} fill="none" stroke={alpha(L.accent, 0.3)} strokeWidth={10} strokeLinecap="round" strokeLinejoin="round" style={{ filter: 'blur(6px)' }} opacity={1 - 0.6 * rest} />
      <polyline points={pts.join(' ')} fill="none" stroke={alpha('#dff6ff', 0.9)} strokeWidth={2.6} strokeLinecap="round" strokeLinejoin="round" opacity={1 - 0.55 * rest} />
      {head && d < 1 && <circle cx={head.x} cy={head.y} r={7 * head.k} fill="#ffffff" style={{ filter: `drop-shadow(0 0 12px ${L.accent})` }} />}
    </svg>
  );
};

const KW = '#7fa3b1', STR = '#a9e3f7';
type Tok = [string, string];
const DECO: Tok[][] = [
  [['@app.endpoint', L.accent], ['(', L.ink]],
  [['    name=', L.ink], ['"count_words"', STR], [',', L.ink]],
  [['    route=', L.ink], ['"/word-count"', STR], [',', L.ink]],
  [['    methods=[', L.ink], ['"POST"', STR], ['],', L.ink]],
  [[')', L.ink]],
];
const PRE: Tok[][] = [
  [['class ', KW], ['WordCount', L.ink], ['(BaseModel):', L.ink2]],
  [['    words', L.ink], [': ', L.ink2], ['int', KW]],
  [],
  [],
];
const BODY: Tok[][] = [
  [['def ', KW], ['count_words', L.ink], ['(text: ', L.ink2], ['str', KW], [') -> ', L.ink2], ['WordCount', L.ink], [':', L.ink2]],
  [['    return ', KW], ['WordCount', L.ink], ['(words=', L.ink2], ['len', KW], ['(text.split()))', L.ink2]],
];
const FS = 46, LH = 66, CODE_TOP = 90, PAD = 112, FIRST_LINE = 7;
const LINE0 = DECO[0].reduce((n, t) => n + t[0].length, 0);
const LINE_AT = [STAGE.open, ...STAGE.bursts];

const charTimes = (len: number, seed: number, base: number, jitter: number) => {
  const out: number[] = [];
  let t = 0;
  for (let k = 0; k < len; k++) {
    out.push(t);
    t += base + rand(seed * 31 + k) * jitter;
  }
  return { out, end: t };
};
const LINE0_T = charTimes(LINE0, 5, 0.7, 0.3);
const openedAt = (frame: number) => LINE_AT.reduce((a, t) => a + ramp(frame, t, 5, EASE.snappy), 0);
const DIM = '#6d7b84';

const Toks: React.FC<{ toks: Tok[]; n?: number }> = ({ toks, n = Infinity }) => {
  let left = n;
  return (
    <>
      {toks.map(([text, color], i) => {
        const part = text.slice(0, Math.max(0, left));
        left -= text.length;
        return part ? <span key={i} style={{ color, fontWeight: color === L.accent ? 700 : 500 }}>{part}</span> : null;
      })}
    </>
  );
};

const Editor: React.FC<{ frame: number; focus: number }> = ({ frame, focus }) => {
  const opens = LINE_AT.map((t) => ramp(frame, t, 5, EASE.snappy));
  const opened = openedAt(frame);
  const tf = frame - STAGE.typeAt;
  const n = LINE0_T.out.filter((x) => x <= tf).length;
  const caret = frame >= STAGE.open && frame < STAGE.bursts[0];
  return (
    <div style={{
      position: 'absolute', inset: 0, borderRadius: 22, overflow: 'hidden',
      background: 'linear-gradient(180deg, #1b2125 0%, #14181b 30%, #0c0e10 100%)',
      boxShadow: `inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.1 + 0.08 * focus)}, inset 0 2px 0 ${alpha('#ffffff', 0.08 + 0.1 * focus)}`,
      fontFamily: MONO, fontSize: FS, lineHeight: `${LH}px`, whiteSpace: 'pre',
    }}>
      <div style={{
        position: 'absolute', left: 0, top: 0, right: 0, height: 64, display: 'flex', alignItems: 'center', padding: '0 28px', gap: 13,
        borderBottom: `1.5px solid ${alpha('#c9f1ff', 0.07)}`, background: `linear-gradient(180deg, ${alpha('#ffffff', 0.035)}, ${alpha('#ffffff', 0)})`,
      }}>
        {[0, 1, 2].map((k) => <div key={k} style={{ width: 15, height: 15, borderRadius: 8, background: alpha(L.ink, 0.16) }} />)}
        <div style={{ marginLeft: 20, fontSize: 30, fontWeight: 500, color: L.ink2 }}>api.py</div>
      </div>

      <div style={{
        position: 'absolute', left: 0, right: 0, top: CODE_TOP + PRE.length * LH, height: LH * opened,
        background: alpha(L.accent, 0.08), boxShadow: `inset 5px 0 0 ${alpha(L.accent, 0.9)}`,
      }} />
      {DECO.map((toks, i) => (
        <div key={i} style={{ position: 'absolute', left: PAD, top: CODE_TOP + (PRE.length + i) * LH, opacity: i === 0 ? opens[0] : ramp(frame, LINE_AT[i] + 1, 3, EASE.out) }}>
          <Toks toks={toks} n={i === 0 ? n : Infinity} />
          {i === 0 && caret && (
            <span style={{ display: 'inline-block', width: 5, height: 50, marginLeft: 2, verticalAlign: '-9px', borderRadius: 2, background: L.accent, opacity: tf >= 0 && n < LINE0 ? 1 : Math.floor(frame / 8) % 2 }} />
          )}
        </div>
      ))}
      {BODY.map((toks, i) => (
        <div key={i} style={{ position: 'absolute', left: PAD, top: CODE_TOP + (PRE.length + opened + i) * LH }}><Toks toks={toks} /></div>
      ))}
      {PRE.map((toks, i) => (
        <div key={`p${i}`} style={{ position: 'absolute', left: PAD, top: CODE_TOP + i * LH }}><Toks toks={toks} /></div>
      ))}
      {Array.from({ length: PRE.length + DECO.length + BODY.length }, (_, r) => (
        <div key={`n${r}`} style={{
          position: 'absolute', left: 0, width: PAD - 34, top: CODE_TOP + r * LH, textAlign: 'right', fontSize: 30, color: DIM,
          opacity: r < PRE.length + Math.round(opened) + BODY.length ? 1 : 0,
        }}>{FIRST_LINE + r}</div>
      ))}
    </div>
  );
};

const CMD = 'lazycloud deploy api';
const CMD_T = charTimes(CMD.length, 9, 0.75, 0.3);
const ENTER = STAGE.enter;
const SPIN = ['⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'];

const Terminal: React.FC<{ frame: number; focus: number }> = ({ frame, focus }) => {
  const tf = frame - STAGE.cmdAt;
  const n = CMD_T.out.filter((x) => x <= tf).length;
  const typing = tf >= 0 && n < CMD.length;
  const caretOn = typing || Math.floor(frame / 8) % 2 === 0;
  const lineIn = ramp(frame, ENTER + 2, 6, EASE.snappy);
  const done = frame >= STAGE.live;
  const pop = ramp(frame, STAGE.live, 14, EASE.overshoot);
  const g = ramp(frame, STAGE.live, 26, EASE.out);
  return (
    <div style={{
      position: 'absolute', inset: 0, borderRadius: 22, overflow: 'hidden',
      background: 'linear-gradient(180deg, #1b2125 0%, #14181b 30%, #0c0e10 100%)',
      boxShadow: `inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.1 + 0.08 * focus + 0.3 * g)}, inset 0 2px 0 ${alpha('#ffffff', 0.08 + 0.1 * focus)}`,
      fontFamily: MONO,
    }}>
      <div style={{
        position: 'absolute', left: 0, top: 0, right: 0, height: 72, display: 'flex', alignItems: 'center', padding: '0 30px', gap: 14,
        borderBottom: `1.5px solid ${alpha('#c9f1ff', 0.07)}`, background: `linear-gradient(180deg, ${alpha('#ffffff', 0.035)}, ${alpha('#ffffff', 0)})`,
      }}>
        {[0, 1, 2].map((k) => <div key={k} style={{ width: 16, height: 16, borderRadius: 8, background: alpha(L.ink, 0.16) }} />)}
        <div style={{ marginLeft: 22, fontSize: 30, fontWeight: 500, color: L.ink2 }}>~/api</div>
      </div>

      <div style={{ position: 'absolute', left: 56, top: 128, fontSize: 56, fontWeight: 700, color: L.ink, whiteSpace: 'pre', lineHeight: 1 }}>
        <span style={{ color: L.accent }}>$ </span>
        {CMD.slice(0, n)}
        {frame < ENTER + 1 && (
          <span style={{ display: 'inline-block', width: '0.58em', height: '1.08em', marginLeft: 4, verticalAlign: '-0.16em', borderRadius: 3, background: L.accent, opacity: caretOn ? 0.95 : 0 }} />
        )}
      </div>

      {lineIn > 0 && (
        <div style={{
          position: 'absolute', left: 56, top: 250, whiteSpace: 'pre', lineHeight: 1, fontSize: 64, fontWeight: 700,
          opacity: Math.min(1, lineIn * 1.8), transformOrigin: 'left center', transform: `scale(${done ? mix(0.9, 1, pop).toFixed(4) : 1})`,
        }}>
          {!done && <span style={{ fontWeight: 500, color: L.ink2 }}>{SPIN[Math.floor((frame - ENTER) * 0.75) % SPIN.length]}</span>}
          {done && <span style={{ color: L.accent, textShadow: glow(L.accent, 0.55 * g) }}>✓ live</span>}
        </div>
      )}
    </div>
  );
};

const Turn: React.FC<{ frame: number }> = ({ frame }) => {
  const p = ramp(frame, STAGE.turn, 9, EASE.out);
  const sweep = ramp(frame, STAGE.turn + 5, 9, EASE.snappy);
  return (
    <div style={{
      position: 'absolute', left: 4, top: -LABEL_H, whiteSpace: 'nowrap', fontFamily: SANS, fontSize: 84, fontWeight: 600, lineHeight: 1,
      letterSpacing: '-0.04em', color: C.white, opacity: Math.min(1, p * 2), transform: `translateY(${((1 - p) * 40).toFixed(2)}px)`,
    }}>
      With LazyCloud,{' '}
      <span style={{ position: 'relative', display: 'inline-block', marginLeft: '0.1em' }}>
        <span style={{ position: 'absolute', left: '-0.1em', right: '-0.1em', top: '0.0em', bottom: '-0.12em', background: C.cyan, transform: `scaleX(${sweep.toFixed(4)})`, transformOrigin: '0 50%' }} />
        <span style={{ position: 'relative', color: sweep > 0.5 ? C.black : C.white }}>it is.</span>
      </span>
    </div>
  );
};

export const Stage3D: React.FC = () => {
  const frame = useCurrentFrame();
  const cam = camAt(frame);
  const a = camAt(frame - 0.5), b = camAt(frame + 0.5);
  const kS = PERSP / (PERSP + cam.pull);
  const vx = -(b.pose.x - a.pose.x) * kS;
  const vy = -(b.pose.y - a.pose.y) * kS;
  const v = cam.pose;
  const world = `translateZ(${(-cam.pull).toFixed(2)}px) rotateX(${cam.tilt.toFixed(3)}deg) rotateY(${cam.yaw.toFixed(3)}deg) translate3d(${(-v.x).toFixed(2)}px,${(-v.y).toFixed(2)}px,${(-v.z).toFixed(2)}px)`;
  const flash = 1 - ramp(frame, 0, 7, EASE.out);
  const fE = Math.max(1 - cam.k, cam.back), fT = cam.k;
  const moving = frame > FLY0 - 1 && frame < FLY1 + 1;
  const eh = EH - (DECO.length - openedAt(frame)) * LH;
  const win = (p: Pose, w: number, h: number): React.CSSProperties => ({
    position: 'absolute', left: -w / 2, top: -h / 2, width: w, height: h, borderRadius: 22,
    transform: `translate3d(${p.x}px,${p.y}px,${p.z}px) rotateY(${p.ry}deg)`,
  });
  const body = (focus: number): React.CSSProperties => ({
    position: 'absolute', inset: 0, borderRadius: 22,
    boxShadow: `0 50px 120px ${alpha('#000000', 0.7)}, 0 0 0 1px ${alpha('#000000', 0.4)}, 0 0 90px ${alpha(L.accent, 0.08 * focus)}`,
    filter: focus < 0.98 ? `brightness(${(0.5 + 0.5 * focus).toFixed(3)})` : undefined,
  });

  return (
    <AbsoluteFill style={{ background: L.bg[2] }}>
      <Stage look={L} keyLight={{ x: 0.62, y: -0.04 }} fill={{ x: 0.14, y: 1.0 }} horizon={0.5} intensity={1} breathe={0.4}>
        <Floor cam={cam} />
        <Pool cam={cam} at={[ED.x, ED.y - 40, ED.z - 320]} on={fE} w={2900} h={1300} a={0.26} color="#bfe9f7" />
        <Pool cam={cam} at={[TM.x, TM.y - 40, TM.z - 320]} on={fT} w={2300} h={1050} a={0.26} color="#bfe9f7" />
        <Pool cam={cam} at={[ED.x, FLOOR_Y, ED.z]} on={fE} w={1900} h={300} a={0.3} color={L.accent} />
        <Pool cam={cam} at={[TM.x, FLOOR_Y, TM.z]} on={fT} w={1500} h={260} a={0.3} color={L.accent} />
        <Dust look={L} count={34} seed={11} drift={0.35} opacity={0.45} color="#9fdcf0" />
      </Stage>
      <SpeedBlur vx={moving ? vx : 0} vy={moving ? vy : 0} amount={0.14} max={14}>
        <Wire cam={cam} frame={frame} />
        <div style={{ position: 'absolute', inset: 0, perspective: PERSP, overflow: 'hidden' }}>
          <div style={{ position: 'absolute', left: 960, top: 540, width: 0, height: 0, transformStyle: 'preserve-3d', transform: world }}>
            <div style={win(ED, EW, EH)}>
              <div style={{ ...body(fE), top: (EH - eh) / 2, bottom: (EH - eh) / 2 }}><Editor frame={frame} focus={fE} /></div>
            </div>
            <div style={win(TM, TW, TH)}>
              <div style={body(fT)}><Terminal frame={frame} focus={fT} /></div>
              <Turn frame={frame} />
            </div>
          </div>
        </div>
      </SpeedBlur>
      <Lockup size={36} style={{ position: 'absolute', right: 72, top: 56 }} />
      {flash > 0 && <AbsoluteFill style={{ background: C.cyan, opacity: flash }} />}
    </AbsoluteFill>
  );
};
