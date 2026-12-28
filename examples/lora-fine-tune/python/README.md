# Fine-tune an LLM for text-to-SQL with LoRA

Train a LoRA adapter for `Qwen/Qwen2.5-Coder-1.5B-Instruct` on SQLite questions,
score it against the base model by running both models' SQL, and serve both
from one vLLM server.

Run these commands from this downloaded project directory:

```bash
uv sync
lazycloud stack init
lazycloud login
lazycloud deploy
lazycloud run app:prepare_data
lazycloud run app:train
lazycloud run app:evaluate
```

`evaluate` prints the base and tuned accuracy and a link to the Markdown
report. Then ask both models a question:

```bash
uv run python ask.py "Which customers spent more than 100 in total?"
```

Training and generation run on an L4 or A10G GPU. The first question starts the
`sql-server` pod, which takes up to four minutes to load the models, so it can
run out of time; ask again until the server is up. The pod stops after five idle
minutes. To remove everything, run these; each asks before it deletes:

```bash
lazycloud app delete lora_sql
lazycloud volume delete lora-sql
```

[Full guide](https://docs.lazycloud.dev/examples/lora-fine-tune)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your code;
use `uv sync --locked` in CI. Keep credentials out of source control.
Remote GPU and system dependencies are defined in the workload's image.

Downloading and installing the project creates no cloud resources. Running or
deploying workloads can incur charges. Inspect CLI logs when a run fails.
