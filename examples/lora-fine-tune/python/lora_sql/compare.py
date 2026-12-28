"""An endpoint that answers one question with the base model and the adapter, side by side."""

import asyncio
from typing import Annotated

from lazycloud.schema import ValidationError
from openai import APITimeoutError, AsyncOpenAI
from pydantic import BaseModel, Field

from .data import MAX_CONTEXT_CHARS, MAX_QUESTION_CHARS
from .prompt import chat_messages, extract_sql
from .queries import QueryError, QueryRows, SchemaError, run_query
from .resources import BASE_MODEL_NAME, MAX_SQL_TOKENS, TUNED_MODEL_NAME, app, cpu_image
from .serve import SERVER_URL

# A cold sql-server loads the model before it answers. When that takes longer than
# this, the comparison fails and a later one finds the server running.
SERVER_TIMEOUT_SECONDS = 110

Question = Annotated[str, Field(min_length=1, max_length=MAX_QUESTION_CHARS)]
Context = Annotated[str, Field(min_length=1, max_length=MAX_CONTEXT_CHARS)]


class Answer(BaseModel):
    sql: str
    result: QueryRows | None
    error: str | None


class Comparison(BaseModel):
    question: str
    base: Answer
    tuned: Answer


@app.endpoint(
    name="compare",
    route="/compare",
    methods=["POST"],
    image=cpu_image,
    cpu=0.25,
    memory="256Mi",
    concurrency=8,
    keep_warm=120,
    timeout=120,
)
async def compare(question: Question, context: Context) -> Comparison:
    """Ask both models, then run each query against the database `context` creates."""
    try:
        await asyncio.to_thread(run_query, context, "SELECT 1")
    except SchemaError as exc:
        raise ValidationError(f"the database statements fail: {exc}", field="context") from exc
    async with AsyncOpenAI(
        base_url=SERVER_URL,
        api_key="unused",
        timeout=SERVER_TIMEOUT_SECONDS,
        max_retries=0,
    ) as client:
        try:
            base, tuned = await asyncio.gather(
                _answer(client, BASE_MODEL_NAME, context, question),
                _answer(client, TUNED_MODEL_NAME, context, question),
            )
        except APITimeoutError as exc:
            raise TimeoutError(
                "sql-server is still loading the models; ask again in a minute"
            ) from exc
    return Comparison(question=question, base=base, tuned=tuned)


async def _answer(client: AsyncOpenAI, model: str, context: str, question: str) -> Answer:
    completion = await client.chat.completions.create(
        model=model,
        messages=chat_messages(context, question),
        temperature=0,
        max_tokens=MAX_SQL_TOKENS,
    )
    sql = extract_sql(completion.choices[0].message.content or "")
    try:
        return Answer(sql=sql, result=await asyncio.to_thread(run_query, context, sql), error=None)
    except QueryError as exc:
        return Answer(sql=sql, result=None, error=str(exc))
