import React from 'react';
import { alpha } from '../lib/Look';
import { EASE, mix, ramp } from '../lib/Polish';
import { C, MONO, SANS } from '../theme';

export const PERSP = 1800;
export type Cam = { x: number; y: number; pull: number; yaw: number; tilt: number };
export const scaleOf = (pull: number) => PERSP / (PERSP + pull);
export const pullFor = (scale: number) => PERSP * (1 / scale - 1);
export const worldTransform = (c: Cam) =>
  `translateZ(${(-c.pull).toFixed(2)}px) rotateX(${c.tilt.toFixed(3)}deg) rotateY(${c.yaw.toFixed(3)}deg) translate3d(${(-c.x).toFixed(2)}px,${(-c.y).toFixed(2)}px,0px)`;
export const mixCam = (a: Cam, b: Cam, k: number): Cam => ({
  x: mix(a.x, b.x, k), y: mix(a.y, b.y, k), pull: mix(a.pull, b.pull, k), yaw: mix(a.yaw, b.yaw, k), tilt: mix(a.tilt, b.tilt, k),
});

const F = 72;
const CH = F * 0.6;
const ROW = 112;
export const WIN = { w: 3300, h: 902, pad: 90, head: 100 };
const X0 = -WIN.w / 2 + WIN.pad;
const rowY = (i: number) => -WIN.h / 2 + WIN.head + 70 + ROW / 2 + i * ROW;
export const LINE_Y = rowY(3);

export const DECORATOR = '@app.function(image=Image(python_version="3.12"), cpu=2, memory="4Gi")';
const seg = (s: string) => {
  const a = DECORATOR.indexOf(s);
  return { a, b: a + s.length, x: X0 + a * CH, w: s.length * CH, cx: X0 + (a + s.length / 2) * CH };
};
export const ARGS = [
  { ...seg('image=Image(python_version="3.12")'), label: 'packages + Python version', nudge: 0 },
  { ...seg('cpu=2'), label: 'CPU', nudge: 0 },
  { ...seg('memory="4Gi"'), label: 'memory', nudge: 70 },
];
export const LINE = { x: X0, w: DECORATOR.length * CH, cx: X0 + (DECORATOR.length * CH) / 2 };

export const CARD = { w: 1000, h: 640 };
export const PILE = { x: -5200, y: 0 };
export const FILES = [
  { name: 'Dockerfile', body: ['FROM python:3.12-slim', 'WORKDIR /app', 'COPY requirements.txt .', 'RUN pip install -r requirements.txt', 'COPY . .', 'CMD ["python", "main.py"]'] },
  { name: 'deploy.yaml', body: ['kind: Deployment', 'spec:', '  replicas: 2', '  containers:', '    - image: app:1.4', '      resources:', '        cpu: "2"'] },
  { name: 'main.tf', body: ['resource "instance" "worker" {', '  machine_type = "2cpu-4gb"', '  disk_size_gb = 100', '  network      = "default"', '}'] },
  { name: 'ci.yml', body: ['on: push', 'jobs:', '  deploy:', '    steps:', '      - run: build image', '      - run: push image', '      - run: apply manifest'] },
];
export const pilePos = (i: number) => ({ x: PILE.x - 225 + i * 150, y: PILE.y - 165 + i * 110, z: i * 170 });
const PILE_ROT = { ry: -24, rx: 6 };

export type CardState = {
  on: number;
  drop: number;
  press: number;
  tip: number;
  fly: number;
  squash: number;
};

