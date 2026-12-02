export const FPS = 30;

export const SHOTS = {
  hook: { from: 0, dur: 75 },
  code: { from: 75, dur: 87 },
  runs: { from: 162, dur: 174 },
  outro: { from: 336, dur: 84 },
} as const;
export const TOTAL = 420;

export const HOOK = { flip: 6, line1: 10, line2: 32, bloom: SHOTS.hook.dur - 6 };

export const CODE = { burst1: 14, burst2: 25, done: 36, sweep: 39, comment: 44, exit: SHOTS.code.dur - 8 };

export const RUNS = {
  pop: [2, 14, 26, 38],
  failAt: 38,
  queuedAt: 71,
  retryAt: 98,
  logAt: 110,
  okAt: 138,
  captionAt: 100,
};

export const OUTRO = { land: 3, letters: -4, tagline: 3, url: 9, settled: 18 };

const OUTPUT_AUDIO_OFFSET_F = 1.28; // Remotion 4 + AAC 48k mp4, as measured by the skill
const at = (target: number, lag = 0) => Math.max(0, Math.round(target - lag - OUTPUT_AUDIO_OFFSET_F));

export type Sfx = { from: number; src: string; volume: number; durationInFrames?: number; startFrom?: number; rate?: number };
const K = SHOTS.code.from, R = SHOTS.runs.from;
const MUSIC_AT = 30;
export const SFX: Sfx[] = [
  { from: 0, src: 'bed.mp3', volume: 0.3, durationInFrames: 196 },
  { from: at(HOOK.flip, 1.6), src: 'fs-384701.mp3', volume: 0.2, durationInFrames: 18 },
  { from: at(K - 4), src: 'hf-whoosh.mp3', volume: 0.12, durationInFrames: 17 },
  { from: K + CODE.burst1, src: 'hf-typing.mp3', volume: 0.5, durationInFrames: 7 },
  { from: K + CODE.burst2, src: 'hf-typing.mp3', volume: 0.5, durationInFrames: 12, startFrom: 14 },
  { from: at(K + CODE.sweep), src: 'hf-key-press.mp3', volume: 0.5, durationInFrames: 12 },
  { from: at(R - 4), src: 'hf-whoosh-short.mp3', volume: 0.12, durationInFrames: 19, rate: 0.88 },
  { from: at(R + RUNS.pop[2]), src: 'hf-click-soft.mp3', volume: 0.22, durationInFrames: 11 },
  { from: at(R + RUNS.failAt), src: 'hf-click.mp3', volume: 0.45, durationInFrames: 11, rate: 0.85 },
  { from: at(R + RUNS.retryAt), src: 'hf-pop.mp3', volume: 0.2, durationInFrames: 20 },
  { from: at(MUSIC_AT), src: 'music.mp3', volume: 0.7, durationInFrames: TOTAL - MUSIC_AT + 2 },
];
