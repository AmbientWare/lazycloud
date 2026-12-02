import React from 'react';
import { AbsoluteFill, spring, useCurrentFrame } from 'remotion';
import { EASE, SpeedBlur, mix, ramp } from '../lib/Polish';
import { Dust, Stage, alpha } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { RUNS } from '../timeline';
import { Lockup } from './Brand';

const L = DARK;
const CW = 1040;
const CH = 560;
const ZOOM = 1.2;
const W = CW * ZOOM;
const H = CH * ZOOM;
const GAP = 1500;
const PERSP = 1800;
const RAIL_Y = 400;
const FAIL = 3;
const DAYS = ['MON', 'TUE', 'WED', 'THU'];
const ROWS = [1190, 1242, 1263, 1284];

const camAt = (f: number, dur: number) => {
  const open = ramp(f, 0, 12, EASE.out);
  const u1 = Math.min(8, Math.max(0, f - 37));
  const x1 = f <= 37 ? -625 + 125 * f : 4000 + 125 * u1 - 7.8125 * u1 * u1;
  const exit = 0;
  const near = ramp(f, 34, 16, EASE.swift);
  const hold = ramp(f, 50, dur - 50, EASE.linear);
  return {
    x: x1 - 450 * (1 - near) + 2600 * exit,
    y: -760 * (1 - open) + 62 * near,
    z: 0,
    yaw: mix(21, 0, near),
    tilt: mix(-4, -3, near),
    pull: mix(1250, 70, near) - 50 * hold,
    near,
  };
};
type Cam = ReturnType<typeof camAt>;

