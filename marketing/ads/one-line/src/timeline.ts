export const FPS = 30;

const S = 84;
const STAGE_DUR = 252;
const O = S + STAGE_DUR;
const OUTRO_DUR = 84;
export const TOTAL = O + OUTRO_DUR;
export const SHOTS = {
  hook: { from: 0, dur: S },
  stage: { from: S, dur: STAGE_DUR },
  outro: { from: O, dur: OUTRO_DUR },
} as const;

export const HOOK = { line1: 1, line2: 18, slam: [12, 28, 42, 54], tip: 62 };

export const STAGE = {
  cardStart: [0, 3, 6, 9], cardDur: 30,
  burst: [31, 36, 41], burstDur: 4,
  fly: [[0, 30], [66, 80], [166, 179]] as const,
  arg: [80, 85, 90],
  termIn: 158,
  type: [[181, 186], [189, 193], [196, 200]] as const,
  enter: 203, resolve: 216,
};

export const OUTRO = { land: 4, lockup: 0, tagline: 2, url: 8, settled: 17 };

const OUTPUT_AUDIO_OFFSET_F = 1.28; // skill's measured value for Remotion 4 + AAC 48k mp4
const PEAK_F: Record<string, number> = {
  'fs-267481.mp3': 2.0, 'fs-267482.mp3': 0.8,
  'hf-click.mp3': 1.7, 'hf-pop.mp3': 3.8,
};
export type Sfx = { from: number; src: string; volume: number; durationInFrames: number; startFrom?: number; rate?: number; fadeOut?: number };
const hit = (target: number, src: string, volume: number, rate = 1, durationInFrames = 40, startFrom = 0, fadeOut = 0): Sfx => ({
  from: Math.max(0, Math.round(target - ((PEAK_F[src] ?? 0) - startFrom) / rate - OUTPUT_AUDIO_OFFSET_F)), src, volume, rate, durationInFrames, startFrom, fadeOut,
});
export const LINE_LANDS = S + STAGE.burst[0];
export const SFX: Sfx[] = [
  hit(HOOK.slam[0], 'fs-267482.mp3', 0.07, 1, 12),
  hit(HOOK.slam[1], 'fs-267481.mp3', 0.06, 0.9, 16),
  hit(S + STAGE.arg[0] + 3, 'hf-click.mp3', 0.2, 1, 12),
  { from: S + STAGE.type[0][0], src: 'hf-typing.mp3', volume: 0.5, durationInFrames: STAGE.type[2][1] - STAGE.type[0][0] + 3, startFrom: 2, fadeOut: 3 },
  hit(S + STAGE.resolve + 1, 'hf-pop.mp3', 0.16, 1, 20),
];
export const MUSIC = { src: 'music.mp3', volume: 0.5 };
