import React from 'react';
import { AbsoluteFill, Audio, Sequence, interpolate, staticFile } from 'remotion';
import { MUSIC, SFX, SHOTS } from './timeline';
import { Hook } from './shots/Hook';
import { StageShot } from './shots/Stage';
import { Outro } from './shots/Outro';
import { Lockup } from './shots/Brand';
import { C } from './theme';

export const Main: React.FC = () => (
  <AbsoluteFill style={{ background: C.black }}>
    <Sequence from={SHOTS.hook.from} durationInFrames={SHOTS.hook.dur}><Hook /></Sequence>
    <Sequence from={SHOTS.stage.from} durationInFrames={SHOTS.stage.dur}>
      <StageShot dur={SHOTS.stage.dur} />
      <Lockup size={36} style={{ position: 'absolute', left: 72, top: 56 }} />
    </Sequence>
    <Sequence from={SHOTS.outro.from} durationInFrames={SHOTS.outro.dur}><Outro dur={SHOTS.outro.dur} /></Sequence>

    <Audio src={staticFile(`audio/${MUSIC.src}`)} volume={MUSIC.volume} />
    {SFX.map((s, i) => (
      <Sequence key={i} from={s.from} durationInFrames={s.durationInFrames} layout="none">
        <Audio
          src={staticFile(`audio/sfx/${s.src}`)}
          volume={(f) => s.volume * (s.fadeOut ? interpolate(f, [s.durationInFrames - s.fadeOut, s.durationInFrames], [1, 0], { extrapolateLeft: 'clamp', extrapolateRight: 'clamp' }) : 1)}
          trimBefore={s.startFrom ?? 0}
          playbackRate={s.rate ?? 1}
        />
      </Sequence>
    ))}
  </AbsoluteFill>
);