const FileCard: React.FC<{ i: number; s: CardState; dark: boolean }> = ({ i, s, dark }) => {
  if (s.on <= 0.001) return null;
  const f = FILES[i];
  const p = pilePos(i);
  const x = mix(p.x - 260 * s.drop, LINE.cx, s.fly), y = mix(p.y - 520 * s.drop + 60 * s.tip, LINE_Y, s.fly), z = mix(p.z + 420 * s.drop - s.press, 8, s.fly);
  const sx = mix(1, LINE.w / CARD.w, s.fly), sy = mix(1, 0.13, s.squash);
  const content = 1 - ramp(s.fly, 0.05, 0.3, EASE.linear);
  const bar = ramp(s.fly, 0.1, 0.5, EASE.linear);
  const gone = 1 - ramp(s.fly, 0.86, 0.14, EASE.linear);
  const ink = dark ? C.white : C.black;
  return (
    <div style={{
      position: 'absolute', left: -CARD.w / 2, top: -CARD.h / 2, width: CARD.w, height: CARD.h, borderRadius: 26, overflow: 'hidden',
      transform: `translate3d(${x.toFixed(2)}px,${y.toFixed(2)}px,${z.toFixed(2)}px) rotateY(${(PILE_ROT.ry * (1 - s.fly) - 10 * s.drop).toFixed(3)}deg) rotateX(${((PILE_ROT.rx - 26 * s.tip) * (1 - s.fly) + 14 * s.drop).toFixed(3)}deg) scale(${sx.toFixed(4)},${sy.toFixed(4)})`,
      opacity: Math.min(1, s.on * 1.4) * gone,
      background: dark ? 'linear-gradient(180deg, #1d2428 0%, #151a1d 34%, #0d1012 100%)' : 'linear-gradient(180deg, #ffffff 0%, #fbfbfa 100%)',
      boxShadow: dark
        ? `inset 0 0 0 2px ${alpha('#c9f1ff', 0.14)}, inset 0 2px 0 ${alpha('#ffffff', 0.12)}, 0 40px 90px ${alpha('#000000', 0.6)}`
        : `inset 0 0 0 2px ${alpha(C.black, 0.12)}, 0 2px 4px ${alpha('#1a2226', 0.1)}, 0 34px 70px ${alpha('#1a2226', 0.22)}`,
    }}>
      <div style={{ position: 'absolute', inset: 0, opacity: content }}>
        <div style={{
          position: 'absolute', left: 0, right: 0, top: 0, height: 110, display: 'flex', alignItems: 'center', gap: 22, padding: '0 40px',
          background: dark ? alpha('#ffffff', 0.04) : '#f0f1f0', borderBottom: `2px solid ${alpha(ink, dark ? 0.08 : 0.1)}`,
        }}>
          <div style={{ width: 22, height: 22, borderRadius: 6, background: C.cyan, boxShadow: `inset 0 0 0 2px ${alpha(C.black, 0.25)}` }} />
          <div style={{ fontFamily: MONO, fontWeight: 700, fontSize: 64, color: ink, lineHeight: 1, letterSpacing: '-0.01em' }}>{f.name}</div>
        </div>
        <div style={{ position: 'absolute', left: 44, top: 142, fontFamily: MONO, fontWeight: 500, fontSize: 42, lineHeight: '62px', color: alpha(ink, dark ? 0.7 : 0.72), whiteSpace: 'pre' }}>
          {f.body.map((l, k) => <div key={k}>{l}</div>)}
        </div>
      </div>
      <div style={{ position: 'absolute', inset: 0, background: C.cyan, opacity: bar }} />
    </div>
  );
};

const K = '#8d999f', S_ = '#bfe9f7';
type Tok = [string, string?];
const ROWS: { row: number; toks: Tok[] }[] = [
  { row: 0, toks: [['app = App('], ['"reports"', S_], [')']] },
  { row: 4, toks: [['def ', K], ['summarize(amounts: list[float]) -> Summary:']] },
  { row: 5, toks: [['    '], ['return ', K], ['Summary(total=sum(amounts), mean=sum(amounts) / len(amounts))']] },
];

export type EditorState = {
  open: number;
  line: number;
  flash: number;
  dim: number;
  lit: number[];
  pill: number[];
};