const project = (cam: Cam, p: [number, number, number]) => {
  const x0 = p[0] - cam.x, y0 = p[1] - cam.y, z0 = p[2] - cam.z;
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

const Rail: React.FC<{ cam: Cam; frame: number }> = ({ cam, frame }) => {
  const out: React.ReactNode[] = [];
  const near = PERSP - 150;
  const seg = (z: number, a: number, b: number, key: string, w: number, o: number) => {
    const N = 40;
    for (let j = 0; j < N; j++) {
      const pa = project(cam, [mix(a, b, j / N), RAIL_Y, z]);
      const pb = project(cam, [mix(a, b, (j + 1) / N), RAIL_Y, z]);
      if (pa.z > near || pb.z > near) continue;
      const depth = PERSP - (pa.z + pb.z) / 2;
      const op = Math.max(0, Math.min(1, 1.3 - depth / 5200));
      if (op < 0.02) continue;
      const sa = toScreen(pa), sb = toScreen(pb);
      out.push(<line key={`${key}${j}`} x1={sa.x} y1={sa.y} x2={sb.x} y2={sb.y} strokeWidth={w * sa.k} strokeOpacity={o * op} />);
    }
  };
  seg(0, -4500, 14500, 'r', 5, 0.75);
  seg(-900, -4500, 14500, 'a', 2.5, 0.2);
  seg(700, -4500, 14500, 'b', 2.5, 0.2);
  for (let x = -3000; x <= 13500; x += 250) {
    if (x % GAP === 0 && x >= 0 && x <= 3 * GAP) continue;
    const q = project(cam, [x, RAIL_Y, 0]);
    if (q.z > near) continue;
    const s = toScreen(q);
    out.push(<circle key={`t${x}`} cx={s.x} cy={s.y} r={5 * s.k} fill={alpha(L.accent, 0.5)} stroke="none" />);
  }
  DAYS.forEach((_, i) => {
    const q = project(cam, [i * GAP, RAIL_Y, 0]);
    if (q.z > near) return;
    const s = toScreen(q);
    const lit = ramp(frame, RUNS.pop[i], 6, EASE.out);
    const bad = i === FAIL && frame < RUNS.okAt;
    const col = bad ? C.red : L.accent;
    out.push(<circle key={`h${i}`} cx={s.x} cy={s.y} r={(34 + 10 * lit) * s.k} fill={alpha(col, 0.16 * lit)} stroke="none" />);
    out.push(<circle key={`n${i}`} cx={s.x} cy={s.y} r={15 * s.k} fill={lit > 0 ? col : '#0c0f11'} stroke={alpha(col, 0.7)} strokeWidth={3 * s.k} fillOpacity={lit > 0 ? 0.35 + 0.65 * lit : 1} />);
  });
  return (
    <svg width={1920} height={1080} style={{ position: 'absolute', inset: 0 }}>
      <g stroke={alpha(L.accent, 0.8)} fill="none" strokeLinecap="round">{out}</g>
    </svg>
  );
};

const Pool: React.FC<{ cam: Cam; i: number; on: number; color: string }> = ({ cam, i, on, color }) => {
  if (on < 0.02) return null;
  const q = project(cam, [i * GAP, RAIL_Y, 0]);
  if (q.z > PERSP - 200) return null;
  const s = toScreen(q);
  const w = 1700 * s.k, h = 300 * s.k;
  return (
    <div style={{
      position: 'absolute', left: s.x - w / 2, top: s.y - h / 2, width: w, height: h, borderRadius: '50%',
      background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha(color, 0.3 * on)} 0%, ${alpha(color, 0.1 * on)} 46%, ${alpha(color, 0)} 72%)`,
    }} />
  );
};

const Icon: React.FC<{ kind: 'ok' | 'fail' | 'queued' | 'running'; size: number; color: string; frame: number }> = ({ kind, size, color, frame }) => (
  <svg width={size} height={size} viewBox="0 0 48 48" style={{ flex: 'none' }}>
    {kind === 'ok' && <><circle cx={24} cy={24} r={22} fill={color} /><path d="M13 25 L21 33 L35 16" fill="none" stroke={L.onAccent} strokeWidth={5.5} strokeLinecap="round" strokeLinejoin="round" /></>}
    {kind === 'fail' && <><circle cx={24} cy={24} r={22} fill={color} /><path d="M16 16 L32 32 M32 16 L16 32" fill="none" stroke="#2a0705" strokeWidth={5.5} strokeLinecap="round" /></>}
    {kind === 'queued' && <><circle cx={24} cy={24} r={20} fill="none" stroke={color} strokeWidth={4.5} /><path d="M24 12 L24 24 L32 29" fill="none" stroke={color} strokeWidth={4.5} strokeLinecap="round" strokeLinejoin="round" /></>}
    {kind === 'running' && (
      <g transform={`rotate(${(frame * 24) % 360} 24 24)`}>
        <circle cx={24} cy={24} r={19} fill="none" stroke={alpha(color, 0.22)} strokeWidth={5.5} />
        <path d="M24 5 A19 19 0 0 1 43 24" fill="none" stroke={color} strokeWidth={5.5} strokeLinecap="round" />
      </g>
    )}
  </svg>
);

type State = { kind: 'ok' | 'fail' | 'queued' | 'running'; word: string; color: string; attempt: string; note?: string };
const stateOf = (i: number, frame: number): State => {
  if (i !== FAIL) return { kind: 'ok', word: 'succeeded', color: L.accent, attempt: 'attempt 1 of 4' };
  if (frame < RUNS.queuedAt) return { kind: 'fail', word: 'attempt 1 failed', color: C.red, attempt: 'attempt 1 of 4' };
  if (frame < RUNS.retryAt) return { kind: 'queued', word: 'queued', color: C.amber, attempt: 'attempt 1 of 4', note: 'retry delay' };
  if (frame < RUNS.okAt) return { kind: 'running', word: 'running', color: C.white, attempt: 'attempt 2 of 4' };
  return { kind: 'ok', word: 'succeeded', color: L.accent, attempt: 'attempt 2 of 4' };
};

type LogLine = { text: string; at: number; color?: string };
const logsOf = (i: number): LogLine[] => {
  if (i !== FAIL) return [{ text: `Stored files: ${ROWS[i]}`, at: -1 }];
  return [
    { text: 'OSError: [Errno 5] Input/output error', at: RUNS.failAt + 3, color: C.red },
    { text: `Stored files: ${ROWS[i]}`, at: RUNS.logAt },
  ];
};

const Card: React.FC<{ i: number; frame: number }> = ({ i, frame }) => {
  const st = stateOf(i, frame);
  const hero = i === FAIL;
  const live = hero && frame >= RUNS.retryAt && frame < RUNS.okAt;
  const okPop = hero ? ramp(frame, RUNS.okAt, 14, EASE.overshoot) : 1;
  const okGlow = hero && frame >= RUNS.okAt ? 1 - ramp(frame, RUNS.okAt, 30, EASE.out) : 0;
  const failGlow = hero && frame < RUNS.queuedAt ? 1 : 0;
  const edge = failGlow ? C.red : '#c9f1ff';
  return (
    <div style={{
      position: 'absolute', left: 0, top: 0, width: CW, height: CH, zoom: ZOOM, borderRadius: 26, overflow: 'hidden', fontFamily: MONO,
      background: 'linear-gradient(180deg, #1b2125 0%, #14181b 30%, #0c0e10 100%)',
      boxShadow: `inset 0 0 0 2px ${alpha(edge, failGlow ? 0.55 : 0.12 + 0.3 * okGlow)}, inset 0 2px 0 ${alpha('#ffffff', 0.12)}`,
    }}>
      <div style={{ position: 'absolute', left: 48, right: 48, top: 38, display: 'flex', alignItems: 'baseline', gap: 26, lineHeight: 1 }}>
        <span style={{ fontSize: 44, fontWeight: 700, color: L.ink, letterSpacing: '0.04em' }}>{DAYS[i]}</span>
        <span style={{ fontSize: 40, fontWeight: 500, color: L.ink2 }}>03:00 UTC</span>
        <span style={{ marginLeft: 'auto', fontSize: 38, fontWeight: 500, color: st.attempt === 'attempt 2 of 4' ? L.accent : L.ink3 }}>{st.attempt}</span>
      </div>

      <div style={{
        position: 'absolute', left: 48, top: 112, height: 100, display: 'flex', alignItems: 'center', gap: 24, transformOrigin: '0 50%',
        transform: `scale(${(st.kind === 'ok' ? mix(0.92, 1, okPop) : 1).toFixed(4)})`,
      }}>
        <Icon kind={st.kind} size={72} color={st.color} frame={frame} />
        <span style={{ fontFamily: SANS, fontSize: 84, fontWeight: 600, letterSpacing: '-0.035em', color: st.color, lineHeight: 1 }}>{st.word}</span>
        {st.note && <span style={{ fontSize: 38, fontWeight: 500, color: L.ink2, marginLeft: 12, marginTop: 18 }}>{st.note}</span>}
      </div>

      <div style={{
        position: 'absolute', left: 40, right: 40, top: 240, bottom: 40, borderRadius: 16, background: '#07090a',
        boxShadow: `inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.07)}`, padding: '22px 28px', fontSize: 36, fontWeight: 500, lineHeight: '62px', whiteSpace: 'pre', color: L.ink2,
      }}>
        {logsOf(i).map((ln, k) => {
          if (frame < ln.at) return null;
          const p = ln.at < 0 ? 1 : ramp(frame, ln.at, 5, EASE.out);
          return (
            <div key={k} style={{ color: ln.color ?? (hero ? L.ink : L.ink2), opacity: 0.3 + 0.7 * p, transform: `translateX(${((1 - p) * -10).toFixed(2)}px)` }}>
              <span style={{ color: alpha(L.accent, 0.55) }}>{'› '}</span>{ln.text}
            </div>
          );
        })}
        <div style={{ position: 'absolute', right: 24, bottom: 20, display: 'flex', alignItems: 'center', gap: 10, fontSize: 32, lineHeight: 1, color: live ? L.accent : L.ink3 }}>
          {live && <div style={{ width: 12, height: 12, borderRadius: 6, background: L.accent, opacity: Math.floor(frame / 5) % 2 ? 1 : 0.35 }} />}
          {live ? 'logs · live' : 'logs'}
        </div>
      </div>
    </div>
  );
};

const Caption: React.FC<{ frame: number }> = ({ frame }) => {
  const p = ramp(frame, RUNS.captionAt, 12, EASE.out);
  if (p <= 0) return null;
  return (
    <div style={{
      position: 'absolute', left: 0, right: 0, top: 946, textAlign: 'center', fontFamily: SANS, fontSize: 76, fontWeight: 600, letterSpacing: '-0.035em', lineHeight: 1,
      color: C.white, opacity: p, transform: `translateY(${((1 - p) * 30).toFixed(2)}px)`,
    }}>
      <span style={{ color: C.cyan }}>Retried on its own.</span> Nobody awake.
    </div>
  );
};

export const Runs: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const cam = camAt(frame, dur);
  const a = camAt(frame - 0.5, dur), b = camAt(frame + 0.5, dur);
  const kS = PERSP / (PERSP + cam.pull);
  const vx = -(b.x - a.x) * kS;
  const whip = frame >= dur - 5;
  const world = `translateZ(${(-cam.pull).toFixed(2)}px) rotateX(${cam.tilt.toFixed(3)}deg) rotateY(${cam.yaw.toFixed(3)}deg) translate3d(${(-cam.x).toFixed(2)}px,${(-cam.y).toFixed(2)}px,${(-cam.z).toFixed(2)}px)`;
  const inFade = ramp(frame, 0, 5, EASE.out);

  return (
    <AbsoluteFill style={{ background: L.bg[2] }}>
      <Stage look={L} keyLight={{ x: 0.6, y: -0.08 }} fill={{ x: 0.12, y: 1.0 }} horizon={0.5} intensity={1} breathe={0.4}>
        <Rail cam={cam} frame={frame} />
        {DAYS.map((_, i) => {
          const on = ramp(frame, RUNS.pop[i], 10, EASE.out);
          const bad = i === FAIL && frame < RUNS.okAt;
          return <Pool key={i} cam={cam} i={i} on={on * (i === FAIL ? 1 : 0.6)} color={bad ? (frame < RUNS.queuedAt ? C.red : C.amber) : L.accent} />;
        })}
        <Dust look={L} count={34} seed={11} drift={0.35} opacity={0.4} color="#9fdcf0" />
      </Stage>
      <SpeedBlur vx={whip ? vx : 0} vy={0} amount={0.028} max={14}>
        <div style={{ position: 'absolute', inset: 0, perspective: PERSP, overflow: 'hidden', opacity: inFade }}>
          <div style={{ position: 'absolute', left: 960, top: 540, width: 0, height: 0, transformStyle: 'preserve-3d', transform: world }}>
            {DAYS.map((d, i) => {
              const pop = RUNS.pop[i];
              if (frame < pop - 1) return null;
              const s = spring({ frame: frame - pop, fps: 30, config: { damping: 12, stiffness: 170, mass: 0.9 }, durationInFrames: 26 });
              const focus = i === FAIL ? 1 : 1 - 0.55 * cam.near;
              return (
                <React.Fragment key={i}>
                  <div style={{
                    position: 'absolute', left: -700, top: -H / 2 - 400, width: 1400, textAlign: 'center', whiteSpace: 'nowrap',
                    transform: `translate3d(${i * GAP}px,0px,-520px)`,
                    fontFamily: SANS, fontSize: 520, fontWeight: 700, lineHeight: 1, letterSpacing: '-0.04em',
                    color: 'transparent', WebkitTextStroke: `2.5px ${alpha(L.accent, 0.26 * Math.min(1, s) * (1 - 0.6 * cam.near))}`,
                  }}>{d}</div>
                  <div style={{
                    position: 'absolute', left: -2, top: H / 2, width: 4, height: RAIL_Y - H / 2, background: alpha(L.accent, 0.5),
                    transform: `translate3d(${i * GAP}px,0px,0px) scaleY(${Math.min(1, s).toFixed(4)})`, transformOrigin: '50% 100%',
                  }} />
                  <div style={{
                    position: 'absolute', left: -W / 2, top: -H / 2, width: W, height: H, borderRadius: 26 * ZOOM,
                    transform: `translate3d(${i * GAP}px,0px,0px) scaleY(${s.toFixed(4)})`, transformOrigin: '50% 100%',
                    boxShadow: `0 50px 120px ${alpha('#000000', 0.7)}, 0 0 0 1px ${alpha('#000000', 0.4)}`,
                    opacity: Math.min(1, s * 1.5) * (0.6 + 0.4 * focus),
                  }}>
                    <Card i={i} frame={frame} />
                  </div>
                </React.Fragment>
              );
            })}
          </div>
        </div>
      </SpeedBlur>
      <Lockup size={36} style={{ position: 'absolute', left: 72, top: 56, opacity: inFade }} />
      <Caption frame={frame} />
    </AbsoluteFill>
  );
};
