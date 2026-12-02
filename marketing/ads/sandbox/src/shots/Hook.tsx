import React from 'react';
import { AbsoluteFill, useCurrentFrame } from 'remotion';
import { Stage, alpha } from '../lib/Look';
import { EASE, mix, ramp } from '../lib/Polish';
import { C, LIGHT, MONO, SANS } from '../theme';
import { HOOK } from '../timeline';
import { Lockup } from './Brand';

const L = LIGHT;
const LEFT = 168;
const STOP_RED = '#ff6a5c';
const CMD = 'rm -rf ~/projects';
const CARD = { top: 428, h: 290 };

const Word: React.FC<{ w: string; at: number }> = ({ w, at }) => {
  const frame = useCurrentFrame();
  const p = ramp(frame, at, 11, EASE.out);
  return (
    <span style={{ position: 'relative', display: 'inline-block', overflow: 'hidden', padding: '0 0.04em' }}>
      <span style={{ display: 'inline-block', opacity: Math.min(1, p * 1.6), transform: `translateY(${((1 - p) * 100).toFixed(2)}%)` }}>{w}</span>
    </span>
  );
};

const Line: React.FC<{ words: string[]; top: number; at: number; step?: number; markFrom?: number }> = ({ words, top, at, step = 2, markFrom }) => {
  const frame = useCurrentFrame();
  const cut = markFrom ?? words.length;
  const sweep = ramp(frame, at + cut * step + 3, 14, EASE.snappy);
  return (
    <div style={{
      position: 'absolute', left: LEFT - 4, top, display: 'flex', alignItems: 'baseline', gap: '0.25em', whiteSpace: 'nowrap',
      fontFamily: SANS, fontSize: 112, fontWeight: 600, lineHeight: 1.16, letterSpacing: '-0.045em', color: L.ink,
    }}>
      {words.slice(0, cut).map((w, i) => <Word key={i} w={w} at={at + i * step} />)}
      {cut < words.length && (
        <span style={{ position: 'relative', display: 'inline-flex', alignItems: 'baseline', gap: '0.25em' }}>
          <span style={{ position: 'absolute', left: '-0.06em', right: '-0.1em', top: '0.1em', bottom: '0.04em', background: C.cyan, transform: `scaleX(${sweep.toFixed(4)})`, transformOrigin: '0 50%' }} />
          {words.slice(cut).map((w, i) => <Word key={i} w={w} at={at + (cut + i) * step} />)}
        </span>
      )}
    </div>
  );
};

