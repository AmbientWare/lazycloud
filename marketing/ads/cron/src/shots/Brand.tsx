import React from 'react';
import { Img, staticFile } from 'remotion';
import { C, SANS } from '../theme';

export const Lockup: React.FC<{ size?: number; tone?: 'dark' | 'light'; style?: React.CSSProperties }> = ({ size = 40, tone = 'dark', style }) => (
  <div style={{ display: 'flex', alignItems: 'center', gap: size * 0.36, ...style }}>
    <div style={{
      width: size * 1.5, height: size * 1.5, borderRadius: size * 0.34, display: 'flex', alignItems: 'center', justifyContent: 'center',
      background: tone === 'light' ? C.black : 'transparent',
    }}>
      <Img src={staticFile('brand/lazycloud.png')} style={{ width: size * (tone === 'light' ? 1.12 : 1.5), height: size * (tone === 'light' ? 1.12 : 1.5) }} />
    </div>
    <span style={{ fontFamily: SANS, fontWeight: 600, fontSize: size, letterSpacing: '-0.025em', color: tone === 'light' ? C.black : C.white, lineHeight: 1 }}>LazyCloud</span>
  </div>
);
