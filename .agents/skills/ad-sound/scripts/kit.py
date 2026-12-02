import re
import subprocess
import wave
from pathlib import Path

import numpy as np
from scipy.signal import butter, fftconvolve, sosfilt

SR = 48000
rng = np.random.default_rng(7)
NOTES = {
    "C": 0,
    "C#": 1,
    "Db": 1,
    "D": 2,
    "D#": 3,
    "Eb": 3,
    "E": 4,
    "F": 5,
    "F#": 6,
    "Gb": 6,
    "G": 7,
    "G#": 8,
    "Ab": 8,
    "A": 9,
    "A#": 10,
    "Bb": 10,
    "B": 11,
}


def hz(note):
    name, octave = note[:-1], int(note[-1])
    return 440.0 * 2 ** ((NOTES[name] - 9) / 12 + octave - 4)


def db(v):
    return 10 ** (v / 20)


def decode(path, tempo=1.0, start=0.0):
    raw = subprocess.run(
        [
            "ffmpeg",
            "-v",
            "error",
            "-ss",
            str(start),
            "-i",
            str(path),
            "-af",
            f"atempo={tempo}",
            "-f",
            "f32le",
            "-ac",
            "2",
            "-ar",
            str(SR),
            "-",
        ],
        check=True,
        capture_output=True,
    ).stdout
    return np.frombuffer(raw, dtype="<f4").reshape(-1, 2).astype(np.float64)


def write(path, sig):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    with wave.open(str(path), "wb") as w:
        w.setnchannels(2)
        w.setsampwidth(2)
        w.setframerate(SR)
        w.writeframes((np.clip(sig, -1, 1) * 32767).round().astype("<i2").tobytes())


def t_axis(seconds):
    return np.arange(int(seconds * SR)) / SR


def noise(seconds):
    return rng.standard_normal(int(seconds * SR))


def svf(x, cutoff, q=0.7, mode="lp"):
    cutoff = np.broadcast_to(cutoff, x.shape)
    f = 2 * np.sin(np.pi * np.clip(cutoff, 20, SR / 6) / SR)
    damp = 1 / q
    low = band = 0.0
    out = np.empty_like(x)
    for i in range(len(x)):
        high = x[i] - low - damp * band
        band += f[i] * high
        low += f[i] * band
        out[i] = low if mode == "lp" else band if mode == "bp" else high
    return out


def sweep(stereo, start_hz, end_hz, q=0.9, mode="hp"):
    k = np.linspace(0, 1, len(stereo))
    cutoff = start_hz * (end_hz / start_hz) ** k
    return np.stack([svf(stereo[:, c], cutoff, q, mode) for c in (0, 1)], axis=1)


def pan(mono, p=0.0):
    return np.stack([mono * (1 - p) ** 0.5, mono * (1 + p) ** 0.5], axis=1) / 2**0.5


def verb(mono, seconds=1.8, wet=0.3, tone=6000, p=0.0):
    n = int(seconds * SR)
    lp = butter(2, tone, "low", fs=SR, output="sos")
    decay = np.exp(-6.9 * t_axis(seconds) / seconds)
    ir = np.stack([sosfilt(lp, noise(seconds)) * decay for _ in (0, 1)], axis=1)[:n] * 0.03
    tail = np.stack([fftconvolve(mono, ir[:, c]) for c in (0, 1)], axis=1)
    out = np.zeros((len(tail), 2))
    out[: len(mono)] += pan(mono, p) * (1 - wet)
    return out + tail * wet


def boom(start_hz, end_hz, seconds, drive=2.0):
    t = t_axis(seconds)
    f = end_hz + (start_hz - end_hz) * np.exp(-t / 0.06)
    env = np.exp(-t / (seconds / 4)) * np.clip(t / 0.003, 0, 1)
    return np.tanh(drive * np.sin(2 * np.pi * np.cumsum(f) / SR) * env) / np.tanh(drive)


def bell(freqs, seconds, decay=0.6):
    t = t_axis(seconds)
    out = np.zeros_like(t)
    for f in freqs:
        for ratio, amp, d in ((1, 1.0, 1.0), (2, 0.35, 0.6), (3.01, 0.15, 0.35)):
            out += amp * np.sin(2 * np.pi * f * ratio * t) * np.exp(-t / (decay * d))
    return out * np.clip(t / 0.004, 0, 1) / len(freqs)


def body(seconds=0.25, tone=1800):
    lp = butter(2, tone, "low", fs=SR, output="sos")
    return sosfilt(lp, noise(seconds)) * np.exp(-t_axis(seconds) / 0.05)


