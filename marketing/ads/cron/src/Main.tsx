import React from 'react';
import { AbsoluteFill, Audio, Sequence, staticFile } from 'remotion';
import { SFX, SHOTS } from './timeline';
import { Hook } from './shots/Hook';
import { Code } from './shots/Code';
import { Runs } from './shots/Runs';
import { Outro } from './shots/Outro';
import { C } from './theme';

const SFX_GAIN = 1;

export const Main: React.FC = () => (
  <AbsoluteFill style={{ background: C.black }}>
    <Sequence from={SHOTS.hook.from} durationInFrames={SHOTS.hook.dur}><Hook dur={SHOTS.hook.dur} /></Sequence>
    <Sequence from={SHOTS.code.from} durationInFrames={SHOTS.code.dur}><Code dur={SHOTS.code.dur} /></Sequence>
    <Sequence from={SHOTS.runs.from} durationInFrames={SHOTS.runs.dur}><Runs dur={SHOTS.runs.dur} /></Sequence>
    <Sequence from={SHOTS.outro.from} durationInFrames={SHOTS.outro.dur}><Outro dur={SHOTS.outro.dur} /></Sequence>

    {SFX.map((s, i) => (
      <Sequence key={i} from={s.from} durationInFrames={s.durationInFrames ?? 60} layout="none">
        <Audio src={staticFile(`audio/sfx/${s.src}`)} volume={s.volume * SFX_GAIN} trimBefore={s.startFrom ?? 0} playbackRate={s.rate ?? 1} />
      </Sequence>
    ))}
  </AbsoluteFill>
);
