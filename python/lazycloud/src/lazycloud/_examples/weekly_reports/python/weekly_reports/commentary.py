"""Have an OpenAI model write the week's commentary from the figures it is given."""

import re

MODEL = "gpt-6.1-sol"
INSTRUCTIONS = """\
You write the short commentary at the top of a company's weekly sales report.
The message holds the week's figures, and the reader sees the same figures in a
table under your text. Write two to four plain sentences on what stands out:
what rose, what fell and which products led. Copy every figure you mention
exactly as the table writes it. Do not calculate, round or estimate a number,
and do not guess at causes the figures do not show."""

NUMBER = re.compile(r"\d+(?:,\d{3})*(?:\.\d+)?")


class CommentaryError(RuntimeError):
    pass


def unsupported_numbers(commentary: str, figures: str) -> list[str]:
    """Numbers the commentary states that appear nowhere in the figures."""
    known = set(NUMBER.findall(figures))
    return [number for number in NUMBER.findall(commentary) if number not in known]


def write_commentary(week: str, figures: str) -> str:
    from openai import OpenAI, OpenAIError

    client = OpenAI(timeout=60, max_retries=2)
    try:
        response = client.responses.create(
            model=MODEL,
            instructions=INSTRUCTIONS,
            input=f"Week: {week}\n\n{figures}",
            reasoning={"effort": "low"},
        )
    except OpenAIError as error:
        raise CommentaryError(f"{MODEL} could not be reached: {type(error).__name__}") from error
    commentary = response.output_text.strip()
    if not commentary:
        raise CommentaryError(f"{MODEL} returned no commentary")
    invented = unsupported_numbers(commentary, f"{week}\n{figures}")
    if invented:
        raise CommentaryError(f"{MODEL} wrote figures the queries did not return: {invented}")
    return commentary