const Editor: React.FC<{ s: EditorState }> = ({ s }) => {
  const base = 1 - 0.68 * s.dim;
  const text: React.CSSProperties = { position: 'absolute', left: WIN.pad, fontFamily: MONO, fontWeight: 500, fontSize: F, lineHeight: `${ROW}px`, height: ROW, whiteSpace: 'pre', color: C.white };
  const top = (row: number) => WIN.head + 70 + row * ROW;
  const runs: { t: string; arg?: number }[] = [];
  let c = 0;
  ARGS.forEach((a, i) => {
    runs.push({ t: DECORATOR.slice(c, a.a) }, { t: DECORATOR.slice(a.a, a.b), arg: i });
    c = a.b;
  });
  runs.push({ t: DECORATOR.slice(c) });
  return (
    <div style={{
      position: 'absolute', left: -WIN.w / 2, top: -WIN.h / 2, width: WIN.w, height: WIN.h, borderRadius: 36, overflow: 'hidden',
      background: 'linear-gradient(180deg, #1b2125 0%, #14181b 30%, #0c0e10 100%)',
      boxShadow: `inset 0 0 0 2.5px ${alpha('#c9f1ff', 0.14)}, inset 0 3px 0 ${alpha('#ffffff', 0.12)}, 0 80px 200px ${alpha('#000000', 0.7)}`,
    }}>
      <div style={{
        position: 'absolute', left: 0, right: 0, top: 0, height: WIN.head, display: 'flex', alignItems: 'center', gap: 22, padding: '0 48px',
        borderBottom: `2.5px solid ${alpha('#c9f1ff', 0.08)}`, background: `linear-gradient(180deg, ${alpha('#ffffff', 0.04)}, ${alpha('#ffffff', 0)})`,
      }}>
        {[0, 1, 2].map((k) => <div key={k} style={{ width: 26, height: 26, borderRadius: 13, background: alpha(C.white, 0.16) }} />)}
        <div style={{ marginLeft: 30, fontFamily: MONO, fontSize: 40, fontWeight: 500, color: '#a9b3b8' }}>reports.py</div>
      </div>

      {ROWS.map(({ row, toks }) => (
        <div key={row} style={{ ...text, top: top(row) - (row >= 4 ? ROW * (1 - s.open) : 0), opacity: base }}>
          {toks.map(([t, col], k) => <span key={k} style={{ color: col }}>{t}</span>)}
        </div>
      ))}

      {s.flash > 0.01 && (
        <div style={{
          position: 'absolute', left: WIN.pad - 30, top: top(3) + 8, width: LINE.w + 60, height: ROW - 16, borderRadius: 16,
          background: alpha(C.cyan, 0.5 * s.flash), boxShadow: `0 0 ${(120 * s.flash).toFixed(1)}px ${alpha(C.cyan, 0.7 * s.flash)}`,
        }} />
      )}
      <div style={{ ...text, top: top(3), clipPath: `inset(-20px ${((1 - s.line) * 100).toFixed(3)}% -20px -20px)` }}>
        {runs.map((r, k) => {
          if (r.arg === undefined) return <span key={k} style={{ opacity: base, color: k === 0 ? C.cyan : undefined }}>{r.t}</span>;
          const lit = s.lit[r.arg];
          return (
            <span key={k} style={{
              opacity: mix(base, 1, lit), borderRadius: 12, background: alpha(C.cyan, 0.2 * lit),
              boxShadow: `0 0 0 8px ${alpha(C.cyan, 0.2 * lit)}`,
            }}>{r.t}</span>
          );
        })}
      </div>
    </div>
  );
};

const Labels: React.FC<{ s: EditorState }> = ({ s }) => (
  <>
    {ARGS.map((a, i) => {
      const p = s.pill[i];
      if (p <= 0.001) return null;
      const o = Math.min(1, p * 1.6);
      return (
        <React.Fragment key={i}>
          <div style={{
            position: 'absolute', left: a.x - 8, top: LINE_Y - 66, width: a.w + 16, height: 16, boxSizing: 'border-box',
            border: `4px solid ${C.cyan}`, borderBottom: 'none', borderRadius: '8px 8px 0 0', opacity: o,
            transform: `translateZ(2px) scaleX(${Math.min(1, p).toFixed(4)})`,
          }} />
          <div style={{ position: 'absolute', left: a.cx - 2, top: LINE_Y - 112, width: 4, height: 46, background: C.cyan, opacity: o, transform: 'translateZ(2px)' }} />
          <div style={{ position: 'absolute', left: a.cx - 800 + a.nudge, top: LINE_Y - 248, width: 1600, height: 136, display: 'flex', justifyContent: 'center', transform: 'translateZ(2px)' }}>
            <div style={{
              height: 136, padding: '0 54px', borderRadius: 32, display: 'flex', alignItems: 'center', background: C.cyan, color: '#06161c',
              fontFamily: SANS, fontWeight: 600, fontSize: 96, letterSpacing: '-0.025em', lineHeight: 1, whiteSpace: 'nowrap', opacity: o,
              transform: `scale(${mix(0.7, 1, p).toFixed(4)})`, transformOrigin: '50% 100%',
            }}>{a.label}</div>
          </div>
        </React.Fragment>
      );
    })}
  </>
);

export const TERM_BOX = { w: 2000, h: 400, y: WIN.h / 2 + 110 + 200 };
export const CMD = 'lazycloud deploy reports';
const SPIN = ['⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'];
export type TermState = { on: number; chars: number; caret: boolean; ran: number; done: number; spin: number };

