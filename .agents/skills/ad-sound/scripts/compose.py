import json
import os
import sys
import time
from pathlib import Path

SPOT = Path(sys.argv[1]).resolve()
SEEDS = [int(s) for s in sys.argv[2:]]
TOOLS = Path(__file__).resolve().parents[4] / "marketing" / ".tools"
CHECKPOINTS = (
    Path(os.environ.get("ACESTEP_HOME", Path.home() / ".cache" / "ace-step-1.5")) / "checkpoints"
)
OUT = SPOT / "work" / "gen"
os.environ.setdefault("HF_HOME", str(TOOLS / "hf-cache"))
os.environ.setdefault("HF_HUB_DISABLE_TELEMETRY", "1")
os.environ.setdefault("HF_HUB_OFFLINE", "1")
os.environ.setdefault("ACESTEP_CHECKPOINTS_DIR", str(CHECKPOINTS))
os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")
sys.path.insert(0, str(TOOLS / "ace-step"))

import torch  # noqa: E402
from acestep.core.generation.handler import init_service_loader  # noqa: E402
from acestep.handler import AceStepHandler  # noqa: E402
from acestep.inference import (  # noqa: E402
    GenerationConfig,
    GenerationParams,
    generate_music,
)
from acestep.llm_inference import LLMHandler  # noqa: E402

DIT = "acestep-v15-xl-turbo"
LM = "acestep-5Hz-lm-1.7B"
STEPS = 8
SHIFT = 3.0


def use_bfloat16():
    """XL in float32 does not fit 18 GB of unified memory; MPS runs bfloat16."""
    load = init_service_loader.InitServiceLoaderMixin._load_main_model_from_checkpoint

    def load_bf16(self, *args, **kwargs):
        self.dtype = torch.bfloat16
        return load(self, *args, **kwargs)

    init_service_loader.InitServiceLoaderMixin._load_main_model_from_checkpoint = load_bf16


def load():
    use_bfloat16()
    dit = AceStepHandler()
    msg, ok = dit.initialize_service(
        project_root="", config_path=DIT, device="mps", use_mlx_dit=False
    )
    if not ok:
        sys.exit(msg)
    lm = LLMHandler()
    msg, ok = lm.initialize(
        checkpoint_dir=str(CHECKPOINTS), lm_model_path=LM, backend="mlx", device="mps"
    )
    if not ok:
        sys.exit(msg)
    return dit, lm


def main():
    brief = json.loads((SPOT / "music" / "brief.json").read_text())
    OUT.mkdir(parents=True, exist_ok=True)
    os.chdir(OUT)  # ACE-Step writes a .cache/ into the working directory.
    dit, lm = load()
    for seed in SEEDS:
        params = GenerationParams(
            task_type="text2music",
            caption=brief["caption"],
            lyrics=brief["structure"],
            instrumental=True,
            vocal_language="unknown",
            bpm=brief["bpm"],
            keyscale=brief["key"],
            timesignature="4",
            duration=brief["duration"],
            inference_steps=STEPS,
            shift=SHIFT,
            seed=seed,
            thinking=True,
            use_cot_caption=False,
        )
        config = GenerationConfig(
            batch_size=1, use_random_seed=False, seeds=[seed], audio_format="wav"
        )
        t0 = time.time()
        result = generate_music(dit, lm, params, config, save_dir=str(OUT / "raw"))
        if not result.success:
            print(f"take-{seed} failed: {result.error}", flush=True)
            continue
        audio = result.audios[0]
        Path(audio["path"]).rename(OUT / f"take-{seed}.wav")
        p = audio["params"]
        plan = {
            k: (p.get(k) if isinstance(p, dict) else getattr(p, k, None))
            for k in ("cot_caption", "cot_bpm", "cot_keyscale", "cot_duration")
        }
        meta = {
            **brief,
            "seed": seed,
            "model": DIT,
            "lm": LM,
            "steps": STEPS,
            "shift": SHIFT,
            "seconds": round(time.time() - t0, 1),
            "lm_plan": plan,
        }
        (OUT / f"take-{seed}.json").write_text(json.dumps(meta, indent=2, default=str))
        print(f"take-{seed}", meta["seconds"], "s", flush=True)


if __name__ == "__main__":
    main()