def whoosh(seconds, lo=250, hi=3500, tail=0.35):
    t = t_axis(seconds + tail)
    k = np.clip(t / seconds, 0, 1)
    swept = svf(noise(seconds + tail), lo * (hi / lo) ** (k**1.5), q=2.5, mode="bp")
    return swept * np.where(t < seconds, k**2.2, np.exp(-(t - seconds) / (tail / 3)))


def riser(seconds, lo=200, hi=9000, note=130.81):
    t = t_axis(seconds)
    k = t / seconds
    air = svf(noise(seconds), lo * (hi / lo) ** (k**1.3), q=1.8, mode="bp")
    saw = 2 * ((np.cumsum(note * 2 ** (2 * k**1.4)) / SR) % 1) - 1
    tone = sosfilt(butter(2, 3000, "low", fs=SR, output="sos"), saw)
    return (air + 0.35 * tone) * k**2.5


def downlifter(seconds, hi=5000, lo=200):
    t = t_axis(seconds)
    k = t / seconds
    swept = svf(noise(seconds), hi * (lo / hi) ** (k**0.7), q=2.0, mode="bp")
    return swept * np.exp(-k * 3) * np.clip(t / 0.01, 0, 1)


def pluck(freq, seconds=0.32):
    t = t_axis(seconds)
    phase = freq * t
    tri = 2 * np.abs(2 * (phase % 1) - 1) - 1
    return (
        (0.6 * np.sin(2 * np.pi * phase) + 0.4 * tri) * np.exp(-t / 0.09) * np.clip(t / 0.003, 0, 1)
    )


def impact(note, big=False):
    sub = boom(note * 2, note, 2.4 if big else 0.9, drive=2.5 if big else 1.6)
    out = np.zeros(max(len(sub), int((2.5 if big else 1.4) * SR)))
    out[: len(sub)] += sub
    b = bell([note * 4], 1.4)
    out[: len(b)] += 0.45 * b
    bd = body(0.25, 2500 if big else 1500)
    out[: len(bd)] += (0.5 if big else 0.25) * bd
    if big:
        crash = svf(noise(2.5), 7000.0, q=0.7, mode="hp") * np.exp(-t_axis(2.5) / 0.7)
        out[: len(crash)] += 0.35 * crash
    return out


def place(out, at, stereo, ends_at=None):
    a = round(at * SR)
    if a < 0:
        stereo, a = stereo[-a:], 0
    if ends_at is not None:
        stereo = stereo[: max(0, round((ends_at - max(at, 0)) * SR))]
    m = max(0, min(len(stereo), len(out) - a))
    out[a : a + m] += stereo[:m]


def loudness(path, phone=False):
    af = ("highpass=f=400," if phone else "") + "ebur128=peak=true"
    log = subprocess.run(
        ["ffmpeg", "-nostats", "-i", str(path), "-af", af, "-f", "null", "-"],
        capture_output=True,
        text=True,
    ).stderr
    s = log[log.rfind("Summary:") :]
    return (
        float(re.search(r"I:\s+(-?[\d.]+) LUFS", s).group(1)),
        float(re.search(r"Peak:\s+(-?[\d.inf]+) dBFS", s).group(1)),
    )


def limit(sig, ceiling, lookahead=0.005, release=0.06):
    need = np.minimum(1.0, ceiling / np.maximum(np.abs(sig).max(axis=1), 1e-9))
    L = int(lookahead * SR)
    padded = np.pad(need, (0, 2 * L), constant_values=1.0)
    ahead = np.lib.stride_tricks.sliding_window_view(padded, 2 * L + 1).min(axis=1)
    smooth = np.convolve(
        np.pad(ahead, (L - 1, 0), constant_values=1.0), np.ones(L) / L, mode="valid"
    )
    step = 1.0 / (release * SR)
    k = np.arange(len(smooth))
    return np.minimum(1.0, k * step + np.minimum.accumulate(smooth - k * step))[: len(sig)]


def master(sig, probe, lufs=-15.0, ceiling_db=-4.0):
    """Band-limits at 16 kHz so the AAC encode cannot overshoot, then finds the gain that puts
    the limited mix at `lufs` with true peak under -1 dBTP. `probe` is a scratch WAV path."""
    sig = sosfilt(butter(4, 16000, "low", fs=SR, output="sos"), sig, axis=0)
    gain = 1.0
    for _ in range(8):
        x = sig * gain
        x = x * limit(x, db(ceiling_db))[:, None]
        write(probe, x)
        got, tp = loudness(probe)
        if abs(got - lufs) < 0.1 and tp < -1.0:
            break
        gain *= db(lufs - got)
    Path(probe).unlink()
    return x, got, tp
