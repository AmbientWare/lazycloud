import React from 'react';
import { AbsoluteFill, Audio, Sequence, interpolate, staticFile } from 'remotion';
import { D, PAIN, TOTAL, TURN } from './timeline';
import { CHIP_AT, Light } from './shots/Light';
import { Dark } from './shots/Dark';
import { C } from './theme';

const clamp = { extrapolateLeft: 'clamp', extrapolateRight: 'clamp' } as const;
const sfx = (name: string) => staticFile(`audio/sfx/${name}`);
const SHELL = TURN + D.shellAt;

type Hit = { at: number; src: string; vol: number; rate?: number; dur?: number };
const HITS: Hit[] = [
  { at: 0, src: 'whoosh-short.mp3', vol: 0.28 },
  { at: CHIP_AT(0) + 1, src: 'pop.mp3', vol: 0.3, rate: 1.25 },
  ...PAIN.map((p, i) => ({ at: p + 6, src: 'pop.mp3', vol: [0.5, 0.42, 0.5][i], rate: 1 - i * 0.08 })),
  { at: TURN - 3, src: 'whoosh-short.mp3', vol: 0.32, rate: 0.8 },
  { at: TURN + D.bursts[0], src: 'typing.mp3', vol: 0.8, dur: D.bursts[2] + 5 - D.bursts[0] },
  { at: TURN + D.enter, src: 'key-press.mp3', vol: 0.8 },
  { at: SHELL, src: 'click-soft.mp3', vol: 0.6 },
];

export const Main: React.FC = () => (
  <AbsoluteFill style={{ background: C.black }}>
    <Sequence from={0} durationInFrames={TURN}><Light dur={TURN} /></Sequence>
    <Sequence from={TURN} durationInFrames={TOTAL - TURN}><Dark dur={TOTAL - TURN} /></Sequence>
    <Audio src={sfx('drone.mp3')} loop volume={(f) => interpolate(f, [0, 8, PAIN[0], PAIN[0] + 20, TOTAL], [0, 0.1, 0.1, 0.03, 0.03], clamp)} />
    <Sequence from={PAIN[0] - 1} layout="none"><Audio src={staticFile('audio/music.mp3')} volume={0.85} /></Sequence>
    {HITS.map((h, i) => (
      <Sequence key={i} from={h.at} durationInFrames={h.dur ?? 30} layout="none">
        <Audio src={sfx(h.src)} volume={h.vol} playbackRate={h.rate ?? 1} />
      </Sequence>
    ))}
  </AbsoluteFill>
);
