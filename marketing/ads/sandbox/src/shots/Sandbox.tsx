import React from 'react';
import { AbsoluteFill, Img, staticFile, useCurrentFrame } from 'remotion';
import { EASE, SpeedBlur, bezier, mix, ramp } from '../lib/Polish';
import { Dust, Stage, alpha, glow } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { STAGE } from '../timeline';

const L = DARK;
const PERSP = 1800;
const FLOOR_Y = 350;
const GENTLE = bezier(0.35, 0, 0.65, 1);

const PANEL = { x: -2000, y: 0, z: 0, ry: 14, w: 1360, bar: 64, h: 706 };
const HL = [
  { x: 337, y: 103, w: 356, h: 81 },
  { x: 366, y: 675, w: 471, h: 81 },
];

const BOX = { w: 900, h: 500, d: 500 };
const CHIP_FROM = { x: -1150, y: 40, z: 60 };
const CHIP_TO = { x: -120, y: -40, z: 8 };

const [FLY0, FLY1] = STAGE.fly;

const camAt = (f: number, dur: number) => {
  const open = ramp(f, 0, 12, EASE.out);
  const fly = ramp(f, FLY0, FLY1 - FLY0, EASE.swift);
  const raw = Math.min(1, Math.max(0, (f - FLY0) / (FLY1 - FLY0)));
  const orbit = ramp(f, FLY1, dur - FLY1, GENTLE);
  const after = ramp(f, STAGE.idle - 10, 26, EASE.smooth);
  const pull =
    420 * (1 - open) + 60 - 90 * ramp(f, 0, FLY0, EASE.linear) + Math.sin(Math.PI * Math.pow(raw, 0.85)) * 760 + 90 * fly
    - 150 * ramp(f, STAGE.chip[0], 40, EASE.smooth)
    + 250 * after;
  return {
    fly, pull,
    x: mix(PANEL.x, 0, fly),
    y: mix(PANEL.y + 22, 40, fly) + 40 * after,
    yaw: mix(8 - PANEL.ry, -20, fly) - 5 * ramp(f, 0, FLY0, EASE.linear) * (1 - fly) + 34 * orbit,
    tilt: mix(-3, -9, fly),
  };
};

const SPIN = ['⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'];
const CMD = 'pytest -q';

const InnerTerminal: React.FC<{ frame: number }> = ({ frame }) => {
  const on = ramp(frame, STAGE.seal - 8, 12, EASE.out);
  const n = Math.max(0, Math.min(CMD.length, Math.floor((frame - STAGE.run) / 1.3)));
  const done = frame >= STAGE.pass;
  const pop = ramp(frame, STAGE.pass, 14, EASE.overshoot);
  const idle = ramp(frame, STAGE.idle + 10, 16, EASE.out);
  const g = ramp(frame, STAGE.pass, 26, EASE.out) * (1 - idle);
  const caret = frame < STAGE.enter && (frame >= STAGE.run || Math.floor(frame / 8) % 2 === 0);
  return (
    <div style={{
      position: 'absolute', left: -380, top: -150, width: 760, height: 290, borderRadius: 20, overflow: 'hidden', fontFamily: MONO,
      opacity: on * (1 - 0.5 * idle), background: 'linear-gradient(180deg, #1b2125 0%, #101416 100%)',
      boxShadow: `inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.16)}, 0 30px 60px ${alpha('#000000', 0.5)}`,
    }}>
      <div style={{ position: 'absolute', left: 0, right: 0, top: 0, height: 78, display: 'flex', alignItems: 'center', padding: '0 28px', gap: 14, borderBottom: `1.5px solid ${alpha('#c9f1ff', 0.08)}` }}>
        <div style={{ width: 14, height: 14, borderRadius: 7, background: idle > 0.5 ? L.ink3 : L.accent }} />
        <div style={{ fontSize: 40, fontWeight: 700, color: L.accent, letterSpacing: '0.02em' }}>sandbox</div>
        <div style={{ marginLeft: 'auto', fontSize: 40, fontWeight: 500, color: L.ink2 }}>isolated container</div>
      </div>
      <div style={{ position: 'absolute', left: 40, top: 114, fontSize: 60, fontWeight: 700, color: L.ink, whiteSpace: 'pre', lineHeight: 1 }}>
        <span style={{ color: L.accent }}>$ </span>
        {CMD.slice(0, n)}
        {caret && <span style={{ display: 'inline-block', width: '0.58em', height: '1.06em', marginLeft: 4, verticalAlign: '-0.16em', borderRadius: 3, background: L.accent }} />}
      </div>
      {frame >= STAGE.enter && (
        <div style={{ position: 'absolute', left: 40, top: 204, fontSize: 60, fontWeight: 700, whiteSpace: 'pre', lineHeight: 1, transformOrigin: 'left center', transform: `scale(${done ? mix(0.92, 1, pop).toFixed(4) : 1})` }}>
          {!done && <span style={{ color: L.ink2, fontWeight: 500 }}>{SPIN[Math.floor((frame - STAGE.enter) * 0.75) % SPIN.length]}</span>}
          {done && <span style={{ color: L.accent, textShadow: glow(L.accent, 0.45 * g) }}>8 passed<span style={{ color: L.ink2, fontWeight: 500, textShadow: 'none' }}> in 0.12s</span></span>}
        </div>
      )}
    </div>
  );
};

