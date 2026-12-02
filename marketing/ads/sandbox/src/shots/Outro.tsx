import React from 'react';
import { AbsoluteFill, Img, staticFile, useCurrentFrame } from 'remotion';
import { EASE, Grain, Vignette, mix, ramp } from '../lib/Polish';
import { alpha } from '../lib/Look';
import { C, DARK, MONO, SANS } from '../theme';
import { OUTRO } from '../timeline';

const MARK = 128;
const GAP = 30;
const TEXT_W = 594;
const SHIFT = (GAP + TEXT_W) / 2;
const CY = 380;
const LINE_A = ['Run', 'your', "agent's", 'code'];
const LINE_B = ['in', 'a', 'sandbox.'];

export const Outro: React.FC<{ dur: number }> = ({ dur }) => {
  const f = useCurrentFrame();
  const k = ramp(f, 0, OUTRO.land, EASE.smooth);
  const sq = mix(1500, 150, k);
  const rot = mix(-90, 0, ramp(f, 0, OUTRO.land, EASE.out));
  const markIn = ramp(f, OUTRO.land - 3, 5, EASE.smooth);
  const shift = SHIFT * (1 - ramp(f, OUTRO.land, OUTRO.shiftEnd - OUTRO.land, EASE.smooth));
  const wave = ramp(f, OUTRO.land, 20, EASE.out);
  const wipe = ramp(f, OUTRO.word, 12, EASE.out);
  const push = 1 + 0.018 * ramp(f, OUTRO.settled, dur - OUTRO.settled, EASE.smooth);
  const mx = 960 - (MARK + GAP + TEXT_W) / 2 + MARK / 2 + shift;
  const haloA = 0.55 - 0.2 * ramp(f, OUTRO.land, 20, EASE.out);

  const square = (size: number, deg: number, op: number, w: number, r: number) => (
    <div style={{
      position: 'absolute', left: mx - size / 2, top: CY - size / 2, width: size, height: size, boxSizing: 'border-box', borderRadius: r,
      border: `${w.toFixed(2)}px solid ${alpha('#dff6ff', op)}`, boxShadow: `0 0 ${(w * 5).toFixed(1)}px ${alpha(C.cyan, 0.5 * op)}, inset 0 0 ${(w * 5).toFixed(1)}px ${alpha(C.cyan, 0.3 * op)}`,
      transform: `rotate(${deg.toFixed(2)}deg)`,
    }} />
  );

  return (
    <AbsoluteFill style={{ background: `linear-gradient(180deg, ${DARK.bg[0]} 0%, ${DARK.bg[1]} 60%, ${DARK.bg[2]} 100%)` }}>
      <Vignette strength={0.55} inner={0.4} color="#000000" />
      <Grain opacity={0.07} blend="soft-light" />
      <div style={{ position: 'absolute', inset: 0, transform: `scale(${push.toFixed(5)})`, transformOrigin: '960px 500px' }}>
        <div style={{
          position: 'absolute', left: mx - 420, top: CY - 420, width: 840, height: 840, borderRadius: '50%', opacity: haloA,
          background: `radial-gradient(circle, ${alpha(C.cyan, 0.3)} 0%, ${alpha(C.cyan, 0.09)} 38%, ${alpha(C.cyan, 0)} 70%)`,
        }} />
        {markIn < 1 && square(sq, rot, 1 - markIn, mix(14, 6, k), mix(160, 30, k))}
        {wave > 0 && wave < 1 && square(mix(150, 620, wave), 0, 0.6 * (1 - wave), mix(4, 1, wave), mix(30, 90, wave))}
        {markIn > 0 && (
          <Img src={staticFile('brand/lazycloud.png')} style={{ position: 'absolute', left: mx - MARK / 2, top: CY - MARK / 2, width: MARK, height: MARK, opacity: markIn }} />
        )}

        <div style={{
          position: 'absolute', left: 960 - (MARK + GAP + TEXT_W) / 2 + MARK + GAP, top: CY - 80, height: 160, width: TEXT_W + 20, display: 'flex', alignItems: 'center',
          fontFamily: SANS, fontWeight: 600, fontSize: 124, letterSpacing: '-0.03em', color: C.white, lineHeight: 1, whiteSpace: 'pre',
          clipPath: `inset(0 ${((1 - wipe) * 100).toFixed(2)}% 0 0)`, transform: `translateX(${((1 - wipe) * -24).toFixed(2)}px)`,
        }}>LazyCloud</div>

        <div style={{
          position: 'absolute', left: 0, right: 0, top: CY + 124, display: 'flex', justifyContent: 'center', gap: '0.24em', fontFamily: SANS, fontWeight: 600,
          fontSize: 70, letterSpacing: '-0.035em', lineHeight: 1.15, whiteSpace: 'nowrap',
        }}>
          {[...LINE_A, ...LINE_B].map((w, i) => {
            const p = ramp(f, OUTRO.tagline + i * 1.0, 9, EASE.out);
            return (
              <span key={i} style={{ display: 'inline-block', overflow: 'hidden' }}>
                <span style={{ display: 'inline-block', color: i >= LINE_A.length ? C.cyan : C.white, opacity: Math.min(1, p * 1.5), transform: `translateY(${((1 - p) * 100).toFixed(2)}%)` }}>{w}</span>
              </span>
            );
          })}
        </div>

        {(() => {
          const p = ramp(f, OUTRO.url, 8, EASE.out);
          return (
            <div style={{ position: 'absolute', left: 0, right: 0, top: CY + 258, display: 'flex', justifyContent: 'center', opacity: p, transform: `translateY(${((1 - p) * 18).toFixed(2)}px)` }}>
              <div style={{
                fontFamily: MONO, fontWeight: 700, fontSize: 76, color: C.cyan, padding: '24px 48px', borderRadius: 22, lineHeight: 1,
                background: alpha(C.cyan, 0.08), boxShadow: `inset 0 0 0 2px ${alpha(C.cyan, 0.45)}`,
              }}>lazycloud.dev</div>
            </div>
          );
        })()}
      </div>
    </AbsoluteFill>
  );
};
