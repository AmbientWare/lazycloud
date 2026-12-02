import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, SpeedBlur, mix, ramp, softShadow, velocity } from '../lib/Polish';
import { C, LIGHT, MONO } from '../theme';
import { CODE } from '../timeline';
import { Lockup } from './Brand';

const L = LIGHT;
const KW = '#0b6f86';
const STR = '#a8501c';
const FS = 42;
const LH = 66;
const CH = FS * 0.6;
const TYPED = 'cron="0 3 * * *"';

const kw = (s: string) => <span style={{ color: KW }}>{s}</span>;
const str = (s: string) => <span style={{ color: STR }}>{s}</span>;

export const Code: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const flash = 1 - ramp(frame, 0, 6, EASE.out);
  const inP = ramp(frame, 0, 11, EASE.out);
  const b1 = Math.round(5 * ramp(frame, CODE.burst1, 6, EASE.linear));
  const b2 = Math.round(11 * ramp(frame, CODE.burst2, CODE.done - CODE.burst2, EASE.linear));
  const typedN = b1 + b2;
  const typing = (frame >= CODE.burst1 && b1 < 5) || (frame >= CODE.burst2 && b2 < 11);
  const caretOn = typing || Math.floor(frame / 6) % 2 === 0;
  const sweep = ramp(frame, CODE.sweep, 10, EASE.snappy);
  const note = ramp(frame, CODE.comment, 10, EASE.out);
  const push = ramp(frame, 0, dur, EASE.linear);
  const yAt = (f: number) => -1500 * ramp(f, CODE.exit, dur - CODE.exit, EASE.exit);
  const dark = ramp(frame, CODE.exit + 1, dur - CODE.exit - 1, EASE.exit);

  const typed = TYPED.slice(0, typedN);
  const eq = typed.indexOf('=');
  const lines: React.ReactNode[] = [
    <>{kw('import')} os</>,
    <>{kw('from')} lazycloud {kw('import')} App</>,
    null,
    <>app = App({str('"daily_report"')})</>,
    null,
    <>
      @app.function({eq < 0 ? typed : <>{typed.slice(0, eq + 1)}{str(typed.slice(eq + 1))}</>}
      {frame < CODE.sweep + 4 && (
        <span style={{ display: 'inline-block', width: 4, height: '1.12em', margin: '0 -2px', verticalAlign: '-0.2em', background: L.ink, opacity: caretOn ? 1 : 0 }} />
      )}
      )
      <span style={{ color: L.ink2, opacity: note }}>{'  # daily, 03:00 UTC'}</span>
    </>,
    <>{kw('def')} nightly_report() -&gt; dict[str, int]:</>,
    <>{'    '}files = len(os.listdir({str('"/tmp"')}))</>,
    <>{'    '}print({kw('f')}{str('"Stored files: {files}"')}, flush={kw('True')})</>,
    <>{'    '}{kw('return')} {'{'}{str('"files"')}: files{'}'}</>,
  ];
  const HERO = 5;

  return (
    <AbsoluteFill>
      <Stage look={L} keyLight={{ x: 0.3, y: 0.14 }} fill={null} breathe={0.6} grain={0.06} vignette={0.1}>
        <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 44% 54% at 100% 100%, ${alpha(C.cyan, 0.22)}, ${alpha(C.cyan, 0)} 70%)` }} />
      </Stage>
      <SpeedBlur vx={0} vy={velocity(yAt, frame)} amount={0.16} max={30}>
        <div style={{ position: 'absolute', inset: 0, transform: `translateY(${yAt(frame).toFixed(1)}px)` }}>
          <Lockup size={40} tone="light" style={{ position: 'absolute', left: 72, top: 56 }} />
          <div style={{ position: 'absolute', inset: 0, perspective: 2200, perspectiveOrigin: '960px 540px' }}>
            <div style={{
              position: 'absolute', left: 210, top: 166, width: 1500, height: 768, borderRadius: 22, overflow: 'hidden',
              background: '#ffffff', boxShadow: `inset 0 0 0 1.5px ${alpha(L.ink, 0.1)}, ${softShadow(40, { color: L.shadow, strength: 1.2 })}`,
              opacity: Math.min(1, inP * 1.6), transformOrigin: '50% 100%',
              transform: `translateY(${((1 - inP) * 90).toFixed(2)}px) rotateX(${((1 - inP) * 12).toFixed(3)}deg) scale(${mix(1, 1.035, push).toFixed(5)})`,
            }}>
              <div style={{ height: 64, display: 'flex', alignItems: 'center', gap: 12, padding: '0 28px', background: L.surface2, boxShadow: `inset 0 -1.5px 0 ${alpha(L.ink, 0.08)}` }}>
                {[0, 1, 2].map((k) => <div key={k} style={{ width: 15, height: 15, borderRadius: 8, background: alpha(L.ink, 0.16) }} />)}
                <div style={{ marginLeft: 18, fontFamily: MONO, fontSize: 30, fontWeight: 500, color: L.ink2 }}>daily_report.py</div>
              </div>
              <div style={{ position: 'absolute', left: 0, right: 0, top: 64 + 24, fontFamily: MONO, fontSize: FS, fontWeight: 500, color: L.ink, whiteSpace: 'pre', fontVariantLigatures: 'none' }}>
                <div style={{
                  position: 'absolute', left: 104, top: HERO * LH + 4, height: LH - 8, width: (14 + TYPED.length + 1) * CH + 20, borderRadius: 8,
                  background: alpha(C.cyan, 0.42), transform: `scaleX(${sweep.toFixed(4)})`, transformOrigin: '0 50%',
                }} />
                {lines.map((ln, i) => (
                  <div key={i} style={{ position: 'absolute', left: 0, top: i * LH, height: LH, lineHeight: `${LH}px`, display: 'flex' }}>
                    <span style={{ width: 86, textAlign: 'right', color: alpha(L.ink, 0.28), fontSize: 30 }}>{i + 1}</span>
                    <span style={{ marginLeft: 28, fontWeight: i === HERO ? 700 : 500 }}>{ln}</span>
                  </div>
                ))}
              </div>
            </div>
          </div>
        </div>
      </SpeedBlur>
      {flash > 0 && <div style={{ position: 'absolute', inset: 0, background: '#f7f7f5', opacity: flash }} />}
      {dark > 0 && <div style={{ position: 'absolute', inset: 0, background: '#070809', opacity: dark }} />}
    </AbsoluteFill>
  );
};