const face = (w: number, h: number, t: string, key: string, style: React.CSSProperties) => (
  <div key={key} style={{ position: 'absolute', left: -w / 2, top: -h / 2, width: w, height: h, boxSizing: 'border-box', transform: t, ...style }} />
);

const Panes: React.FC<{ offs: number[]; ps: number[]; edge: number; fill: number; glowA: number }> = ({ offs, ps, edge, fill, glowA }) => {
  const { w, h, d } = BOX;
  const tint = C.cyan;
  const st = (i: number, front = false): React.CSSProperties => ({
    opacity: ps[i],
    background: `linear-gradient(135deg, ${alpha(tint, fill * (front ? 0.45 : 1))} 0%, ${alpha(tint, fill * 0.15)} 48%, ${alpha(tint, fill * (front ? 0.3 : 0.7))} 100%)`,
    boxShadow: `inset 0 0 0 2.5px ${alpha(tint, edge)}, inset 0 0 50px ${alpha(tint, fill * 1.2)}` + (glowA > 0.02 ? `, 0 0 ${(50 * glowA).toFixed(1)}px ${alpha(tint, 0.55 * glowA)}` : ''),
  });
  return (
    <>
      {face(w, h, `rotateY(180deg) translateZ(${d / 2 + offs[0]}px)`, 'back', st(0))}
      {face(w, d, `rotateX(-90deg) translateZ(${h / 2 + offs[1]}px)`, 'bottom', st(1))}
      {face(d, h, `rotateY(-90deg) translateZ(${w / 2 + offs[2]}px)`, 'left', st(2))}
      {face(d, h, `rotateY(90deg) translateZ(${w / 2 + offs[3]}px)`, 'right', st(3))}
      {face(w, d, `rotateX(90deg) translateZ(${h / 2 + offs[4]}px)`, 'top', st(4))}
      {face(w, h, `translateZ(${d / 2 + offs[5]}px)`, 'front', st(5, true))}
    </>
  );
};