export const Hook: React.FC<{ dur: number }> = ({ dur }) => {
  const frame = useCurrentFrame();
  const rule = ramp(frame, 0, 20, EASE.snappy);
  const cardIn = ramp(frame, 0, 10, EASE.out);
  const tf = frame - HOOK.typeAt;
  const n = Math.max(0, Math.min(CMD.length, Math.floor(tf / HOOK.perChar)));
  const stopped = frame >= HOOK.stop;
  const sf = frame - HOOK.stop;
  const jolt = stopped ? Math.sin(sf * 1.9) * 16 * Math.exp(-sf / 3.2) : 0;
  const strike = ramp(frame, HOOK.stop, 7, EASE.snappy);
  const badge = ramp(frame, HOOK.stop + 1, 10, EASE.overshoot) * (1 + 0.06 * Math.sin((sf / 16) * Math.PI * 2));
  const caretOn = !stopped && (n < CMD.length || Math.floor(frame / 6) % 2 === 0);
  const z = ramp(frame, dur - HOOK.zoom, HOOK.zoom, EASE.exit);
  const scale = mix(1, 9, z) + 0.035 * ramp(frame, 0, dur, EASE.linear);

  return (
    <AbsoluteFill>
      <Stage look={L} keyLight={{ x: 0.7, y: 0.12 }} fill={null} breathe={0.6} grain={0.06} vignette={0.1}>
        <div style={{ position: 'absolute', inset: 0, background: `radial-gradient(ellipse 46% 50% at 0% 100%, ${alpha(C.cyan, 0.18)}, ${alpha(C.cyan, 0)} 70%)` }} />
      </Stage>
      <div style={{ position: 'absolute', inset: 0, transform: `scale(${scale.toFixed(4)})`, transformOrigin: `1262px ${CARD.top + CARD.h / 2 + 34}px` }}>
        <div style={{ position: 'absolute', left: LEFT, right: LEFT, top: 78, display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
          <Lockup size={46} tone="light" />
          <span style={{ fontFamily: MONO, fontSize: 40, fontWeight: 500, color: L.ink2, opacity: 0.3 + 0.7 * rule }}>lazycloud.dev</span>
        </div>
        <div style={{ position: 'absolute', left: LEFT, top: 172, width: 1920 - LEFT * 2, height: 2, background: alpha(L.ink, 0.22), transform: `scaleX(${rule.toFixed(4)})`, transformOrigin: '0 50%' }} />

        <Line words={['Your', 'agent', 'wants', 'to', 'run', 'code.']} top={234} at={0} step={1.5} />

        <div style={{
          position: 'absolute', left: LEFT, top: CARD.top, width: 1920 - LEFT * 2, height: CARD.h, borderRadius: 24, overflow: 'hidden',
          background: 'linear-gradient(180deg, #171b1e 0%, #0c0f11 100%)', fontFamily: MONO,
          boxShadow: `0 40px 80px -30px ${alpha('#1a2226', 0.55)}, 0 6px 16px ${alpha('#1a2226', 0.18)}, inset 0 0 0 2px ${stopped ? alpha(STOP_RED, 0.55 + 0.3 * Math.cos((sf / 16) * Math.PI * 2)) : alpha('#ffffff', 0.06)}`,
          opacity: cardIn, transform: `translate(${jolt.toFixed(2)}px, ${((1 - cardIn) * 40).toFixed(2)}px)`,
        }}>
          <div style={{ position: 'absolute', left: 0, right: 0, top: 0, height: 68, display: 'flex', alignItems: 'center', padding: '0 30px', gap: 13, borderBottom: `1.5px solid ${alpha('#ffffff', 0.07)}` }}>
            {[0, 1, 2].map((k) => <div key={k} style={{ width: 16, height: 16, borderRadius: 8, background: alpha(C.white, 0.18) }} />)}
            <div style={{ marginLeft: 20, fontSize: 40, fontWeight: 500, color: '#a9b3b8' }}>agent session — your laptop</div>
          </div>
          <div style={{ position: 'absolute', left: 52, top: 130, fontSize: 88, fontWeight: 700, lineHeight: 1, whiteSpace: 'pre', color: stopped ? STOP_RED : C.white }}>
            <span style={{ color: stopped ? alpha(STOP_RED, 0.7) : C.cyan }}>$ </span>
            <span style={{ position: 'relative', display: 'inline-block' }}>
              {CMD.slice(0, n)}
              <span style={{ position: 'absolute', left: -8, right: -8, top: '50%', height: 7, marginTop: -2, borderRadius: 4, background: STOP_RED, transform: `scaleX(${strike.toFixed(4)})`, transformOrigin: '0 50%' }} />
            </span>
            {caretOn && <span style={{ display: 'inline-block', width: '0.58em', height: '1.05em', marginLeft: 6, verticalAlign: '-0.15em', borderRadius: 4, background: C.cyan }} />}
          </div>
          {stopped && (
            <div style={{
              position: 'absolute', right: 48, top: 124, width: 100, height: 100, borderRadius: 18, display: 'flex', alignItems: 'center', justifyContent: 'center',
              background: STOP_RED, color: '#1c0705', fontSize: 60, fontWeight: 700,
              opacity: Math.min(1, badge * 2), transform: `scale(${mix(0.7, 1, badge).toFixed(4)})`,
            }}>
              ✕
            </div>
          )}
        </div>

        <Line words={['Not', 'on', 'your', 'laptop.']} top={776} at={HOOK.line2} step={2} markFrom={2} />
      </div>
      <div style={{ position: 'absolute', inset: 0, background: '#0c0f11', opacity: ramp(frame, dur - 5, 4, EASE.smooth) }} />
    </AbsoluteFill>
  );
};
