import React from 'react';
import { C, SANS } from '../theme';

export const MARK_BLUE = '#67cbff';
export const Mark: React.FC<{ size: number; draw?: number; style?: React.CSSProperties }> = ({ size, draw = 1, style }) => {
  const dash = (from: number, to: number): React.SVGProps<SVGPathElement> => {
    const p = Math.min(1, Math.max(0, (draw - from) / (to - from)));
    return { pathLength: 1, strokeDasharray: 1, strokeDashoffset: 1 - p, opacity: p > 0 ? 1 : 0 };
  };
  return (
    <svg width={size} height={size} viewBox="0 0 128 128" fill="none" stroke={MARK_BLUE} strokeWidth={6.4} strokeLinecap="round" strokeLinejoin="round" style={style}>
      <path d="M37 98 H92 A22.5 22.5 0 0 0 95.5 53.3 A30 30 0 0 0 36.5 53 A22.5 22.5 0 0 0 37 98 Z" {...dash(0, 0.7)} />
      <path d="M41 66.5 Q49.5 78 58 66.5" {...dash(0.55, 0.8)} />
      <path d="M72 66.5 Q80.5 78 89 66.5" {...dash(0.65, 0.9)} />
      <path d="M52 82.5 Q65.5 95 79 82.5" {...dash(0.75, 1)} />
    </svg>
  );
};

export const Lockup: React.FC<{ size?: number; tone?: 'dark' | 'light'; draw?: number; style?: React.CSSProperties }> = ({ size = 40, tone = 'dark', draw = 1, style }) => (
  <div style={{ display: 'flex', alignItems: 'center', gap: size * 0.36, ...style }}>
    <div style={{
      width: size * 1.5, height: size * 1.5, borderRadius: size * 0.34, display: 'flex', alignItems: 'center', justifyContent: 'center',
      background: tone === 'light' ? C.black : 'transparent',
    }}>
      <Mark size={size * (tone === 'light' ? 1.3 : 1.6)} draw={draw} />
    </div>
    <span style={{ fontFamily: SANS, fontWeight: 600, fontSize: size, letterSpacing: '-0.025em', color: tone === 'light' ? C.black : C.white, lineHeight: 1 }}>LazyCloud</span>
  </div>
);