export const Sandbox: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const cam = camAt(frame, dur);
  const a = camAt(frame - 0.5, dur), b = camAt(frame + 0.5, dur);
  const kS = PERSP / (PERSP + cam.pull);
  const vx = -(b.x - a.x) * kS;
  const world = `translateZ(${(-cam.pull).toFixed(2)}px) rotateX(${cam.tilt.toFixed(3)}deg) rotateY(${cam.yaw.toFixed(3)}deg) translate3d(${(-cam.x).toFixed(2)}px,${(-cam.y).toFixed(2)}px,0px)`;

  const ps = [0, 1, 2, 3, 4, 5].map((i) => ramp(frame, FLY0 + 3 + i * 1.4, STAGE.seal - (FLY0 + 3 + i * 1.4), EASE.smooth));
  const sealFlash = frame >= STAGE.seal ? 1 - ramp(frame, STAGE.seal, 26, EASE.out) : 0;
  const idle = ramp(frame, STAGE.idle + 10, 16, EASE.out);
  const goneP = ramp(frame, STAGE.gone[0], STAGE.gone[1] - STAGE.gone[0], EASE.anticip);
  const boxS = Math.max(0.0001, 1 - goneP);
  const boxOn = frame < STAGE.gone[1];

  const cp = ramp(frame, STAGE.chip[0], STAGE.chip[1] - STAGE.chip[0], EASE.smooth);
  const chipX = mix(CHIP_FROM.x, CHIP_TO.x, cp);
  const chipA = ramp(frame, STAGE.chip[0], 6, EASE.out) * (1 - ramp(frame, STAGE.chip[1] - 4, 5, EASE.exit));
  const cross = Math.max(0, 1 - Math.abs(chipX + BOX.w / 2) / 150);

  const pool = (boxOn ? 1 : 0) * Math.min(1, ps[5]) * (1 - 0.6 * idle) * (1 - Math.min(1, Math.max(0, goneP)));
  const capP = ramp(frame, STAGE.idle, 10, EASE.out);
  const capOut = ramp(frame, dur - 5, 5, EASE.exit);

  return (
    <AbsoluteFill style={{ background: L.bg[2] }}>
      <Stage look={L} keyLight={{ x: 0.6, y: -0.04 }} fill={{ x: 0.15, y: 1.0 }} horizon={0.5} intensity={1} breathe={0.4}>
        <Dust look={L} count={40} seed={11} drift={0.35} opacity={0.45} color="#9fdcf0" />
      </Stage>
      <SpeedBlur vx={vx} amount={0.14} max={14}>
        <div style={{ position: 'absolute', inset: 0, perspective: PERSP, overflow: 'hidden' }}>
          <div style={{ position: 'absolute', left: 960, top: 540, width: 0, height: 0, transformStyle: 'preserve-3d', transform: world }}>
            <div style={{
              position: 'absolute', left: -1500, top: -1100, width: 3000, height: 2200, transform: `translate3d(0px,${FLOOR_Y}px,0px) rotateX(90deg)`,
              background:
                `radial-gradient(ellipse 34% 30% at 50% 50%, ${alpha(L.accent, 0.3 * pool)} 0%, ${alpha(L.accent, 0)} 100%), ` +
                `repeating-radial-gradient(circle at 50% 50%, ${alpha(L.accent, 0)} 0px, ${alpha(L.accent, 0)} 138px, ${alpha(L.accent, 0.16)} 138px, ${alpha(L.accent, 0.16)} 140px)`,
              WebkitMaskImage: 'radial-gradient(ellipse 50% 50% at 50% 50%, #000 10%, transparent 100%)',
              maskImage: 'radial-gradient(ellipse 50% 50% at 50% 50%, #000 10%, transparent 100%)',
            }} />
            <div style={{
              position: 'absolute', left: -900, top: -500, width: 1800, height: 1000, transform: `translate3d(${PANEL.x}px,${FLOOR_Y}px,0px) rotateX(90deg)`,
              background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha(L.accent, 0.2 * (1 - cam.fly))} 0%, ${alpha(L.accent, 0)} 100%)`,
            }} />

            <div style={{
              position: 'absolute', left: -PANEL.w / 2, top: -(PANEL.h + PANEL.bar) / 2, width: PANEL.w, height: PANEL.h + PANEL.bar,
              transform: `translate3d(${PANEL.x}px,${PANEL.y}px,${PANEL.z}px) rotateY(${PANEL.ry}deg)`, borderRadius: 20, overflow: 'hidden',
              background: '#0b0c10', opacity: 1 - 0.45 * cam.fly,
              boxShadow: `0 50px 120px ${alpha('#000000', 0.7)}, inset 0 0 0 1.5px ${alpha('#c9f1ff', 0.16)}`,
            }}>
              <Img src={staticFile('textures/docs-sandboxes-code.png')} style={{ position: 'absolute', left: 0, top: PANEL.bar, width: PANEL.w, height: 721 }} />
              {HL.map((h, i) => {
                const p = ramp(frame, STAGE.hl[i], 9, EASE.swift);
                return (
                  <div key={i} style={{
                    position: 'absolute', left: h.x, top: h.y, width: h.w, height: h.h, borderRadius: 6,
                    background: alpha(C.cyan, 0.3), boxShadow: `inset 0 -5px 0 ${C.cyan}`, transform: `scaleX(${p.toFixed(4)})`, transformOrigin: '0 50%',
                  }} />
                );
              })}
              <div style={{
                position: 'absolute', left: 0, right: 0, top: 0, height: PANEL.bar, display: 'flex', alignItems: 'center', padding: '0 24px', gap: 11,
                background: '#14181b', boxShadow: `inset 0 -1.5px 0 ${alpha('#c9f1ff', 0.1)}`, fontFamily: MONO, fontSize: 40, fontWeight: 500, color: L.ink2,
              }}>
                {[0, 1, 2].map((k) => <div key={k} style={{ width: 14, height: 14, borderRadius: 7, background: alpha(L.ink, 0.16) }} />)}
                <span style={{ marginLeft: 16 }}>docs.lazycloud.dev/concepts/sandboxes</span>
              </div>
            </div>

            {boxOn && (
              <div style={{ position: 'absolute', left: 0, top: 0, width: 0, height: 0, transformStyle: 'preserve-3d', transform: `scale3d(${boxS.toFixed(4)},${boxS.toFixed(4)},${boxS.toFixed(4)})` }}>
                <Panes
                  offs={ps.map((p) => 560 * (1 - p))}
                  ps={ps.map((p) => Math.min(1, p * 2.2))}
                  edge={Math.min(1, 0.55 + 0.45 * sealFlash - 0.3 * idle)}
                  fill={0.09 + 0.14 * sealFlash + 0.1 * cross - 0.05 * idle}
                  glowA={sealFlash}
                />
                <InnerTerminal frame={frame} />
              </div>
            )}

            {chipA > 0.01 && (
              <div style={{
                position: 'absolute', left: -450, width: 900, top: -48, height: 96, display: 'flex', justifyContent: 'center',
                transform: `translate3d(${chipX.toFixed(2)}px,${mix(CHIP_FROM.y, CHIP_TO.y, cp).toFixed(2)}px,${mix(CHIP_FROM.z, CHIP_TO.z, cp).toFixed(2)}px) scale(${mix(1, 0.85, cp).toFixed(4)})`,
                opacity: chipA,
              }}>
                <div style={{
                  height: 96, padding: '0 32px', borderRadius: 18, display: 'flex', alignItems: 'center', fontFamily: MONO, fontSize: 50, fontWeight: 700,
                  color: L.ink, background: '#10171a', boxShadow: `inset 0 0 0 2px ${C.cyan}, 0 0 40px ${alpha(C.cyan, 0.35)}`, whiteSpace: 'pre',
                }}>instance.run(<span style={{ color: C.cyan }}>"pytest -q"</span>)</div>
              </div>
            )}
          </div>
        </div>
      </SpeedBlur>

      {frame >= STAGE.idle && (
        <div style={{
          position: 'absolute', left: 0, right: 0, top: 902, textAlign: 'center', fontFamily: SANS, fontSize: 76, fontWeight: 600,
          letterSpacing: '-0.035em', lineHeight: 1, color: C.white, opacity: capP * (1 - capOut), transform: `translateY(${((1 - capP) * 34).toFixed(2)}px)`,
        }}>Stops itself when idle.</div>
      )}
    </AbsoluteFill>
  );
};
