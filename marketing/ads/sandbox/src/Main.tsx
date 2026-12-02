import React from 'react';
import { AbsoluteFill, Audio, Sequence, staticFile } from 'remotion';
import { BED_VOLUME, MUSIC_VOLUME, SFX, SHOTS } from './timeline';
import { Hook } from './shots/Hook';
import { Sandbox } from './shots/Sandbox';
import { Outro } from './shots/Outro';
import { Lockup } from './shots/Brand';
import { C } from './theme';

export const Main: React.FC = () => (
  <AbsoluteFill style={{ background: C.black }}>
    <Sequence from={SHOTS.hook.from} durationInFrames={SHOTS.hook.dur}><Hook dur={SHOTS.hook.dur} /></Sequence>
    <Sequence from={SHOTS.stage.from} durationInFrames={SHOTS.stage.dur}>
      <Sandbox dur={SHOTS.stage.dur} />
      <Lockup size={36} style={{ position: 'absolute', left: 72, top: 56 }} />
    </Sequence>
    <Sequence from={SHOTS.outro.from} durationInFrames={SHOTS.outro.dur}><Outro dur={SHOTS.outro.dur} /></Sequence>

    <Audio src={staticFile('audio/sfx/bed.mp3')} volume={BED_VOLUME} />
    <Audio src={staticFile('audio/sfx/music.mp3')} volume={MUSIC_VOLUME} />
    {SFX.map((s, i) => (
      <Sequence key={i} from={s.from} durationInFrames={s.durationInFrames ?? 60} layout="none">
        <Audio src={staticFile(`audio/sfx/${s.src}`)} volume={s.volume} trimBefore={s.startFrom ?? 0} />
      </Sequence>
    ))}
  </AbsoluteFill>
);