const Terminal: React.FC<{ s: TermState }> = ({ s }) => {
  if (s.on <= 0.001) return null;
  return (
    <div style={{
      position: 'absolute', left: -TERM_BOX.w / 2, top: TERM_BOX.y - TERM_BOX.h / 2, width: TERM_BOX.w, height: TERM_BOX.h, borderRadius: 32, overflow: 'hidden',
      opacity: s.on, transform: `translate3d(0,${((1 - s.on) * 160).toFixed(2)}px,60px)`,
      background: 'linear-gradient(180deg, #171c1f 0%, #101315 40%, #090b0c 100%)', fontFamily: MONO,
      boxShadow: `inset 0 0 0 2.5px ${alpha('#c9f1ff', 0.14 + 0.2 * s.done)}, inset 0 3px 0 ${alpha('#ffffff', 0.1)}, 0 60px 160px ${alpha('#000000', 0.7)}, 0 0 ${(140 * s.done).toFixed(1)}px ${alpha(C.cyan, 0.16 * s.done)}`,
    }}>
      <div style={{ position: 'absolute', left: 60, top: 56, fontSize: F, fontWeight: 700, color: C.white, whiteSpace: 'pre', lineHeight: 1 }}>
        <span style={{ color: C.cyan }}>$ </span>
        {CMD.slice(0, s.chars)}
        {s.ran < 1 && <span style={{ display: 'inline-block', width: '0.58em', height: '1.08em', marginLeft: 6, verticalAlign: '-0.16em', borderRadius: 4, background: C.cyan, opacity: s.caret ? 0.95 : 0 }} />}
      </div>
      {s.ran >= 1 && (
        <div style={{ position: 'absolute', left: 60, top: 212, height: 120, display: 'flex', alignItems: 'center', gap: 36, whiteSpace: 'pre' }}>
          {s.done <= 0 && <span style={{ fontSize: F, fontWeight: 500, color: '#a9b3b8', lineHeight: 1 }}>{SPIN[s.spin % SPIN.length]}</span>}
          {s.done > 0 && (
            <>
              <div style={{
                display: 'flex', alignItems: 'center', height: 108, padding: '0 40px', borderRadius: 20, background: C.cyan, color: '#06161c',
                fontSize: 64, fontWeight: 700, letterSpacing: '0.03em', lineHeight: 1, transformOrigin: '0 50%',
                transform: `scale(${mix(0.86, 1, s.done).toFixed(4)})`, boxShadow: `0 0 ${(70 * Math.min(1, s.done)).toFixed(1)}px ${alpha(C.cyan, 0.5)}`,
              }}>✓ live</div>
              <span style={{ fontSize: F, fontWeight: 700, color: C.cyan, lineHeight: 1, opacity: Math.min(1, s.done) }}>reports</span>
            </>
          )}
        </div>
      )}
    </div>
  );
};

export const World: React.FC<{
  cam: Cam; dark: boolean; cards: CardState[]; editor?: EditorState; term?: TermState;
}> = ({ cam, dark, cards, editor, term }) => (
  <div style={{ position: 'absolute', inset: 0, perspective: PERSP, overflow: 'hidden' }}>
    <div style={{ position: 'absolute', left: 960, top: 540, width: 0, height: 0, transformStyle: 'preserve-3d', transform: worldTransform(cam) }}>
      {dark && (
        <>
          <div style={{ position: 'absolute', left: PILE.x - 1500, top: -1100, width: 3000, height: 2200, borderRadius: '50%', transform: 'translateZ(-500px)', background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha('#bfe9f7', 0.2)} 0%, ${alpha(C.cyan, 0.06)} 46%, ${alpha(C.cyan, 0)} 72%)` }} />
          <div style={{ position: 'absolute', left: -3200, top: -1500, width: 6400, height: 3600, borderRadius: '50%', transform: 'translateZ(-600px)', background: `radial-gradient(ellipse 50% 50% at 50% 50%, ${alpha('#bfe9f7', 0.22)} 0%, ${alpha(C.cyan, 0.07)} 46%, ${alpha(C.cyan, 0)} 72%)` }} />
          <div style={{
            position: 'absolute', left: 300, top: -1750, transform: 'translateZ(-900px)', fontFamily: MONO, fontSize: 2200, fontWeight: 700, lineHeight: 1,
            color: 'transparent', WebkitTextStroke: `4px ${alpha(C.cyan, 0.13)}`,
          }}>@</div>
        </>
      )}
      {editor && <Editor s={editor} />}
      {editor && <Labels s={editor} />}
      {term && <Terminal s={term} />}
      {cards.map((s, i) => <FileCard key={i} i={i} s={s} dark={dark} />)}
    </div>
  </div>
);
