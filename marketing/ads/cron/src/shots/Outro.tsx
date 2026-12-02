import React from 'react';
import { AbsoluteFill, Img, staticFile, useCurrentFrame } from 'remotion';
import { EASE, Grain, Vignette, mix, ramp } from '../lib/Polish';
import { alpha } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { OUTRO } from '../timeline';

const MARK = 128;
const GAP = 30;
const TEXT_W = 594;
const LEFT = 960 - (MARK + GAP + TEXT_W) / 2;
const CY = 300;
const WORD = 'LazyCloud';

const Rise: React.FC<{ at: number; top: number; children: React.ReactNode; dy?: number }> = ({ at, top, children, dy = 26 }) => {
  const f = useCurrentFrame();
  const p = ramp(f, at, 10, EASE.out);
  return (
    <div style={{
      position: 'absolute', left: 0, right: 0, top, display: 'flex', justifyContent: 'center', opacity: p,
      transform: `translateY(${((1 - p) * dy).toFixed(2)}px)`,
    }}>{children}</div>
  );
};

export const Outro: React.FC<{ dur: number }> = ({ dur }) => {
  const f = useCurrentFrame();
  const land = ramp(f, 0, OUTRO.land, EASE.snappy);
  const wave = ramp(f, OUTRO.land - 1, 20, EASE.out);
  const push = 1 + 0.018 * ramp(f, OUTRO.settled, dur - OUTRO.settled, EASE.smooth);
  const mx = LEFT + MARK / 2;

  return (
    <AbsoluteFill style={{ background: `linear-gradient(180deg, ${DARK.bg[0]} 0%, ${DARK.bg[1]} 60%, ${DARK.bg[2]} 100%)` }}>
      <Vignette strength={0.55} inner={0.4} color="#000000" />
      <Grain opacity={0.07} blend="soft-light" />
      <div style={{ position: 'absolute', inset: 0, transform: `scale(${push.toFixed(5)})`, transformOrigin: '960px 520px' }}>
        <div style={{
          position: 'absolute', left: 960 - 760, top: CY - 420, width: 1520, height: 840, borderRadius: '50%', opacity: 0.55,
          background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha(C.cyan, 0.26)} 0%, ${alpha(C.cyan, 0.08)} 40%, ${alpha(C.cyan, 0)} 70%)`,
        }} />
        {wave > 0 && wave < 1 && (
          <div style={{
            position: 'absolute', left: mx - mix(70, 300, wave), top: CY - mix(70, 300, wave), width: mix(140, 600, wave), height: mix(140, 600, wave),
            borderRadius: '50%', boxSizing: 'border-box', border: `${mix(4, 1, wave).toFixed(2)}px solid ${alpha('#dff6ff', 0.55 * (1 - wave))}`,
          }} />
        )}
        <Img src={staticFile('brand/lazycloud.png')} style={{
          position: 'absolute', left: mx - MARK / 2, top: CY - MARK / 2, width: MARK, height: MARK, transform: `scale(${mix(1.35, 1, land).toFixed(4)})`,
        }} />
        <div style={{
          position: 'absolute', left: LEFT + MARK + GAP, top: CY - 80, height: 160, display: 'flex', alignItems: 'center',
          fontFamily: SANS, fontWeight: 600, fontSize: 124, letterSpacing: '-0.03em', color: C.white, lineHeight: 1, whiteSpace: 'pre',
        }}>
          {[...WORD].map((ch, i) => {
            const p = ramp(f, OUTRO.letters + i * 0.6, 8, EASE.out);
            return (
              <span key={i} style={{
                display: 'inline-block', opacity: p, transform: `translateX(${((1 - p) * 28).toFixed(2)}px)`,
              }}>{ch}</span>
            );
          })}
        </div>

        <Rise at={OUTRO.tagline} top={CY + 126}>
          <div style={{ fontFamily: SANS, fontWeight: 600, fontSize: 88, letterSpacing: '-0.035em', lineHeight: 1, color: C.white, whiteSpace: 'nowrap' }}>
            Crons in <span style={{ color: C.cyan }}>one line</span> of Python.
          </div>
        </Rise>

        <Rise at={OUTRO.url} top={CY + 268} dy={18}>
          <div style={{
            fontFamily: MONO, fontWeight: 500, fontSize: 88, color: C.cyan, padding: '30px 60px', borderRadius: 28, lineHeight: 1,
            background: alpha(C.cyan, 0.08), boxShadow: `inset 0 0 0 3px ${alpha(C.cyan, 0.45)}`,
          }}>lazycloud.dev</div>
        </Rise>

        <div style={{ position: 'absolute', left: 960 - 270, top: CY + 480, width: 540, height: 24 }}>
          <div style={{ position: 'absolute', left: 0, right: 0, top: 11, height: 2, background: alpha(C.cyan, 0.3), transform: `scaleX(${ramp(f, OUTRO.url, 14, EASE.out).toFixed(4)})` }} />
          {Array.from({ length: 7 }, (_, i) => {
            const p = ramp(f, OUTRO.url + 2 + i * 2, 8, EASE.overshoot);
            return <div key={i} style={{ position: 'absolute', left: i * 90 - 8, top: 4, width: 16, height: 16, borderRadius: 8, background: C.cyan, opacity: Math.min(1, p), transform: `scale(${p.toFixed(3)})`, boxShadow: `0 0 14px ${alpha(C.cyan, 0.6)}` }} />;
          })}
        </div>
      </div>
    </AbsoluteFill>
  );
};
