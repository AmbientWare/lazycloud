export const FPS = 30;

export const HOOK_DUR = 100;
export const STAGE_DUR = 252;
export const OUTRO_DUR = 102;
export const TOTAL = HOOK_DUR + STAGE_DUR + OUTRO_DUR;
export const SHOTS = {
  hook: { from: 0, dur: HOOK_DUR },
  stage: { from: HOOK_DUR, dur: STAGE_DUR },
  outro: { from: HOOK_DUR + STAGE_DUR, dur: OUTRO_DUR },
} as const;

export const HOOK = { typeAt: 14, perChar: 0.9, stop: 36, line2: 36, zoom: 8 };

export const STAGE = {
  hl: [8, 20],
  fly: [68, 84] as const,
  seal: 84,
  chip: [86, 106] as const,
  run: 106,
  enter: 119,
  pass: 144,
  idle: 180,
  gone: [228, 244] as const,
};

export const OUTRO = { land: 8, shiftEnd: 15, word: 9, tagline: 12, url: 20, settled: 28 };

const OUTPUT_AUDIO_OFFSET_F = 1.28; // Remotion 4 + AAC 48k mp4 (video-shotcraft sound-design 4.6)
const PEAK_F: Record<string, number> = { 'seal.mp3': 12.5, 'lock.mp3': 8 };
const at = (targetPeakF: number, src: string) => Math.max(0, Math.round(targetPeakF - (PEAK_F[src] ?? 0) - OUTPUT_AUDIO_OFFSET_F));

export type Sfx = { from: number; src: string; volume: number; durationInFrames?: number; startFrom?: number };
const S = SHOTS.stage.from, O = SHOTS.outro.from;
export const SFX: Sfx[] = [
  { from: HOOK.typeAt, src: 'typing.mp3', volume: 1.3, durationInFrames: 17 },
  { from: S + STAGE.run, src: 'typing-in.mp3', volume: 1.3, durationInFrames: 13, startFrom: 9 },
  { from: 0, src: 'whoosh-short.mp3', volume: 0.22, durationInFrames: 17 },
  { from: HOOK.stop - 1, src: 'stop.mp3', volume: 0.45, durationInFrames: 10 },
  { from: HOOK_DUR - HOOK.zoom - 3, src: 'whoosh.mp3', volume: 0.3, durationInFrames: 17 },
  { from: at(S + STAGE.seal, 'seal.mp3'), src: 'seal.mp3', volume: 1.25, durationInFrames: 40 },
  { from: at(S + STAGE.seal + 9, 'lock.mp3'), src: 'lock.mp3', volume: 0.3, durationInFrames: 28 },
  { from: S + STAGE.pass - 1, src: 'click.mp3', volume: 0.9, durationInFrames: 11 },
  { from: O + OUTRO.url + 2, src: 'click-soft.mp3', volume: 0.7, durationInFrames: 11 },
];

export const BED_VOLUME = 0.4;
export const MUSIC_VOLUME = 0.38;
