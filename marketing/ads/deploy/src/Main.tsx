import React from 'react';
import { AbsoluteFill, Audio, Sequence, interpolate, staticFile } from 'remotion';
import { SFX, SHOTS } from './timeline';
import { Hook } from './shots/Hook';
import { Stage3D } from './shots/Stage3D';
import { Outro } from './shots/Outro';
import { C } from './theme';

const OUTRO_WIPE = 10;
const clamp = { extrapolateLeft: 'clamp', extrapolateRight: 'clamp' } as const;

export const Main: React.FC = () => (
  <AbsoluteFill style={{ background: C.black }}>
    <Sequence from={SHOTS.hook.from} durationInFrames={SHOTS.hook.dur}><Hook dur={SHOTS.hook.dur} /></Sequence>
    <Sequence from={SHOTS.stage.from} durationInFrames={SHOTS.stage.dur + OUTRO_WIPE}><Stage3D /></Sequence>
    <Sequence from={SHOTS.outro.from} durationInFrames={SHOTS.outro.dur}><Outro dur={SHOTS.outro.dur} /></Sequence>
    {SFX.map((s, i) => (
      <Sequence key={i} from={s.from} durationInFrames={s.dur} layout="none">
        <Audio
          src={staticFile(`audio/${s.src}`)}
          trimBefore={s.trim ?? 0}
          playbackRate={s.rate ?? 1}
          volume={(f) => s.volume
            * (s.fadeIn ? interpolate(f, [0, s.fadeIn], [0, 1], clamp) : 1)
            * (s.decay ? (f < 8 ? 1 : Math.max(0.14, Math.exp(-(f - 8) / s.decay))) : 1)
            * (s.fadeOut ? interpolate(f, [s.dur - s.fadeOut, s.dur], [1, 0], clamp) : 1)}
        />
      </Sequence>
    ))}
  </AbsoluteFill>
);
