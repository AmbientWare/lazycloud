import { continueRender, delayRender, staticFile } from 'remotion';
import type { Look } from './lib/Look';

const font = (family: string, file: string) => {
  const handle = delayRender(`font ${family}`);
  const face = new FontFace(family, `url(${staticFile(file)}) format('woff2')`, { weight: '100 900' });
  face.load().then(() => {
    document.fonts.add(face);
    continueRender(handle);
  });
  return family;
};

export const SANS = `${font('Instrument Sans', 'fonts/InstrumentSans.woff2')}, sans-serif`;
export const MONO = `${font('JetBrains Mono', 'fonts/JetBrainsMono.woff2')}, Menlo, monospace`;

export const C = { black: '#101010', white: '#f2f2f2', cyan: '#76d6f5', red: '#ff6b5e', amber: '#e8c170' };

export const DARK: Look = {
  name: 'midnight', dark: true, bg: ['#14191d', '#0c0f11', '#070809'], light: '#2f6679',
  surface: '#14181b', surface2: '#1b2125', line: 'rgba(118,214,245,0.12)',
  ink: C.white, ink2: '#a9b3b8', ink3: '#5d686e', accent: C.cyan, accent2: '#1d4656', onAccent: '#06161c', shadow: '#000000',
};

export const LIGHT: Look = {
  name: 'paper', dark: false, bg: ['#f7f7f5', '#f2f2f2', '#e8e9e8'], light: '#ffffff',
  surface: '#ffffff', surface2: '#ecedec', line: 'rgba(16,16,16,0.14)',
  ink: C.black, ink2: '#55595b', ink3: '#8e9395', accent: C.cyan, accent2: '#76d6f5', onAccent: C.black, shadow: '#1a2226',
};
