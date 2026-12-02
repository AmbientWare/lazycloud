export const FPS = 30;

export const HOOK = { l1: 0, l2: 26, mark: 46, flood: 67, dur: 75 };

export const STAGE = {
  open: 8, typeAt: 12, bursts: [30, 38, 46, 52] as const, fly: [84, 98] as const,
  cmdAt: 101, enter: 121, live: 136, turn: 160, pull: 226, dur: 254,
};

export const OUTRO = { wipe: 8, mark: 2, word: 4, line: 5, under: 20, url: 20, settled: 30, dur: 92 };

export const SHOTS = {
  hook: { from: 0, dur: HOOK.dur },
  stage: { from: HOOK.dur, dur: STAGE.dur },
  outro: { from: HOOK.dur + STAGE.dur, dur: OUTRO.dur },
} as const;
export const TOTAL = HOOK.dur + STAGE.dur + OUTRO.dur;

export type Sfx = { from: number; src: string; volume: number; dur: number; trim?: number; fadeIn?: number; fadeOut?: number; rate?: number; decay?: number };
const S = SHOTS.stage.from, O = SHOTS.outro.from;
export const SFX: Sfx[] = [
  { from: 0, src: 'drone.mp3', volume: 0.3, dur: 240 },
  { from: 195, src: 'drone.mp3', volume: 0.3, dur: TOTAL - 195 },
  { from: 360, src: 'drone.mp3', volume: 0.3, dur: TOTAL - 360, fadeOut: 12 },
  { from: HOOK.l1, src: 'whoosh.mp3', volume: 0.4, dur: 17 },
  { from: HOOK.l2 + 4, src: 'click-soft.mp3', volume: 0.4, dur: 11 },
  { from: HOOK.flood - 2, src: 'whoosh.mp3', volume: 0.35, dur: 17, rate: 1.15 },
  { from: S + STAGE.typeAt, src: 'typing.mp3', volume: 0.8, dur: 13 },
  ...STAGE.bursts.map((b, i) => ({ from: S + b, src: 'key-press.mp3', volume: [0.6, 0.5, 0.55, 0.45][i], dur: 12, rate: [1, 1.08, 0.95, 0.9][i] })),
  { from: S + STAGE.cmdAt, src: 'typing.mp3', volume: 0.8, dur: 18, trim: 9 },
  { from: S + STAGE.enter, src: 'key-press.mp3', volume: 0.6, dur: 12 },
  { from: S + STAGE.fly[0] - 2, src: 'whoosh.mp3', volume: 0.35, dur: 17, rate: 0.85 },
  { from: S + STAGE.live - 48, src: 'riser.mp3', volume: 0.5, dur: 50, trim: 60, fadeIn: 10, fadeOut: 3 },
  { from: S + STAGE.live, src: 'impact-bass-1.mp3', volume: 0.55, dur: 114, rate: 0.55, decay: 10, fadeOut: 50 },
  { from: O - 1, src: 'whoosh.mp3', volume: 0.3, dur: 17, rate: 1.3 },
  { from: O + OUTRO.url + 6, src: 'click-soft.mp3', volume: 0.4, dur: 11 },
];
