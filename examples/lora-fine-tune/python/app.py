"""Every workload of the project in one app, for ``lazycloud deploy``."""

from lora_sql.compare import compare
from lora_sql.data import prepare_data
from lora_sql.evaluate import evaluate, generate_sql, score_batch
from lora_sql.resources import app
from lora_sql.serve import sql_server
from lora_sql.train import train

__all__ = [
    "app",
    "compare",
    "evaluate",
    "generate_sql",
    "prepare_data",
    "score_batch",
    "sql_server",
    "train",
]
